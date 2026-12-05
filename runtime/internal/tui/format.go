package tui

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/mzyas/albiagent/runtime/internal/core"
	"github.com/mzyas/albiagent/runtime/internal/types"
	"github.com/mzyas/albiagent/runtime/internal/vault"
)

func sliceFirstRunes(s string, maxRunes int) string {
	r := []rune(s)
	if len(r) <= maxRunes {
		return s
	}
	return string(r[:maxRunes])
}

// FormatTokens formats token counters concisely (e.g. 950, 1.4k, 128k, 1.2M).
func FormatTokens(n int) string {
	if n < 1000 {
		return strconv.Itoa(n)
	}
	if n < 1_000_000 {
		if n < 10_000 {
			return fmt.Sprintf("%.1fk", float64(n)/1000.0)
		}
		return fmt.Sprintf("%.0fk", float64(n)/1000.0)
	}
	return fmt.Sprintf("%.1fM", float64(n)/1_000_000.0)
}

// ActiveModelContextWindow resolves the configured context window for (providerID, modelID).
func ActiveModelContextWindow(status *vault.SecretsStatus, providerID, modelID string) int {
	if status == nil || providerID == "" || modelID == "" {
		return 0
	}
	prov, ok := status.Providers[providerID]
	if !ok {
		return 0
	}
	for _, m := range prov.Models {
		if m.ID == modelID && m.ContextWindow != nil && *m.ContextWindow > 0 {
			return *m.ContextWindow
		}
	}
	return 0
}

// FormatContextUsage formats context token usage and optional percentage against window size.
func FormatContextUsage(contextTokens, contextWindow int) string {
	if contextWindow <= 0 {
		return FormatTokens(contextTokens)
	}
	pct := min(999, int(math.Round(float64(contextTokens)/float64(contextWindow)*100.0)))
	return fmt.Sprintf("%s/%s (%d%%)", FormatTokens(contextTokens), FormatTokens(contextWindow), pct)
}

// ToolSummary extracts a safe single-line summary of tool invocation arguments.
func ToolSummary(input json.RawMessage) string {
	if len(input) == 0 {
		return ""
	}
	var obj map[string]any
	if err := json.Unmarshal(input, &obj); err == nil && obj != nil {
		if cmd, ok := obj["command"].(string); ok {
			firstLine, _, _ := strings.Cut(SanitizeTerminalText(cmd), "\n")
			return sliceFirstRunes(SanitizeInlineText(firstLine), 120)
		}
		if p, ok := obj["path"].(string); ok {
			return SanitizeInlineText(p)
		}
	}
	raw := strings.TrimSpace(string(input))
	if raw == "" {
		raw = "null"
	}
	return sliceFirstRunes(SanitizeInlineText(raw), 120)
}

// ApprovalSection is one part of a request body; the approval box previews its head.
type ApprovalSection struct {
	Lines []string
	Noun  string // "lines" | "removed" | "added"
}

// ApprovalBannerBody holds everything a request would run or write.
type ApprovalBannerBody struct {
	Label        string
	Sections     []ApprovalSection
	Preformatted bool // a diff: every line starts with its "- " or "+ " marker
}

// ApprovalBody lays out run_command, write_file and edit_file in full, and any other input as indented JSON.
func ApprovalBody(name string, input json.RawMessage) ApprovalBannerBody {
	var obj map[string]any
	_ = json.Unmarshal(input, &obj)
	text := func(label, raw string) ApprovalBannerBody {
		return ApprovalBannerBody{Label: label, Sections: []ApprovalSection{{Lines: splitCleanLines(raw), Noun: "lines"}}}
	}
	switch name {
	case "run_command":
		if cmd, ok := obj["command"].(string); ok {
			return text("Command", cmd)
		}
	case "write_file":
		p, pOK := obj["path"].(string)
		contents, cOK := obj["contents"].(string)
		if pOK && cOK {
			return text(SanitizeInlineText(p), contents)
		}
	case "edit_file":
		if p, ok := obj["path"].(string); ok {
			side := func(key, marker, noun string) ApprovalSection {
				raw, _ := obj[key].(string)
				lines := strings.Split(SanitizeTerminalText(raw), "\n")
				for i := range lines {
					lines[i] = marker + lines[i]
				}
				return ApprovalSection{Lines: lines, Noun: noun}
			}
			return ApprovalBannerBody{
				Label:        SanitizeInlineText(p),
				Sections:     []ApprovalSection{side("old_string", "- ", "removed"), side("new_string", "+ ", "added")},
				Preformatted: true,
			}
		}
	}
	var indented bytes.Buffer
	if err := json.Indent(&indented, input, "", "  "); err != nil {
		return text("Input", string(input))
	}
	return text("Input", indented.String())
}

