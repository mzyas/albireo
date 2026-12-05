package tui

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/mzyas/albiagent/runtime/internal/core"
	"github.com/mzyas/albiagent/runtime/internal/server"
	"github.com/mzyas/albiagent/runtime/internal/vault"
)

const (
	promptFirst     = "› "
	promptCont      = "  "
	maxComposerRows = 6
	ctrlCExitWindow = 2 * time.Second
	renderCoalesce  = 16 * time.Millisecond
)

// TuiController provides thread-safe external control over a running TuiApp.
type TuiController interface {
	PushNotice(text string)
	Close()
}

// TuiOptions configures RunTui and NewTuiApp.
type TuiOptions struct {
	Manager          *server.SessionManager
	Secrets          *vault.SecretManager
	InitialSessionID string
	InitialNotices   []string
	Terminal         TerminalIO
	OnReady          func(controller TuiController)
}

type activeCompletion struct {
	kind          TriggerKind
	trigger       Trigger
	items         []CompletionDisplayItem
	selectedIndex int
	touched       bool
}

type uiMsgKind int

const (
	msgInput uiMsgKind = iota + 1
	msgResize
	msgSecretsChanged
	msgSessionRemoved
	msgSessionEvent
	msgMentionResults
	msgSessionCreated
	msgCompactResult
	msgNotice
	msgClose
)

type uiMsg struct {
	kind       uiMsgKind
	keyEvent   KeyEvent
	sessionID  string
	event      core.LoggedEvent
	mentionSeq uint64
	query      string
	files      []string
	created    *server.ManagedSession
	compactRes core.CompactResult
	err        error
	text       string
}

type uiQueue struct {
	mu     sync.Mutex
	msgs   []uiMsg
	closed bool
	wakeup chan struct{}
}

func newUIQueue() *uiQueue {
	return &uiQueue{
		wakeup: make(chan struct{}, 1),
	}
}

func (q *uiQueue) push(m uiMsg) {
	q.mu.Lock()
	if q.closed {
		q.mu.Unlock()
		return
	}
	q.msgs = append(q.msgs, m)
	q.mu.Unlock()
	select {
	case q.wakeup <- struct{}{}:
	default:
	}
}

func (q *uiQueue) drain() []uiMsg {
	q.mu.Lock()
	if len(q.msgs) == 0 {
		q.mu.Unlock()
		return nil
	}
	out := q.msgs
	q.msgs = nil
	q.mu.Unlock()
	return out
}

func (q *uiQueue) close() {
	q.mu.Lock()
	q.closed = true
	q.msgs = nil
	q.mu.Unlock()
}

// TuiApp drives interactive terminal rendering and input routing over SessionManager and SecretManager.
type TuiApp struct {
	opts        TuiOptions
	terminal    TerminalIO
	termSession *TerminalSession
	style       Style
	renderer    *ScreenRenderer
	keyParser   *KeyParser
	composer    *Composer
	workspaces  map[string]*server.Workspace

	q              *uiQueue
	appCtx         context.Context
	appCancel      context.CancelFunc
	state          *TuiChatState
	active         *server.ManagedSession
	unsubSession   func()
	unsubs         []func()
	pendingScroll  []string
	completion     *activeCompletion
	mentionSeq     uint64
	exitArmedUntil time.Time
	hintMessage    string
	hintTimer      *time.Timer
	hintActive     bool
	renderTimer    *time.Timer
	renderPending  bool
	closed         bool
}

// NewTuiApp constructs an initialized TuiApp ready for Run.
func NewTuiApp(opts TuiOptions) *TuiApp {
	termIO := opts.Terminal
	if termIO == nil {
		termIO = NewOSTerminalIO()
	}
	q := newUIQueue()
	app := &TuiApp{
		opts:        opts,
		terminal:    termIO,
		termSession: NewTerminalSession(termIO),
		style:       CreateStyle(termIO.ColorEnabled()),
		renderer:    NewScreenRenderer(termIO),
		composer:    NewComposer(),
		workspaces:  make(map[string]*server.Workspace),
		q:           q,
		state:       NewChatState(),
	}
	app.keyParser = NewKeyParser(func(ev KeyEvent) {
		q.push(uiMsg{kind: msgInput, keyEvent: ev})
	})
	return app
}

// PushNotice safely injects a notice into the active TUI event stream from any goroutine.
func (a *TuiApp) PushNotice(text string) {
	a.q.push(uiMsg{kind: msgNotice, text: text})
}

