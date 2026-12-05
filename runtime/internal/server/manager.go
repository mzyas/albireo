package server

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/mzyas/albiagent/runtime/internal/core"
	"github.com/mzyas/albiagent/runtime/internal/provider"
	"github.com/mzyas/albiagent/runtime/internal/store"
	"github.com/mzyas/albiagent/runtime/internal/tools"
	"github.com/mzyas/albiagent/runtime/internal/types"
	"github.com/mzyas/albiagent/runtime/internal/vault"
)

// ManagerErrorCode classifies SessionManager errors returned to panel/HTTP callers.
type ManagerErrorCode string

const (
	ManagerErrInvalid     ManagerErrorCode = "invalid"
	ManagerErrNotFound    ManagerErrorCode = "not_found"
	ManagerErrUnsupported ManagerErrorCode = "unsupported"
)

// ManagerError is a user-safe error emitted by SessionManager.
type ManagerError struct {
	Code    ManagerErrorCode
	Message string
}

func (e *ManagerError) Error() string {
	return e.Message
}

// CheckWorkspace validates that value names an existing directory that is not a filesystem root.
// Error messages never quote the path.
func CheckWorkspace(value string) (string, error) {
	if strings.TrimSpace(value) == "" {
		return "", &ManagerError{Code: ManagerErrInvalid, Message: "A workspace folder is required."}
	}
	if strings.ContainsRune(value, 0) || !filepath.IsAbs(value) {
		return "", &ManagerError{Code: ManagerErrInvalid, Message: "The workspace must be an absolute path."}
	}
	resolved, err := filepath.Abs(value)
	if err != nil {
		return "", &ManagerError{Code: ManagerErrInvalid, Message: "The workspace must be an absolute path."}
	}
	if filepath.Dir(resolved) == resolved {
		return "", &ManagerError{Code: ManagerErrInvalid, Message: "A drive or filesystem root can't be a workspace; pick a folder inside it."}
	}
	info, err := os.Stat(resolved)
	if err != nil || !info.IsDir() {
		return "", &ManagerError{Code: ManagerErrInvalid, Message: "That folder does not exist."}
	}
	return resolved, nil
}

// ResumeChoice picks the provider and optional pinned model for a resumed session.
func ResumeChoice(
	meta store.SessionMeta,
	registry types.ProviderLookup,
	fallback string,
	explicitProvider string,
	explicitModel string,
) (provID, model, note string) {
	provID = explicitProvider
	if provID == "" {
		if meta.Provider != "" && registry.Has(meta.Provider) {
			provID = meta.Provider
		} else {
			provID = fallback
			if meta.Provider != "" {
				note = fmt.Sprintf("the saved session used provider %q, which is not available; using %s", meta.Provider, fallback)
			}
		}
	}
	var savedModel string
	if provID == meta.Provider {
		if p, err := registry.Get(provID); err == nil && meta.Model != p.DefaultModel() {
			savedModel = meta.Model
		}
	}
	if explicitModel != "" {
		model = explicitModel
	} else {
		model = savedModel
	}
	return provID, model, note
}

// ManagerOptions configures NewSessionManager.
type ManagerOptions struct {
	Registry         *provider.Registry
	Tools            []*core.Tool
	AutoApprove      []core.Risk
	Store            *store.SessionStore
	Save             *bool // defaults to true when Store != nil
	Provider         string
	Cwd              string
	Artifacts        types.ArtifactStore
	AutoCompact      *core.AutoCompactOptions
	Secrets          types.SecretResolver
	DisableSubagents bool
	SkillsDir        string
	DisableSkills    bool
	McpConfigFile    string
	McpServers       []tools.McpServerConfig
	OnPackError      func(packID string, err error)
	OnSaveError      func(err error)
}

// CreateSessionOptions overrides workspace, provider, or model when creating a session.
type CreateSessionOptions struct {
	Cwd      string
	Provider string
	Model    string
}

// OpenOverrides allows CLI callers to override workspace, provider, or model on resume.
type OpenOverrides struct {
	Cwd      string
	Provider string
	Model    string
}

// ManagedSession represents one live Session managed by SessionManager.
type ManagedSession struct {
	ID        string
	Session   *core.Session
	CreatedAt int64
	Recording *store.Recording
}

const (
	maxSavedListed = 200
	changeDelay    = 40 * time.Millisecond
)