func splitCleanLines(raw string) []string {
	all := strings.Split(SanitizeTerminalText(raw), "\n")
	for len(all) > 0 && all[len(all)-1] == "" {
		all = all[:len(all)-1]
	}
	return all
}

func tailLines(raw string, maxLines int) (lines []string, hidden int) {
	all := splitCleanLines(raw)
	if len(all) <= maxLines {
		return all, 0
	}
	return all[len(all)-maxLines:], len(all) - maxLines
}

func formatToolCall(call *ToolCall, width int, style Style, verboseResult bool) []string {
	var out []string
	summary := ToolSummary(call.Input)
	name := SanitizeInlineText(call.Name)

	if call.Result == nil {
		var statusParts []string
		if call.Live != nil {
			if call.Live.HasStatus && call.Live.Status != "" {
				statusParts = append(statusParts, SanitizeInlineText(call.Live.Status))
			}
			if call.Live.Progress != nil {
				statusParts = append(statusParts, fmt.Sprintf("%d%%", int(math.Round(*call.Live.Progress*100))))
			}
		}
		extra := ""
		if len(statusParts) > 0 {
			extra = " " + style.Dim("("+strings.Join(statusParts, " · ")+")")
		}
		out = append(out, TruncateWidth(style.Blue("⠋")+" "+style.Bold(name)+" "+style.Dim(summary)+extra, width))
		if call.Live != nil && call.Live.Text != "" {
			lines, hidden := tailLines(call.Live.Text, 6)
			if hidden > 0 {
				out = append(out, style.Dim(fmt.Sprintf("  … (%d earlier lines)", hidden)))
			}
			for _, l := range lines {
				out = append(out, WrapStyledLine(style.Dim("  │ "+l), width)...)
			}
		}
		return out
	}

	icon := style.Green("✓")
	if call.Result.IsError {
		icon = style.Red("✗")
	}
	out = append(out, TruncateWidth(icon+" "+style.Bold(name)+" "+style.Dim(summary), width))
	if call.Result.IsError || verboseResult {
		maxLines := 8
		if call.Result.IsError {
			maxLines = 6
		}
		lines, hidden := tailLines(call.Result.Content, maxLines)
		if len(lines) > 0 {
			if hidden > 0 {
				out = append(out, style.Dim(fmt.Sprintf("  … (%d earlier lines)", hidden)))
			}
			for _, l := range lines {
				styled := style.Dim("  │ " + l)
				if call.Result.IsError {
					styled = style.Red("  │ " + l)
				}
				out = append(out, WrapStyledLine(styled, width)...)
			}
		}
	}
	return out
}

// FormatCommittedItem formats a finalized conversation item for primary scrollback output.
func FormatCommittedItem(item *ChatItem, width int, style Style) []string {
	maxW := max(10, width)
	switch item.Kind {
	case ItemUser:
		clean := SanitizeTerminalText(item.Text)
		wrapped := WrapStyledText(clean, max(4, maxW-2))
		out := make([]string, 0, len(wrapped)+1)
		out = append(out, "")
		for i, line := range wrapped {
			prefix := "  "
			if i == 0 {
				prefix = style.Bold(style.Blue("› "))
			}
			out = append(out, prefix+line)
		}
		return out
	case ItemAssistant:
		out := []string{""}
		if rt := strings.TrimSpace(item.Reasoning); rt != "" {
			out = append(out, style.dimThought(len([]rune(rt))))
		}
		if strings.TrimSpace(item.Text) != "" {
			out = append(out, RenderMarkdown(item.Text, maxW, style)...)
		}
		if len(out) > 1 {
			return out
		}
		return nil
	case ItemTools:
		var out []string
		for _, call := range item.Calls {
			out = append(out, formatToolCall(call, maxW, style, !item.Merge)...)
		}
		return out
	case ItemNotice:
		return WrapStyledText(style.Dim("· "+SanitizeTerminalText(item.Text)), maxW)
	case ItemError:
		return WrapStyledText(style.Red("✗ "+SanitizeTerminalText(item.Text)), maxW)
	}
	return nil
}