// Close terminates the TUI event loop safely from any goroutine.
func (a *TuiApp) Close() {
	a.q.push(uiMsg{kind: msgClose})
}

// Run attaches to the initial session, enters raw mode, runs the single-owner event loop,
// and guarantees terminal restoration before returning.
func (a *TuiApp) Run(ctx context.Context) error {
	if a.opts.Manager == nil {
		return errors.New("SessionManager is required for TUI.")
	}
	if a.opts.Secrets == nil {
		return errors.New("SecretManager is required for TUI.")
	}
	initial := a.opts.Manager.Get(a.opts.InitialSessionID)
	if initial == nil {
		initial = a.opts.Manager.Primary()
	}
	if initial == nil {
		return errors.New("No initial session is available for TUI.")
	}

	a.appCtx, a.appCancel = context.WithCancel(ctx)
	a.termSession.Enter()
	defer a.cleanup()

	a.unsubs = append(a.unsubs,
		a.terminal.OnData(func(chunk string) { a.keyParser.Feed(chunk) }),
		a.terminal.OnResize(func() { a.q.push(uiMsg{kind: msgResize}) }),
		a.opts.Secrets.OnChange(func() { a.q.push(uiMsg{kind: msgSecretsChanged}) }),
		a.opts.Manager.OnRemoved(func(ms *server.ManagedSession) {
			a.q.push(uiMsg{kind: msgSessionRemoved, sessionID: ms.ID})
		}),
	)

	a.attachSession(initial, false)
	for _, note := range a.opts.InitialNotices {
		AddLocalMessage(a.state, ItemNotice, note)
	}
	if vaultAlert := FormatVaultAttention(a.opts.Secrets.Status(), a.state.Provider); vaultAlert != "" {
		AddLocalMessage(a.state, ItemNotice, vaultAlert)
	}

	a.flushRender()
	if a.opts.OnReady != nil {
		a.opts.OnReady(a)
	}

	return a.loop()
}

func (a *TuiApp) loop() error {
	for !a.closed {
		if msgs := a.q.drain(); len(msgs) > 0 {
			flushNow, schedule := a.processBatch(msgs)
			if a.closed {
				return nil
			}
			if flushNow {
				a.flushNow()
			} else if schedule {
				a.scheduleRender()
			}
			continue
		}

		var renderCh <-chan time.Time
		if a.renderPending && a.renderTimer != nil {
			renderCh = a.renderTimer.C
		}
		var hintCh <-chan time.Time
		if a.hintActive && a.hintTimer != nil {
			hintCh = a.hintTimer.C
		}

		select {
		case <-a.appCtx.Done():
			a.closed = true
			return nil
		case <-renderCh:
			a.renderPending = false
			a.flushRender()
		case <-hintCh:
			a.hintActive = false
			a.hintMessage = ""
			a.scheduleRender()
		case <-a.q.wakeup:
		}
	}
	return nil
}

func (a *TuiApp) processBatch(msgs []uiMsg) (flushNow, schedule bool) {
	for _, m := range msgs {
		if a.closed {
			return false, false
		}
		switch m.kind {
		case msgClose:
			a.closed = true
			return false, false
		case msgNotice:
			AddLocalMessage(a.state, ItemNotice, m.text)
			flushNow = true
		case msgResize:
			flushNow = true
		case msgSecretsChanged:
			schedule = true
		case msgSessionRemoved:
			if a.active != nil && m.sessionID == a.active.ID {
				sessions := a.opts.Manager.Sessions()
				if len(sessions) == 0 {
					a.closed = true
					return false, false
				}
				a.attachSession(sessions[0], false)
				flushNow = true
			}
		case msgSessionEvent:
			if a.active == nil || m.sessionID != a.active.ID {
				continue
			}
			ApplyEvent(a.state, m.event.KernelEvent)
			switch m.event.Type {
			case core.EventTextDelta, core.EventReasoningDelta, core.EventToolUpdate, core.EventTaskUpdate, core.EventQueueChanged:
				schedule = true
			default:
				flushNow = true
			}
		case msgMentionResults:
			if m.mentionSeq != a.mentionSeq {
				continue
			}
			latest := ActiveTrigger(a.composer.Text(), a.composer.Caret())
			if latest == nil || latest.Kind != TriggerMention || latest.Query != m.query {
				continue
			}
			if m.err != nil || len(m.files) == 0 {
				a.completion = nil
			} else {
				items := make([]CompletionDisplayItem, len(m.files))
				for i, f := range m.files {
					items[i] = CompletionDisplayItem{
						Label:       f,
						Replacement: FormatMention(f),
					}
				}
				a.completion = &activeCompletion{
					kind:          TriggerMention,
					trigger:       *latest,
					items:         items,
					selectedIndex: 0,
					touched:       false,
				}
			}
			schedule = true
		case msgSessionCreated:
			if m.err != nil {
				AddLocalMessage(a.state, ItemNotice, m.err.Error())
			} else if m.created != nil {
				a.attachSession(m.created, true)
			}
			flushNow = true
		case msgCompactResult:
			if m.err != nil {
				AddLocalMessage(a.state, ItemNotice, m.err.Error())
				flushNow = true
			} else if !m.compactRes.Compacted {
				msg := m.compactRes.Summary
				if msg == "" {
					msg = "Nothing to compact."
				}
				AddLocalMessage(a.state, ItemNotice, msg)
				flushNow = true
			}
		case msgInput:
			if a.handleInput(m.keyEvent) {
				flushNow = true
			}
		}
	}
	return flushNow, schedule
}