type openCall struct {
	done    chan struct{}
	managed *ManagedSession
	err     error
}

type eachBinding struct {
	added   func(*ManagedSession)
	removed func(*ManagedSession)
}

// SessionManager orchestrates multiple concurrent live and persisted Sessions.
type SessionManager struct {
	options   ManagerOptions
	canCreate bool

	mu        sync.Mutex
	live      map[string]*ManagedSession
	liveOrder []string
	primaryID *string
	opening   map[string]*openCall
	stops     map[string]func()

	changeListeners  map[int]func()
	addedListeners   map[int]func(*ManagedSession)
	removedListeners map[int]func(*ManagedSession)
	nextListenerID   int
	changeTimer      *time.Timer
	disposed         bool
}

// NewSessionManager constructs a multi-session manager.
func NewSessionManager(opts ManagerOptions) *SessionManager {
	return &SessionManager{
		options:          opts,
		canCreate:        true,
		live:             make(map[string]*ManagedSession),
		opening:          make(map[string]*openCall),
		stops:            make(map[string]func()),
		changeListeners:  make(map[int]func()),
		addedListeners:   make(map[int]func(*ManagedSession)),
		removedListeners: make(map[int]func(*ManagedSession)),
	}
}

// SingleSessionManager wraps one pre-built Session with canCreate=false.
func SingleSessionManager(sess *core.Session) *SessionManager {
	m := &SessionManager{
		options: ManagerOptions{
			Registry: provider.NewRegistry(),
			Cwd:      sess.Cwd(),
		},
		canCreate:        false,
		live:             make(map[string]*ManagedSession),
		opening:          make(map[string]*openCall),
		stops:            make(map[string]func()),
		changeListeners:  make(map[int]func()),
		addedListeners:   make(map[int]func(*ManagedSession)),
		removedListeners: make(map[int]func(*ManagedSession)),
	}
	m.add(&ManagedSession{
		ID:        store.NewSessionID(),
		Session:   sess,
		CreatedAt: time.Now().UnixMilli(),
	})
	return m
}

func (m *SessionManager) CanCreate() bool { return m.canCreate }
func (m *SessionManager) Cwd() string     { return m.options.Cwd }
func (m *SessionManager) Provider() string {
	return m.options.Provider
}

func (m *SessionManager) Primary() *ManagedSession {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.primaryID == nil {
		return nil
	}
	return m.live[*m.primaryID]
}

func (m *SessionManager) Get(id string) *ManagedSession {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.live[id]
}

func (m *SessionManager) Sessions() []*ManagedSession {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]*ManagedSession, 0, len(m.liveOrder))
	for _, id := range m.liveOrder {
		if ms := m.live[id]; ms != nil {
			out = append(out, ms)
		}
	}
	return out
}

func (m *SessionManager) requireCreate() error {
	if !m.canCreate {
		return &ManagerError{Code: ManagerErrUnsupported, Message: "This server runs a single session."}
	}
	return nil
}

// Create starts a new Session in the validated workspace directory.
func (m *SessionManager) Create(ctx context.Context, opts CreateSessionOptions) (*ManagedSession, error) {
	if err := m.requireCreate(); err != nil {
		return nil, err
	}
	rawCwd := opts.Cwd
	if rawCwd == "" {
		rawCwd = m.options.Cwd
	}
	cwd, err := CheckWorkspace(rawCwd)
	if err != nil {
		return nil, err
	}
	provID := opts.Provider
	if provID == "" {
		provID = m.options.Provider
	}
	if m.options.Registry == nil || !m.options.Registry.Has(provID) {
		return nil, &ManagerError{Code: ManagerErrInvalid, Message: fmt.Sprintf("Unknown provider %q.", provID)}
	}
	sess, err := m.build(ctx, buildSessionParams{
		cwd:      cwd,
		provider: provID,
		model:    opts.Model,
	})
	if err != nil {
		return nil, err
	}
	return m.start(sess, cwd), nil
}