func (s Style) dimThought(chars int) string {
	return s.Dim(fmt.Sprintf("· thought (%d chars)", chars))
}

// FormatLiveItems formats streaming/in-progress items above the composer.
func FormatLiveItems(items []*ChatItem, width int, style Style) []string {
	maxW := max(10, width)
	var out []string
	for _, item := range items {
		switch item.Kind {
		case ItemAssistant:
			hasReasoning := strings.TrimSpace(item.Reasoning) != ""
			if hasReasoning {
				lines, _ := tailLines(item.Reasoning, 4)
				out = append(out, style.Dim("· thinking…"))
				for _, l := range lines {
					out = append(out, WrapStyledLine(style.Dim(style.Italic("  "+l)), maxW)...)
				}
			}
			if item.Text != "" {
				out = append(out, RenderMarkdown(item.Text, maxW, style)...)
			} else if !hasReasoning {
				out = append(out, style.Blue("⠋ thinking…"))
			}
		case ItemTools:
			for _, call := range item.Calls {
				out = append(out, formatToolCall(call, maxW, style, !item.Merge)...)
			}
		default:
			out = append(out, FormatCommittedItem(item, maxW, style)...)
		}
	}
	return out
}

const (
	previewLines     = 8
	previewDiffLines = 4
	// previewLineBytes is more than the approval box needs of any line; the rest only costs time on every frame.
	previewLineBytes = 2000
)

// layout returns the request body, kept on the request because it can hold a whole file and the box is
// redrawn on every frame.
func (r *ApprovalRequest) layout() *ApprovalBannerBody {
	if r.body == nil {
		body := ApprovalBody(r.Name, r.Input)
		r.body = &body
	}
	return r.body
}

func styleBodyLine(line string, body *ApprovalBannerBody, style Style) string {
	text := "  │ " + line
	switch {
	case !body.Preformatted:
		return text
	case strings.HasPrefix(line, "- "):
		return style.Red(text)
	default:
		return style.Green(text)
	}
}

// ApprovalBanner is the box shown while a request waits for an answer.
type ApprovalBanner struct {
	Lines []string
	// Complete is false when part of the request is missing from Lines: print FormatApprovalRequest above them.
	Complete bool
}