func (a *TuiApp) scheduleRender() {
	if a.closed || a.renderPending {
		return
	}
	a.renderPending = true
	if a.renderTimer == nil {
		a.renderTimer = time.NewTimer(renderCoalesce)
	} else {
		a.renderTimer.Reset(renderCoalesce)
	}
}

func (a *TuiApp) flushNow() {
	if a.closed {
		return
	}
	if a.renderPending && a.renderTimer != nil {
		if !a.renderTimer.Stop() {
			select {
			case <-a.renderTimer.C:
			default:
			}
		}
		a.renderPending = false
	}
	a.flushRender()
}

func (a *TuiApp) setHint(message string) {
	a.hintMessage = message
	if a.hintTimer == nil {
		a.hintTimer = time.NewTimer(ctrlCExitWindow)
	} else {
		if !a.hintTimer.Stop() {
			select {
			case <-a.hintTimer.C:
			default:
			}
		}
		a.hintTimer.Reset(ctrlCExitWindow)
	}
	a.hintActive = true
}

func (a *TuiApp) cleanup() {
	a.closed = true
	if a.appCancel != nil {
		a.appCancel()
	}
	if a.hintTimer != nil {
		a.hintTimer.Stop()
	}
	if a.renderTimer != nil {
		a.renderTimer.Stop()
	}
	a.keyParser.Dispose()
	if a.unsubSession != nil {
		a.unsubSession()
		a.unsubSession = nil
	}
	for _, off := range a.unsubs {
		off()
	}
	a.unsubs = nil
	a.q.close()
	a.renderer.Finalize()
	a.termSession.Exit()
}

func (a *TuiApp) attachSession(managed *server.ManagedSession, savePreviousDraft bool) {
	if savePreviousDraft && a.active != nil {
		a.composer.SaveDraft(a.active.ID)
	}
	if a.unsubSession != nil {
		a.unsubSession()
	}
	a.active = managed
	a.composer.LoadDraft(managed.ID)
	a.completion = nil
	a.mentionSeq++

	sessID := managed.ID
	snap, unsub := managed.Session.SnapshotAndSubscribe(func(ev core.LoggedEvent) {
		a.q.push(uiMsg{
			kind:      msgSessionEvent,
			sessionID: sessID,
			event:     ev,
		})
	})
	a.unsubSession = unsub

	a.state = NewChatState()
	ApplySnapshot(a.state, snap)

	cwdLabel := snap.Cwd
	if cwdLabel == "" {
		cwdLabel = "no workspace"
	}
	width := max(10, a.terminal.Columns())
	a.pendingScroll = append(a.pendingScroll,
		a.style.Bold(SanitizeInlineText(fmt.Sprintf("Albiagent · %s · %s  (%s)", snap.Provider, snap.Model, cwdLabel))),
	)
	if width > 20 {
		a.pendingScroll = append(a.pendingScroll, a.style.Dim(strings.Repeat("─", min(width, 48))))
	}
}

func (a *TuiApp) workspaceFor(cwd string) *server.Workspace {
	if cwd == "" {
		return nil
	}
	if ws, ok := a.workspaces[cwd]; ok {
		return ws
	}
	ws := server.NewWorkspace(cwd)
	a.workspaces[cwd] = ws
	return ws
}