// Open brings a saved session into memory (single-flight by id) or returns the already-live session.
func (m *SessionManager) Open(ctx context.Context, id string, overrides OpenOverrides) (*ManagedSession, error) {
	if err := m.requireCreate(); err != nil {
		return nil, err
	}

	m.mu.Lock()
	if live, ok := m.live[id]; ok {
		m.mu.Unlock()
		return live, nil
	}
	if inflight, ok := m.opening[id]; ok {
		m.mu.Unlock()
		select {
		case <-inflight.done:
			return inflight.managed, inflight.err
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	call := &openCall{done: make(chan struct{})}
	m.opening[id] = call
	m.mu.Unlock()

	defer func() {
		m.mu.Lock()
		delete(m.opening, id)
		m.mu.Unlock()
		close(call.done)
	}()

	managed, err := m.restore(ctx, id, overrides)
	call.managed = managed
	call.err = err
	return managed, err
}

// Delete aborts, stops recording, disposes, forgets, and deletes the saved session on disk.
func (m *SessionManager) Delete(ctx context.Context, id string) error {
	if err := m.requireCreate(); err != nil {
		return err
	}
	m.mu.Lock()
	managed := m.live[id]
	hasStore := m.options.Store != nil
	m.mu.Unlock()

	if managed == nil && !hasStore {
		return &ManagerError{Code: ManagerErrNotFound, Message: "No session with that id."}
	}
	if managed != nil {
		m.stop(ctx, managed)
	}
	if m.options.Store != nil {
		if err := m.options.Store.Delete(id); err != nil {
			var se *store.Error
			if managed != nil && errors.As(err, &se) && se.Code == store.ErrNotFound {
				return nil
			}
			return toManagerError(err)
		}
	}
	return nil
}

// Flush waits until all queued recording writes across live sessions have been written to disk.
func (m *SessionManager) Flush() {
	for _, ms := range m.Sessions() {
		if ms.Recording != nil {
			ms.Recording.Flush()
		}
	}
}

// Dispose aborts every live session, flushes recordings, disposes background tasks/packs, and clears timers.
func (m *SessionManager) Dispose(ctx context.Context) error {
	all := m.Sessions()
	for _, ms := range all {
		ms.Session.Abort()
	}
	// Turns run on their own goroutines and may still be committing a message, so let the aborted ones
	// wind down before their recordings close. (The TS manager can close them at once: it is single-threaded.)
	waitCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	for _, ms := range all {
		_ = ms.Session.WaitForIdle(waitCtx)
	}
	cancel()
	for _, ms := range all {
		if ms.Recording != nil {
			ms.Recording.Stop()
		}
	}
	m.Flush()
	for _, ms := range all {
		_ = ms.Session.Dispose(ctx)
		m.forget(ms)
	}

	m.mu.Lock()
	m.disposed = true
	if m.changeTimer != nil {
		m.changeTimer.Stop()
		m.changeTimer = nil
	}
	m.changeListeners = make(map[int]func())
	m.mu.Unlock()
	return nil
}

// List merges persisted sessions with live sessions, sorted newest first.
func (m *SessionManager) List() (SessionsResponse, error) {
	var saved []store.SessionMeta
	if m.options.Store != nil {
		list, err := m.options.Store.List(store.ListFilter{})
		if err == nil {
			if len(list) > maxSavedListed {
				list = list[:maxSavedListed]
			}
			saved = list
		}
	}

	rows := make(map[string]SessionSummary, len(saved)+8)
	for _, meta := range saved {
		rows[meta.ID] = SessionSummary{
			ID:           meta.ID,
			Title:        meta.Title,
			Cwd:          meta.Cwd,
			Provider:     meta.Provider,
			Model:        meta.Model,
			CreatedAt:    meta.CreatedAt,
			UpdatedAt:    meta.UpdatedAt,
			MessageCount: meta.MessageCount,
			Live:         false,
			Status:       "idle",
			Pending:      0,
		}
	}
	for _, ms := range m.Sessions() {
		rows[ms.ID] = m.Summarize(ms)
	}

	sessions := make([]SessionSummary, 0, len(rows))
	for _, row := range rows {
		sessions = append(sessions, row)
	}
	sort.Slice(sessions, func(i, j int) bool {
		if sessions[i].UpdatedAt != sessions[j].UpdatedAt {
			return sessions[i].UpdatedAt > sessions[j].UpdatedAt
		}
		return sessions[i].ID > sessions[j].ID
	})

	var workspaces []string
	for _, row := range sessions {
		if !containsSameDir(workspaces, row.Cwd) {
			workspaces = append(workspaces, row.Cwd)
		}
	}
	if !containsSameDir(workspaces, m.options.Cwd) {
		workspaces = append(workspaces, m.options.Cwd)
	}
	if workspaces == nil {
		workspaces = []string{}
	}

	m.mu.Lock()
	var primaryCopy *string
	if m.primaryID != nil {
		p := *m.primaryID
		primaryCopy = &p
	}
	m.mu.Unlock()

	return SessionsResponse{
		Sessions:   sessions,
		Workspaces: workspaces,
		Primary:    primaryCopy,
		CanCreate:  m.canCreate,
		Cwd:        m.options.Cwd,
	}, nil
}

func containsSameDir(list []string, target string) bool {
	for _, item := range list {
		if store.SameDir(item, target) {
			return true
		}
	}
	return false
}

// Summarize builds a SessionSummary snapshot for a live ManagedSession.
func (m *SessionManager) Summarize(ms *ManagedSession) SessionSummary {
	hist := ms.Session.History()
	title := ""
	updatedAt := ms.CreatedAt
	msgCount := len(hist)

	if ms.Recording != nil {
		info := ms.Recording.Info()
		title = info.Title
		updatedAt = info.UpdatedAt
		msgCount = info.MessageCount
	}
	if title == "" {
		for _, msg := range hist {
			if msg.Role == "user" {
				if t := store.TitleFromMessage(msg); t != "" {
					title = t
					break
				}
			}
		}
	}
	if ms.Recording == nil {
		var lastAt int64
		for _, msg := range hist {
			if msg.Meta != nil && msg.Meta.At > lastAt {
				lastAt = msg.Meta.At
			}
		}
		if lastAt > 0 {
			updatedAt = lastAt
		}
	}

	return SessionSummary{
		ID:           ms.ID,
		Title:        title,
		Cwd:          ms.Session.Cwd(),
		Provider:     ms.Session.ProviderID(),
		Model:        ms.Session.Model(),
		CreatedAt:    ms.CreatedAt,
		UpdatedAt:    updatedAt,
		MessageCount: msgCount,
		Live:         true,
		Status:       ms.Session.Status(),
		Pending:      ms.Session.PendingApprovals(),
	}
}

// OnChange subscribes a debounced listener invoked whenever the session list or live session states change.
func (m *SessionManager) OnChange(fn func()) func() {
	m.mu.Lock()
	id := m.nextListenerID
	m.nextListenerID++
	m.changeListeners[id] = fn
	m.mu.Unlock()
	return func() {
		m.mu.Lock()
		delete(m.changeListeners, id)
		m.mu.Unlock()
	}
}

// OnRemoved subscribes a listener invoked when a live session is removed (deleted or disposed).
func (m *SessionManager) OnRemoved(fn func(*ManagedSession)) func() {
	m.mu.Lock()
	id := m.nextListenerID
	m.nextListenerID++
	m.removedListeners[id] = fn
	m.mu.Unlock()
	return func() {
		m.mu.Lock()
		delete(m.removedListeners, id)
		m.mu.Unlock()
	}
}

// Each invokes visit for every live session now and each future one, calling returned cleanups on removal or unsubscribe.
func (m *SessionManager) Each(visit func(sess *core.Session, id string) func()) func() {
	var cleanMu sync.Mutex
	cleanups := make(map[string]func())

	onAdded := func(ms *ManagedSession) {
		cleanup := visit(ms.Session, ms.ID)
		if cleanup != nil {
			cleanMu.Lock()
			cleanups[ms.ID] = cleanup
			cleanMu.Unlock()
		}
	}
	onRemoved := func(ms *ManagedSession) {
		cleanMu.Lock()
		fn := cleanups[ms.ID]
		delete(cleanups, ms.ID)
		cleanMu.Unlock()
		if fn != nil {
			fn()
		}
	}

	m.mu.Lock()
	addID := m.nextListenerID
	m.nextListenerID++
	remID := m.nextListenerID
	m.nextListenerID++
	m.addedListeners[addID] = onAdded
	m.removedListeners[remID] = onRemoved
	existing := make([]*ManagedSession, 0, len(m.liveOrder))
	for _, id := range m.liveOrder {
		if ms := m.live[id]; ms != nil {
			existing = append(existing, ms)
		}
	}
	m.mu.Unlock()

	for _, ms := range existing {
		onAdded(ms)
	}

	return func() {
		m.mu.Lock()
		delete(m.addedListeners, addID)
		delete(m.removedListeners, remID)
		m.mu.Unlock()

		cleanMu.Lock()
		toRun := make([]func(), 0, len(cleanups))
		for _, fn := range cleanups {
			toRun = append(toRun, fn)
		}
		cleanups = make(map[string]func())
		cleanMu.Unlock()

		for _, fn := range toRun {
			fn()
		}
	}
}

type buildSessionParams struct {
	cwd      string
	provider string
	model    string
	history  []types.Message
	tree     *types.SessionTreeState
}

func hasToolWithName(list []*core.Tool, name string) bool {
	for _, t := range list {
		if t != nil && t.Name == name {
			return true
		}
	}
	return false
}

func (m *SessionManager) build(ctx context.Context, p buildSessionParams) (*core.Session, error) {
	var mcpPacks []*core.CapabilityPack
	disposeMcp := func() {
		for _, mp := range mcpPacks {
			if mp.Dispose != nil {
				_ = mp.Dispose(context.Background())
			}
		}
	}

	var packs []*core.CapabilityPack
	if m.options.Artifacts != nil && !hasToolWithName(m.options.Tools, "read_artifact") {
		packs = append(packs, core.CreateArtifactPack(m.options.Artifacts))
	}
	if !m.options.DisableSubagents && !hasToolWithName(m.options.Tools, "spawn_subagent") {
		packs = append(packs, core.CreateSubagentPack())
	}

	var skills []core.SkillEntry
	if !m.options.DisableSkills {
		skills = core.DiscoverSkills(core.DefaultWorkspaceSkillRoots(p.cwd, m.options.SkillsDir))
	}

	var mcpConfigs []tools.McpServerConfig
	if m.options.McpConfigFile != "" {
		cfgs, err := tools.LoadMcpConfig(m.options.McpConfigFile)
		if err != nil {
			if m.options.OnPackError != nil {
				m.options.OnPackError("mcp", err)
			}
		} else {
			mcpConfigs = append(mcpConfigs, cfgs...)
		}
	}
	if len(m.options.McpServers) > 0 {
		mcpConfigs = append(mcpConfigs, m.options.McpServers...)
	}

	if len(mcpConfigs) > 0 {
		results := make([]*core.CapabilityPack, len(mcpConfigs))
		errs := make([]error, len(mcpConfigs))
		var wg sync.WaitGroup
		wg.Add(len(mcpConfigs))
		for i, cfg := range mcpConfigs {
			go func(idx int, serverCfg tools.McpServerConfig) {
				defer wg.Done()
				results[idx], errs[idx] = tools.CreateMcpPack(ctx, serverCfg, tools.McpPackOptions{Secrets: m.options.Secrets})
			}(i, cfg)
		}
		wg.Wait()
		for i, cfg := range mcpConfigs {
			if errs[i] != nil {
				if m.options.OnPackError != nil {
					m.options.OnPackError("mcp:"+cfg.ID, errs[i])
				}
			} else if results[i] != nil {
				mcpPacks = append(mcpPacks, results[i])
			}
		}
	}
	packs = append(packs, mcpPacks...)

	sess, err := core.NewSession(core.SessionOptions{
		Providers:    m.options.Registry,
		Provider:     p.provider,
		Model:        p.model,
		Tools:        m.options.Tools,
		Packs:        packs,
		Cwd:          p.cwd,
		AutoApprove:  m.options.AutoApprove,
		Artifacts:    m.options.Artifacts,
		AutoCompact:  m.options.AutoCompact,
		Secrets:      m.options.Secrets,
		Instructions: core.LoadInstructions(p.cwd),
		Skills:       skills,
		History:      p.history,
		Tree:         p.tree,
	})
	if err != nil {
		disposeMcp()
		return nil, &ManagerError{Code: ManagerErrInvalid, Message: err.Error()}
	}
	return sess, nil
}

func (m *SessionManager) shouldSave() bool {
	if m.options.Store == nil {
		return false
	}
	if m.options.Save != nil {
		return *m.options.Save
	}
	return true
}

func (m *SessionManager) start(sess *core.Session, cwd string) *ManagedSession {
	var rec *store.Recording
	id := store.NewSessionID()
	if m.shouldSave() {
		rec = m.options.Store.Record(sess.ProviderID(), sess.Model(), cwd, store.RecordingOptions{
			OnError: m.options.OnSaveError,
		})
		id = rec.ID
	}
	ms := &ManagedSession{
		ID:        id,
		Session:   sess,
		CreatedAt: time.Now().UnixMilli(),
		Recording: rec,
	}
	return m.add(ms)
}

func (m *SessionManager) restore(_ context.Context, id string, overrides OpenOverrides) (*ManagedSession, error) {
	st := m.options.Store
	if st == nil {
		return nil, &ManagerError{Code: ManagerErrNotFound, Message: "Sessions are not saved on this server."}
	}
	loaded, err := st.Load(id)
	if err != nil {
		return nil, toManagerError(err)
	}

	cwd := loaded.Meta.Cwd
	if overrides.Cwd != "" {
		cwd, err = CheckWorkspace(overrides.Cwd)
		if err != nil {
			return nil, err
		}
	} else if !isDirExists(cwd) {
		return nil, &ManagerError{
			Code:    ManagerErrInvalid,
			Message: fmt.Sprintf("This session's workspace (%s) no longer exists.", cwd),
		}
	}

	provID, modelID, _ := ResumeChoice(loaded.Meta, m.options.Registry, m.options.Provider, overrides.Provider, overrides.Model)
	sess, err := m.build(context.Background(), buildSessionParams{
		cwd:      cwd,
		provider: provID,
		model:    modelID,
		history:  loaded.Messages,
		tree:     loaded.Tree,
	})
	if err != nil {
		return nil, err
	}

	var rec *store.Recording
	if m.shouldSave() {
		rec, err = st.Resume(sess.ProviderID(), sess.Model(), loaded.Meta, len(sess.History()), store.RecordingOptions{
			OnError: m.options.OnSaveError,
		})
		if err != nil {
			_ = sess.Dispose(context.Background())
			return nil, toManagerError(err)
		}
	}
	return m.add(&ManagedSession{
		ID:        id,
		Session:   sess,
		CreatedAt: loaded.Meta.CreatedAt,
		Recording: rec,
	}), nil
}

func (m *SessionManager) add(ms *ManagedSession) *ManagedSession {
	sess := ms.Session
	offEv := sess.On(func(ev core.LoggedEvent) {
		if ev.Type == core.EventProviderChanged && ms.Recording != nil {
			ms.Recording.UpdateProvider(ev.Provider, ev.Model)
		}
		switch ev.Type {
		case core.EventStatus, core.EventApprovalRequest, core.EventApprovalResolved, core.EventProviderChanged:
			m.changed()
		}
	})
	offMsg := sess.OnMessage(func(types.Message) { m.changed() })
	offHist := sess.OnHistoryEvent(func(ev types.HistoryEvent) {
		if ms.Recording != nil {
			ms.Recording.RecordEvent(ev, len(sess.History()))
		}
		m.changed()
	})
	stopFn := func() {
		offEv()
		offMsg()
		offHist()
	}

	m.mu.Lock()
	m.live[ms.ID] = ms
	m.liveOrder = append(m.liveOrder, ms.ID)
	if m.primaryID == nil {
		id := ms.ID
		m.primaryID = &id
	}
	m.stops[ms.ID] = stopFn
	added := make([]func(*ManagedSession), 0, len(m.addedListeners))
	for _, fn := range m.addedListeners {
		added = append(added, fn)
	}
	m.mu.Unlock()

	for _, fn := range added {
		fn(ms)
	}
	m.changed()
	return ms
}

func (m *SessionManager) stop(ctx context.Context, ms *ManagedSession) {
	sess := ms.Session
	if sess.Status() == "running" {
		sess.Abort()
		waitCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		_ = sess.WaitForIdle(waitCtx)
		cancel()
	}
	if ms.Recording != nil {
		ms.Recording.Stop()
	}
	_ = sess.Dispose(ctx)
	m.forget(ms)
}

func (m *SessionManager) forget(ms *ManagedSession) {
	m.mu.Lock()
	cur, ok := m.live[ms.ID]
	if !ok || cur != ms {
		m.mu.Unlock()
		return
	}
	delete(m.live, ms.ID)
	for i, oid := range m.liveOrder {
		if oid == ms.ID {
			m.liveOrder = append(m.liveOrder[:i], m.liveOrder[i+1:]...)
			break
		}
	}
	stopFn := m.stops[ms.ID]
	delete(m.stops, ms.ID)
	if m.primaryID != nil && *m.primaryID == ms.ID {
		if len(m.liveOrder) > 0 {
			last := m.liveOrder[len(m.liveOrder)-1]
			m.primaryID = &last
		} else {
			m.primaryID = nil
		}
	}
	removed := make([]func(*ManagedSession), 0, len(m.removedListeners))
	for _, fn := range m.removedListeners {
		removed = append(removed, fn)
	}
	m.mu.Unlock()

	if stopFn != nil {
		stopFn()
	}
	for _, fn := range removed {
		fn(ms)
	}
	m.changed()
}

func (m *SessionManager) changed() {
	m.mu.Lock()
	if m.disposed || m.changeTimer != nil || len(m.changeListeners) == 0 {
		m.mu.Unlock()
		return
	}
	m.changeTimer = time.AfterFunc(changeDelay, func() {
		m.mu.Lock()
		m.changeTimer = nil
		listeners := make([]func(), 0, len(m.changeListeners))
		for _, fn := range m.changeListeners {
			listeners = append(listeners, fn)
		}
		m.mu.Unlock()
		for _, fn := range listeners {
			fn()
		}
	})
	m.mu.Unlock()
}

func isDirExists(p string) bool {
	info, err := os.Stat(p)
	return err == nil && info.IsDir()
}

func toManagerError(err error) *ManagerError {
	var me *ManagerError
	if errors.As(err, &me) {
		return me
	}
	var se *store.Error
	if errors.As(err, &se) {
		code := ManagerErrInvalid
		if se.Code == store.ErrNotFound {
			code = ManagerErrNotFound
		}
		return &ManagerError{Code: code, Message: se.Message}
	}
	return &ManagerError{Code: ManagerErrInvalid, Message: "The session could not be read."}
}

// ---- Vault SecretManager synchronization helpers -------------------------------------------------

type secretSyncHook struct {
	manager   *SessionManager
	registry  *provider.Registry
	factories map[string]provider.ProviderFactory
}

// NewSecretSyncHook creates a vault.SessionSyncHook bridging SecretManager updates to live Sessions.
func NewSecretSyncHook(manager *SessionManager, reg *provider.Registry, factories map[string]provider.ProviderFactory) vault.SessionSyncHook {
	return &secretSyncHook{
		manager:   manager,
		registry:  reg,
		factories: factories,
	}
}

func (h *secretSyncHook) ActiveProviderIDs() []string {
	sessions := h.manager.Sessions()
	seen := make(map[string]struct{}, len(sessions))
	out := make([]string, 0, len(sessions))
	for _, ms := range sessions {
		pid := ms.Session.ProviderID()
		if _, ok := seen[pid]; !ok {
			seen[pid] = struct{}{}
			out = append(out, pid)
		}
	}
	return out
}

func (h *secretSyncHook) RefreshIdleSessions(v *vault.VaultStore, cfg *vault.ProviderConfigStore) bool {
	provider.RegisterVaultProviders(h.registry, v, h.factories, cfg)
	waiting := false
	for _, ms := range h.manager.Sessions() {
		if ms.Session.Status() == "running" {
			waiting = true
		} else {
			_ = ms.Session.RefreshProvider()
		}
	}
	return waiting
}

// TrackSecrets watches every live session so finished turns flush pending vault refreshes
// and provider switches clean up retained removed providers.
func TrackSecrets(manager *SessionManager, sm *vault.SecretManager) func() {
	if sm == nil {
		return func() {}
	}
	return manager.Each(func(sess *core.Session, _ string) func() {
		off := sess.On(func(ev core.LoggedEvent) {
			if ev.Type == core.EventStatus && ev.State == "idle" {
				sm.NotifySessionIdle()
			}
			if ev.Type == core.EventProviderChanged && sm.Config != nil && len(sm.Config.Retained()) > 0 {
				_ = sm.ReloadProviderConfig()
			}
		})
		return func() {
			off()
			if sm.Config != nil && len(sm.Config.Retained()) > 0 {
				_ = sm.ReloadProviderConfig()
			}
		}
	})
}