// FormatApprovalBanner renders the approval box. It takes no more than maxRows rows (as long as the
// header, the hint and the answer keys fit in them), so the renderer cannot cut those off.
func FormatApprovalBanner(req *ApprovalRequest, pendingCount int, composerEmpty bool, width int, style Style, maxRows int) ApprovalBanner {
	maxW := max(10, width)
	more := ""
	if pendingCount > 1 {
		more = fmt.Sprintf(" (+%d more)", pendingCount-1)
	}
	header := style.Bold(style.Gold("⚠ Approval required")) + " " + style.Bold(SanitizeInlineText(req.Name)) + " " + style.Dim(fmt.Sprintf("[%s]%s", req.Risk, more))
	top := []string{style.Gold(strings.Repeat("─", min(maxW, 60))), TruncateWidth(header, maxW)}

	var actions []string
	if composerEmpty {
		actions = append(actions, style.Green("[y / Enter]")+" Allow once")
		if req.ScopeKey != "" {
			actions = append(actions, style.Gold("[a]")+" Allow for session")
		}
		actions = append(actions, style.Red("[n / Esc]")+" Deny")
	} else {
		actions = append(actions, style.Green("[Ctrl+Y]")+" Allow once", style.Red("[Ctrl+N]")+" Deny", style.Dim("(clear input for y/a/n)"))
	}
	keys := WrapStyledLine("  "+strings.Join(actions, "  "), maxW)

	body := req.layout()
	label := style.Dim("  " + body.Label + ":")
	complete := VisibleWidth(header) <= maxW && VisibleWidth(label) <= maxW
	var detail []string
	if req.Reason != "" {
		detail = append(detail, WrapStyledText(style.Dim("  "+SanitizeTerminalText(req.Reason)), maxW)...)
	}
	detail = append(detail, TruncateWidth(label, maxW))
	limit := previewLines
	if body.Preformatted {
		limit = previewDiffLines
	}
	for _, section := range body.Sections {
		for _, line := range section.Lines[:min(limit, len(section.Lines))] {
			if len(line) > previewLineBytes {
				cut := previewLineBytes
				for !utf8.RuneStart(line[cut]) {
					cut--
				}
				line, complete = line[:cut], false
			}
			detail = append(detail, WrapStyledLine(styleBodyLine(line, body, style), maxW)...)
		}
		if hidden := len(section.Lines) - limit; hidden > 0 {
			complete = false
			detail = append(detail, style.Dim(fmt.Sprintf("  … (+%d more %s)", hidden, section.Noun)))
		}
	}

	fixed := len(top) + len(keys)
	if complete && fixed+len(detail) <= maxRows {
		return ApprovalBanner{Lines: slices.Concat(top, detail, keys), Complete: true}
	}
	hint := TruncateWidth(style.Gold("  ↑ Full request printed above"), maxW)
	room := min(len(detail), max(0, maxRows-fixed-1))
	lines := slices.Concat(top, detail[:room], []string{hint}, keys)
	// On a very small screen the decorative rule goes first.
	if len(lines) > maxRows {
		lines = lines[1:]
	}
	return ApprovalBanner{Lines: lines}
}

// FormatApprovalRequest renders the whole request for the terminal's scrollback: nothing in it is shortened.
func FormatApprovalRequest(req *ApprovalRequest, width int, style Style) []string {
	maxW := max(10, width)
	body := req.layout()
	out := []string{""}
	push := func(line string) { out = append(out, WrapStyledLine(line, maxW)...) }
	push(style.Gold("⚠ Full request awaiting approval:") + " " + style.Bold(SanitizeInlineText(req.Name)) + " " + style.Dim(fmt.Sprintf("[%s]", req.Risk)))
	if req.Reason != "" {
		for _, line := range strings.Split(SanitizeTerminalText(req.Reason), "\n") {
			push(style.Dim("  " + line))
		}
	}
	push(style.Dim("  " + body.Label + ":"))
	for _, section := range body.Sections {
		for _, line := range section.Lines {
			push(styleBodyLine(line, body, style))
		}
	}
	return out
}

// FormatQueuesStrip formats pending steer and follow-up user inputs.
func FormatQueuesStrip(queues core.QueuesSnapshot, width int, style Style) []string {
	var out []string
	for _, item := range queues.Steer {
		out = append(out, TruncateWidth(style.Gold("↳ steer:")+" "+SanitizeInlineText(item.Text), width))
	}
	for _, item := range queues.FollowUp {
		out = append(out, TruncateWidth(style.Blue("↳ follow-up:")+" "+SanitizeInlineText(item.Text), width))
	}
	if len(out) > 0 {
		last := len(out) - 1
		out[last] = TruncateWidth(out[last]+" "+style.Dim("[Ctrl+X cancel]"), width)
	}
	return out
}