func (a *TuiApp) handleInput(ev KeyEvent) (needFlush bool) {
	if a.closed {
		return false
	}

	if ev.Type == KeyEventPaste {
		a.exitArmedUntil = time.Time{}
		a.composer.Insert(ev.Text)
		a.refreshCompletion()
		return true
	}

	// 1. Ctrl+Y / Ctrl+N always answer pending approval regardless of composer focus.
	if len(a.state.Pending) > 0 && ev.Ctrl && !ev.Alt {
		pending := a.state.Pending[0]
		if ev.Name == "y" {
			a.active.Session.Approve(pending.ID, core.ApprovalResponse{Allow: true})
			return true
		}
		if ev.Name == "n" {
			a.active.Session.Approve(pending.ID, core.ApprovalResponse{Allow: false})
			return true
		}
	}

	// 2. Active completion menu navigation & acceptance.
	if a.completion != nil && !ev.Ctrl && !ev.Alt {
		n := len(a.completion.items)
		switch ev.Name {
		case "up":
			if n > 0 {
				a.completion.selectedIndex = (a.completion.selectedIndex - 1 + n) % n
				a.completion.touched = true
				return true
			}
			return false
		case "down":
			if n > 0 {
				a.completion.selectedIndex = (a.completion.selectedIndex + 1) % n
				a.completion.touched = true
				return true
			}
			return false
		case "tab":
			a.acceptCompletion()
			return true
		case "escape":
			a.completion = nil
			return true
		case "enter":
			if !ev.Shift {
				shouldAccept := (a.completion.kind == TriggerCommand && ParseCommand(a.composer.Text()) == nil) ||
					(a.completion.kind == TriggerMention && a.completion.touched)
				if shouldAccept {
					a.acceptCompletion()
					return true
				}
			}
		}
	}

	// 3. Pending approval quick keys when composer is empty.
	if len(a.state.Pending) > 0 && a.composer.Text() == "" && !ev.Ctrl && !ev.Alt {
		pending := a.state.Pending[0]
		if (ev.Name == "enter" && !ev.Shift) || (ev.Name == "char" && strings.ToLower(ev.Text) == "y") {
			a.active.Session.Approve(pending.ID, core.ApprovalResponse{Allow: true})
			return true
		}
		if ev.Name == "char" && strings.ToLower(ev.Text) == "a" && pending.ScopeKey != "" {
			a.active.Session.Approve(pending.ID, core.ApprovalResponse{Allow: true, Remember: "session"})
			return true
		}
		if ev.Name == "escape" || (ev.Name == "char" && strings.ToLower(ev.Text) == "n") {
			a.active.Session.Approve(pending.ID, core.ApprovalResponse{Allow: false})
			return true
		}
	}

	// 4. Interrupts and exit shortcuts.
	if ev.Name == "escape" && !ev.Ctrl && !ev.Alt {
		if a.state.Status == "running" {
			a.active.Session.Abort()
			return true
		}
		return false
	}

	if ev.Ctrl && !ev.Alt && ev.Name == "c" {
		if a.state.Status == "running" {
			a.active.Session.Abort()
			a.exitArmedUntil = time.Time{}
			return true
		}
		if a.composer.Text() != "" {
			a.composer.Clear()
			a.completion = nil
			a.mentionSeq++
			a.exitArmedUntil = time.Now().Add(ctrlCExitWindow)
			a.setHint("Input cleared. Press Ctrl+C again to exit.")
			return true
		}
		now := time.Now()
		if !a.exitArmedUntil.IsZero() && !now.After(a.exitArmedUntil) {
			a.closed = true
			return false
		}
		a.exitArmedUntil = now.Add(ctrlCExitWindow)
		a.setHint("Press Ctrl+C again to exit.")
		return true
	}

	a.exitArmedUntil = time.Time{}

	if ev.Ctrl && !ev.Alt && ev.Name == "d" {
		if a.composer.Text() == "" {
			a.closed = true
			return false
		}
		a.composer.DeleteForward()
		a.refreshCompletion()
		return true
	}

	if ev.Ctrl && !ev.Alt && ev.Name == "x" {
		var queuedID string
		if n := len(a.state.Queues.FollowUp); n > 0 {
			queuedID = a.state.Queues.FollowUp[n-1].ID
		} else if n := len(a.state.Queues.Steer); n > 0 {
			queuedID = a.state.Queues.Steer[n-1].ID
		}
		if queuedID != "" {
			a.active.Session.CancelQueued(queuedID)
			return true
		}
		return false
	}

	// 5. Submit / newline / queue dispatch.
	if ev.Name == "enter" && !ev.Ctrl {
		if ev.Shift {
			a.composer.Newline()
			a.refreshCompletion()
			return true
		}
		if ev.Alt {
			if a.state.Status == "running" {
				text := strings.TrimSpace(a.composer.Text())
				if text != "" {
					a.composer.PushHistory(a.composer.Text())
					a.composer.Clear()
					a.completion = nil
					if _, err := a.active.Session.FollowUp(text); err != nil {
						AddLocalMessage(a.state, ItemNotice, err.Error())
					}
					return true
				}
				return false
			}
			a.composer.Newline()
			a.refreshCompletion()
			return true
		}
		a.submitComposer()
		return true
	}

	if ev.Ctrl && !ev.Alt && ev.Name == "j" {
		a.composer.Newline()
		a.refreshCompletion()
		return true
	}

	// 6. Standard composer editing keys.
	a.handleComposerEditKey(ev)
	a.refreshCompletion()
	return true
}

func (a *TuiApp) handleComposerEditKey(ev KeyEvent) {
	if ev.Type != KeyEventKey {
		return
	}
	width := max(10, a.terminal.Columns())
	prefixW := VisibleWidth(promptFirst)
	if ev.Ctrl && !ev.Alt {
		switch ev.Name {
		case "a":
			a.composer.MoveHome()
		case "e":
			a.composer.MoveEnd()
		case "w":
			a.composer.DeleteWordBack()
		case "u":
			a.composer.DeleteToStart()
		case "k":
			a.composer.DeleteToEnd()
		}
		return
	}
	if ev.Alt && !ev.ctrlOrZero() {
		if ev.Name == "backspace" {
			a.composer.DeleteWordBack()
		}
		return
	}
	switch ev.Name {
	case "backspace":
		a.composer.Backspace()
	case "delete":
		a.composer.DeleteForward()
	case "left":
		a.composer.MoveLeft()
	case "right":
		a.composer.MoveRight()
	case "home":
		a.composer.MoveHome()
	case "end":
		a.composer.MoveEnd()
	case "up":
		a.composer.MoveUp(width, prefixW)
	case "down":
		a.composer.MoveDown(width, prefixW)
	case "char":
		if ev.Text != "" {
			a.composer.Insert(ev.Text)
		}
	}
}

func (ev KeyEvent) ctrlOrZero() bool {
	return ev.Ctrl
}

func (a *TuiApp) acceptCompletion() {
	if a.completion == nil || a.completion.selectedIndex < 0 || a.completion.selectedIndex >= len(a.completion.items) {
		return
	}
	chosen := a.completion.items[a.completion.selectedIndex]
	nextText, nextCaret := ApplyCompletion(a.composer.Text(), a.completion.trigger, chosen.Replacement)
	a.composer.SetText(nextText, nextCaret)
	a.completion = nil
	a.refreshCompletion()
}

func (a *TuiApp) refreshCompletion() {
	trig := ActiveTrigger(a.composer.Text(), a.composer.Caret())
	if trig == nil {
		a.completion = nil
		return
	}
	if trig.Kind == TriggerCommand {
		matches := MatchCommands(trig.Query)
		if len(matches) == 0 {
			a.completion = nil
			return
		}
		items := make([]CompletionDisplayItem, len(matches))
		for i, c := range matches {
			items[i] = CompletionDisplayItem{
				Label:       "/" + c.Name,
				Description: c.Summary,
				Replacement: "/" + c.Name,
			}
		}
		a.completion = &activeCompletion{
			kind:          TriggerCommand,
			trigger:       *trig,
			items:         items,
			selectedIndex: 0,
			touched:       false,
		}
		return
	}

	ws := a.workspaceFor(a.active.Session.Cwd())
	if ws == nil {
		a.completion = nil
		return
	}
	a.mentionSeq++
	seq := a.mentionSeq
	query := trig.Query
	go func() {
		res, err := ws.Files(a.appCtx, query, 12)
		a.q.push(uiMsg{
			kind:       msgMentionResults,
			mentionSeq: seq,
			query:      query,
			files:      res.Files,
			err:        err,
		})
	}()
}