// FormatTasksStrip renders running background task/subagent badges.
func FormatTasksStrip(tasks []types.BackgroundTaskState, width int, style Style) []string {
	var running []types.BackgroundTaskState
	for _, t := range tasks {
		if t.Status == types.TaskStatusRunning {
			running = append(running, t)
		}
	}
	if len(running) == 0 {
		return nil
	}
	out := make([]string, 0, min(4, len(running)+1))
	for i := 0; i < len(running) && i < 3; i++ {
		t := running[i]
		rawLabel := t.Label
		if rawLabel == "" {
			rawLabel = t.ID
		}
		label := SanitizeInlineText(rawLabel)
		prog := ""
		if t.Progress != "" {
			lines := strings.Split(t.Progress, "\n")
			prog = " · " + SanitizeInlineText(lines[len(lines)-1])
		}
		out = append(out, TruncateWidth(style.Blue("⚙")+" "+label+style.Dim(prog), width))
	}
	if len(running) > 3 {
		out = append(out, style.Dim(fmt.Sprintf("  … +%d running tasks", len(running)-3)))
	}
	return out
}

// CompletionDisplayItem holds one item displayed in the `@file` / `/command` menu.
type CompletionDisplayItem struct {
	Label       string
	Description string
	Replacement string
}

// FormatCompletionMenu renders up to 6 completion choices around selectedIndex.
func FormatCompletionMenu(items []CompletionDisplayItem, selectedIndex, width int, style Style) []string {
	if len(items) == 0 {
		return nil
	}
	const maxVisible = 6
	clamped := max(0, min(len(items)-1, selectedIndex))
	start := 0
	if len(items) > maxVisible {
		start = max(0, min(len(items)-maxVisible, clamped-maxVisible+1))
	}
	end := min(len(items), start+maxVisible)
	out := make([]string, 0, end-start)
	for i := start; i < end; i++ {
		item := items[i]
		active := i == clamped
		prefix := "  "
		label := SanitizeInlineText(item.Label)
		if active {
			prefix = style.Blue("❯ ")
			label = style.Bold(label)
		}
		desc := ""
		if item.Description != "" {
			desc = "  " + style.Dim(SanitizeInlineText(item.Description))
		}
		out = append(out, TruncateWidth(prefix+label+desc, width))
	}
	return out
}

// FormatVaultAttention returns an actionable warning when the active provider cannot run turns.
func FormatVaultAttention(status vault.SecretsStatus, currentProvider string) string {
	current, hasCurrent := status.Providers[currentProvider]
	needsVault := !hasCurrent || current.Auth != types.AuthModeNone
	needed := status.Error != "" ||
		status.ConfigError != "" ||
		(hasCurrent && current.Problem != "") ||
		(needsVault && (status.State != vault.StateUnlocked || !hasCurrent || !current.Configured))
	if !needed {
		return ""
	}
	if status.ConfigError != "" {
		return status.ConfigError
	}
	if hasCurrent && current.Problem != "" {
		return current.Problem
	}
	if status.Error != "" {
		return status.Error
	}
	if status.State == vault.StateLocked {
		return "Vault is locked. Run `albiagent --web` or unlock keys via CLI (`albiagent keys`)."
	}
	if status.State == vault.StateUninitialized {
		return fmt.Sprintf("No %s API key configured. Run `albiagent keys set %s` or use `--web`.", currentProvider, currentProvider)
	}
	return fmt.Sprintf("No %s API key saved. Run `albiagent keys set %s` or use `--web`.", currentProvider, currentProvider)
}

// StatusBarInfo captures metadata rendered on the bottom status footer.
type StatusBarInfo struct {
	Provider         string
	Model            string
	Cwd              string
	Status           string
	ContextTokens    int
	ContextWindow    int
	RunningTasks     int
	PendingApprovals int
	VaultWarning     bool
	Hint             string
}