func (a *TuiApp) submitComposer() {
	raw := a.composer.Text()
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return
	}

	a.composer.PushHistory(raw)
	a.composer.Clear()
	a.completion = nil
	a.mentionSeq++

	if cmd := ParseCommand(trimmed); cmd != nil {
		a.runSlashCommand(cmd)
		return
	}

	if a.state.Status == "running" {
		if _, err := a.active.Session.Steer(trimmed); err != nil {
			AddLocalMessage(a.state, ItemNotice, err.Error())
		}
		return
	}

	sess := a.active.Session
	go func() {
		if err := sess.Send(a.appCtx, trimmed); err != nil {
			a.PushNotice(err.Error())
		}
	}()
}

func (a *TuiApp) runSlashCommand(cmd *ParsedCommand) {
	sess := a.active.Session
	switch cmd.Name {
	case "exit":
		a.closed = true
	case "help":
		AddLocalMessage(a.state, ItemNotice, FormatHelpText())
	case "context":
		status := a.opts.Secrets.Status()
		AddLocalMessage(a.state, ItemNotice, FormatContextSummary(a.state, &status))
	case "retry":
		if a.state.Status == "running" {
			AddLocalMessage(a.state, ItemNotice, "A turn is currently running.")
			return
		}
		if !a.state.CanRetry {
			AddLocalMessage(a.state, ItemNotice, "Nothing to retry.")
			return
		}
		go func() {
			if err := sess.Retry(a.appCtx); err != nil {
				a.PushNotice(err.Error())
			}
		}()
	case "clear":
		if a.state.Status == "running" {
			AddLocalMessage(a.state, ItemNotice, "Wait for the running turn to finish before /clear.")
			return
		}
		if err := sess.Clear(); err != nil {
			AddLocalMessage(a.state, ItemNotice, err.Error())
		}
	case "compact":
		if a.state.Status == "running" {
			AddLocalMessage(a.state, ItemNotice, "Wait for the running turn to finish before /compact.")
			return
		}
		opts := core.CompactOptions{Instructions: cmd.RawArgs}
		go func() {
			res, err := sess.Compact(a.appCtx, opts)
			a.q.push(uiMsg{kind: msgCompactResult, compactRes: res, err: err})
		}()
	case "model":
		req := ResolveModelArgs(cmd.Args, a.state.Providers, a.state.Provider)
		if req.Error != "" {
			AddLocalMessage(a.state, ItemError, req.Error)
			return
		}
		if req.Show {
			status := a.opts.Secrets.Status()
			lines := []string{
				fmt.Sprintf("Active: %s · %s", a.state.Provider, a.state.Model),
				fmt.Sprintf("Providers: %s", strings.Join(a.state.Providers, ", ")),
			}
			if prov, ok := status.Providers[a.state.Provider]; ok && len(prov.Models) > 0 {
				ids := make([]string, len(prov.Models))
				for i, m := range prov.Models {
					ids[i] = m.ID
				}
				lines = append(lines, fmt.Sprintf("Suggested models (%s): %s", a.state.Provider, strings.Join(ids, ", ")))
			}
			lines = append(lines, "Usage: /model [provider] [model]")
			AddLocalMessage(a.state, ItemNotice, strings.Join(lines, "\n"))
			return
		}
		if a.state.Status == "running" {
			AddLocalMessage(a.state, ItemNotice, "Wait for the running turn to finish before switching models.")
			return
		}
		var err error
		if req.Model != "" {
			err = sess.SwitchProvider(req.Provider, req.Model)
		} else {
			err = sess.SwitchProvider(req.Provider)
		}
		if err != nil {
			AddLocalMessage(a.state, ItemError, err.Error())
			return
		}
		if vaultAlert := FormatVaultAttention(a.opts.Secrets.Status(), sess.ProviderID()); vaultAlert != "" {
			a.PushNotice(vaultAlert)
		}
	case "new":
		if a.state.Status == "running" {
			AddLocalMessage(a.state, ItemNotice, "Wait for the running turn to finish (or press Esc to abort) before /new.")
			return
		}
		if !a.opts.Manager.CanCreate() {
			AddLocalMessage(a.state, ItemNotice, "Creating new sessions is disabled in single-session mode.")
			return
		}
		cwd := sess.Cwd()
		provID := sess.ProviderID()
		go func() {
			created, err := a.opts.Manager.Create(a.appCtx, server.CreateSessionOptions{
				Cwd:      cwd,
				Provider: provID,
			})
			a.q.push(uiMsg{kind: msgSessionCreated, created: created, err: err})
		}()
	}
}