// FormatStatusBar formats the 3-line bottom footer (divider, badges, keybind hints).
func FormatStatusBar(info StatusBarInfo, width int, style Style) []string {
	maxW := max(10, width)
	folder := "no-cwd"
	if info.Cwd != "" {
		folder = filepath.Base(info.Cwd)
		if folder == "" {
			folder = info.Cwd
		}
	}
	stateLabel := style.Green("○ idle")
	if info.Status == "running" {
		stateLabel = style.Blue("● running")
	}

	badges := []string{
		style.Bold(SanitizeInlineText(info.Provider)) + " · " + SanitizeInlineText(info.Model),
		SanitizeInlineText(folder),
		stateLabel,
	}
	if info.ContextTokens > 0 {
		badges = append(badges, "ctx "+FormatContextUsage(info.ContextTokens, info.ContextWindow))
	}
	if info.RunningTasks > 0 {
		plural := ""
		if info.RunningTasks > 1 {
			plural = "s"
		}
		badges = append(badges, style.Blue(fmt.Sprintf("%d task%s", info.RunningTasks, plural)))
	}
	if info.PendingApprovals > 0 {
		badges = append(badges, style.Gold(fmt.Sprintf("%d approval", info.PendingApprovals)))
	}
	if info.VaultWarning {
		badges = append(badges, style.Gold("key needed"))
	}

	divider := style.Dim(strings.Repeat("─", maxW))
	top := TruncateWidth(strings.Join(badges, style.Dim(" | ")), maxW)
	defaultHint := "Enter send · Shift/Alt+Enter or Ctrl+J newline · / commands · @ files · Ctrl+C×2 exit"
	if info.Status == "running" {
		defaultHint = "Esc abort · Enter steer · Alt+Enter follow-up · Ctrl+C stop"
	}
	hintText := defaultHint
	if info.Hint != "" {
		hintText = SanitizeInlineText(info.Hint)
	}
	bottom := TruncateWidth(style.Dim(hintText), maxW)
	return []string{divider, top, bottom}
}

// FormatContextSummary formats the `/context` diagnostic notice.
func FormatContextSummary(state *TuiChatState, secretsStatus *vault.SecretsStatus) string {
	cw := ActiveModelContextWindow(secretsStatus, state.Provider, state.Model)
	cwdLabel := state.Cwd
	if cwdLabel == "" {
		cwdLabel = "(none)"
	}

	instStr := "none"
	if len(state.Instructions) > 0 {
		parts := make([]string, len(state.Instructions))
		for i, f := range state.Instructions {
			trunc := ""
			if f.Truncated {
				trunc = ", truncated"
			}
			parts[i] = fmt.Sprintf("%s (%dB%s)", f.Path, f.Bytes, trunc)
		}
		instStr = strings.Join(parts, ", ")
	}

	skillStr := "none"
	if len(state.Skills) > 0 {
		parts := make([]string, len(state.Skills))
		for i, sk := range state.Skills {
			parts[i] = sk.Name
		}
		skillStr = strings.Join(parts, ", ")
	}

	lines := []string{
		fmt.Sprintf("Provider: %s · %s", state.Provider, state.Model),
		fmt.Sprintf("Workspace: %s", cwdLabel),
		fmt.Sprintf(
			"Context: %s (total in %s, out %s, cached %s)",
			FormatContextUsage(state.Context, cw),
			FormatTokens(state.Usage.Input),
			FormatTokens(state.Usage.Output),
			FormatTokens(state.Usage.CacheRead),
		),
		fmt.Sprintf("Instructions: %s", instStr),
		fmt.Sprintf("Skills: %s", skillStr),
	}
	return strings.Join(lines, "\n")
}

// FormatHelpText formats the `/help` slash command and keyboard shortcut guide.
func FormatHelpText() string {
	lines := []string{"Slash commands (run locally, never sent to the model):"}
	for _, c := range Commands {
		usage := c.Usage
		if usage == "" {
			usage = "/" + c.Name
		}
		lines = append(lines, fmt.Sprintf("  %-28s %s", usage, c.Summary))
	}
	lines = append(lines,
		"",
		"Shortcuts:",
		"  Enter                  Send (idle) / Steer (running)",
		"  Shift+Enter / Ctrl+J   Insert newline",
		"  Alt+Enter              Newline (idle) / Follow-up (running)",
		"  Tab                    Accept @file or /command completion",
		"  Esc                    Abort running turn / Deny approval (when input empty)",
		"  Ctrl+Y / Ctrl+N        Approve once / Deny pending tool call",
		"  Ctrl+X                 Cancel newest queued steer or follow-up",
		"  Ctrl+C                 Abort (running) / Clear input / Press twice to exit",
	)
	return strings.Join(lines, "\n")
}