func (a *TuiApp) flushRender() {
	if a.closed {
		return
	}
	width := max(10, a.terminal.Columns())
	drained := DrainCommittedItems(a.state)

	commitLines := append([]string(nil), a.pendingScroll...)
	a.pendingScroll = nil
	if drained.ResetBanner {
		commitLines = append(commitLines, "", a.style.Dim("─── conversation updated ───"))
	}
	for _, item := range drained.Items {
		commitLines = append(commitLines, FormatCommittedItem(item, width, a.style)...)
	}

	var liveItems []*ChatItem
	if a.state.CommittedCount < len(a.state.Items) {
		liveItems = a.state.Items[a.state.CommittedCount:]
	}

	var liveLines []string
	if len(liveItems) > 0 {
		liveLines = append(liveLines, FormatLiveItems(liveItems, width, a.style)...)
	}
	if taskLines := FormatTasksStrip(a.state.Tasks, width, a.style); len(taskLines) > 0 {
		liveLines = append(liveLines, taskLines...)
	}
	if queueLines := FormatQueuesStrip(a.state.Queues, width, a.style); len(queueLines) > 0 {
		liveLines = append(liveLines, queueLines...)
	}
	// Everything below the approval box, laid out first: the box gets the rows that are left.
	footer := []string{a.style.Dim(strings.Repeat("─", width))}

	placeholderText := "Ask Albiagent anything… (/help for commands)"
	if a.state.Status == "running" {
		placeholderText = "Type to steer (Enter) or follow up (Alt+Enter)…"
	}
	prefixW := VisibleWidth(promptFirst)
	laid := a.composer.Layout(
		width,
		a.style.Bold(a.style.Blue(promptFirst)),
		a.style.Dim(promptCont),
		prefixW,
		maxComposerRows,
		a.style.Dim(placeholderText),
	)
	footer = append(footer, laid.Lines...)

	if a.completion != nil {
		footer = append(footer, FormatCompletionMenu(a.completion.items, a.completion.selectedIndex, width, a.style)...)
	}

	secretsStatus := a.opts.Secrets.Status()
	vaultWarning := FormatVaultAttention(secretsStatus, a.state.Provider) != ""
	cw := ActiveModelContextWindow(&secretsStatus, a.state.Provider, a.state.Model)
	runningTasks := 0
	for _, t := range a.state.Tasks {
		if t.Status == "running" {
			runningTasks++
		}
	}

	footer = append(footer, FormatStatusBar(StatusBarInfo{
		Provider:         a.state.Provider,
		Model:            a.state.Model,
		Cwd:              a.state.Cwd,
		Status:           a.state.Status,
		ContextTokens:    a.state.Context,
		ContextWindow:    cw,
		RunningTasks:     runningTasks,
		PendingApprovals: len(a.state.Pending),
		VaultWarning:     vaultWarning,
		Hint:             a.hintMessage,
	}, width, a.style)...)

	if len(a.state.Pending) > 0 {
		pending := &a.state.Pending[0]
		room := liveRegionRows(a.terminal.Rows()) - len(footer)
		if len(liveLines) > 0 {
			room-- // for the renderer's "lines above" marker, so it never lands on the box
		}
		banner := FormatApprovalBanner(pending, len(a.state.Pending), a.composer.Text() == "", width, a.style, room)
		if !banner.Complete && !pending.printed {
			pending.printed = true
			commitLines = append(commitLines, FormatApprovalRequest(pending, width, a.style)...)
		}
		liveLines = append(liveLines, banner.Lines...)
	}

	composerRowOffset := len(liveLines) + 1
	liveLines = append(liveLines, footer...)

	cursor := &CursorPos{
		Row: composerRowOffset + laid.Cursor.Row,
		Col: laid.Cursor.Col,
	}
	a.renderer.Render(RenderFrame{
		CommitLines: commitLines,
		LiveLines:   liveLines,
		Cursor:      cursor,
	})
}

// RunTui runs an interactive TUI session until closed by user or context cancellation.
func RunTui(ctx context.Context, opts TuiOptions) error {
	app := NewTuiApp(opts)
	return app.Run(ctx)
}
