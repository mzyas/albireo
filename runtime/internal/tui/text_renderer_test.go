package tui

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/mzyas/albiagent/runtime/internal/core"
	"github.com/mzyas/albiagent/runtime/internal/types"
)

func TestSanitizeTerminalText(t *testing.T) {
	malicious := "hello\x1b]52;c;c2VjcmV0\x07 \x1b[2J\x1b[Hworld\x1bPfoo\x1b\\\u009b31m\x00\x08\r\n中文\tok"
	clean := SanitizeTerminalText(malicious)
	if clean != "hello world\n中文  ok" {
		t.Fatalf("unexpected sanitized output: %q", clean)
	}
}

func TestGraphemeWidthAndVisibleWidth(t *testing.T) {
	if got := GraphemeWidth("a"); got != 1 {
		t.Fatalf("expected width 1 for 'a', got %d", got)
	}
	if got := GraphemeWidth("中"); got != 2 {
		t.Fatalf("expected width 2 for '中', got %d", got)
	}
	if got := GraphemeWidth("e\u0301"); got != 1 {
		t.Fatalf("expected width 1 for combining accent, got %d", got)
	}
	if got := GraphemeWidth("🚀"); got != 2 {
		t.Fatalf("expected width 2 for rocket emoji, got %d", got)
	}
	if got := GraphemeWidth("👨\u200d👩\u200d👧"); got != 2 {
		t.Fatalf("expected width 2 for ZWJ family emoji, got %d", got)
	}
	if got := VisibleWidth("\x1b[34m你好ab\x1b[39m"); got != 6 {
		t.Fatalf("expected visible width 6, got %d", got)
	}
	if got := VisibleWidth(TruncateWidth("\x1b[34m你好世界123\x1b[39m", 7)); got != 7 {
		t.Fatalf("expected truncated width 7, got %d", got)
	}
}

func TestWrapStyledLine(t *testing.T) {
	style := CreateStyle(true)
	styled := style.Blue("你好世界hello") + " end"
	wrapped := WrapStyledLine(styled, 6)
	if len(wrapped) < 3 {
		t.Fatalf("expected >=3 wrapped lines, got %d (%v)", len(wrapped), wrapped)
	}
	for _, line := range wrapped {
		if w := VisibleWidth(line); w > 6 {
			t.Fatalf("line width exceeded 6: %d (%q)", w, line)
		}
	}
	if got := StripSGR(strings.Join(wrapped, "")); got != "你好世界hello end" {
		t.Fatalf("wrapped text corrupted: %q", got)
	}
	if !strings.Contains(wrapped[0], "\x1b[34m") || !strings.HasSuffix(wrapped[0], "\x1b[0m") {
		t.Fatalf("first line did not open/reset SGR cleanly: %q", wrapped[0])
	}
	if !strings.HasPrefix(wrapped[1], "\x1b[34m") {
		t.Fatalf("continuation line did not reopen SGR: %q", wrapped[1])
	}
}

func TestScreenRendererDiffCommitClampResize(t *testing.T) {
	term := NewMemoryTerminalIO(MemoryTerminalOptions{Columns: 40, Rows: 6})
	renderer := NewScreenRenderer(term)

	// Frame 1: initial live zone
	renderer.Render(RenderFrame{
		LiveLines: []string{"line 0", "line 1", "> hi"},
		Cursor:    &CursorPos{Row: 2, Col: 4},
	})
	firstOut := term.Output()
	if !strings.Contains(firstOut, BSU) || !strings.Contains(firstOut, ESU) {
		t.Fatalf("missing BSU/ESU in initial render: %q", firstOut)
	}
	if !strings.Contains(firstOut, "line 0\nline 1\n> hi") {
		t.Fatalf("unexpected initial live output: %q", firstOut)
	}

	// Frame 2: only line 1 changed -> line 0 and line 2 should not be rewritten
	term.ClearWrites()
	renderer.Render(RenderFrame{
		LiveLines: []string{"line 0", "line 1 updated", "> hi"},
		Cursor:    &CursorPos{Row: 2, Col: 4},
	})
	diffOut := term.Output()
	if strings.Contains(diffOut, "line 0") || !strings.Contains(diffOut, "line 1 updated") || strings.Contains(diffOut, "> hi") {
		t.Fatalf("unexpected line-level diff output: %q", diffOut)
	}

	// Frame 3: cursor-only update -> no text lines rewritten
	term.ClearWrites()
	renderer.Render(RenderFrame{
		LiveLines: []string{"line 0", "line 1 updated", "> hi"},
		Cursor:    &CursorPos{Row: 2, Col: 3},
	})
	cursorOut := term.Output()
	if strings.Contains(cursorOut, "line 1") || !strings.Contains(cursorOut, "\r\x1b[3C") {
		t.Fatalf("unexpected cursor-only output: %q", cursorOut)
	}

	// Frame 4: commitLines emitted into scrollback and live zone clamped to rows - 1 = 5
	term.ClearWrites()
	renderer.Render(RenderFrame{
		CommitLines: []string{"committed entry"},
		LiveLines:   []string{"a", "b", "c", "d", "e", "f", "g"},
		Cursor:      &CursorPos{Row: 6, Col: 1},
	})
	commitOut := term.Output()
	if !strings.Contains(commitOut, "\r\x1b[Jcommitted entry\n") || !strings.Contains(commitOut, "… (3 lines above)") || strings.Contains(commitOut, "\na\n") {
		t.Fatalf("unexpected commit/clamp output: %q", commitOut)
	}

	// Frame 5: resize triggers clean full redraw with new width
	term.ClearWrites()
	term.Resize(20, 6)
	renderer.Render(RenderFrame{
		LiveLines: []string{"01234567890123456789012345"},
		Cursor:    &CursorPos{Row: 0, Col: 2},
	})
	resizeOut := term.Output()
	if !strings.Contains(resizeOut, "\r\x1b[J") || !strings.Contains(resizeOut, "0123456789012345678…") {
		t.Fatalf("unexpected resize output: %q", resizeOut)
	}

	renderer.Finalize()
}

func TestSanitizeInlineAndHeightShrink(t *testing.T) {
	style := CreateStyle(false)
	if got := SanitizeInlineText("a\r\nb\x1b[31m\nc"); got != "a b c" {
		t.Fatalf("unexpected inline sanitize: %q", got)
	}

	qLines := FormatQueuesStrip(core.QueuesSnapshot{
		Steer: []types.QueuedInput{{ID: "1", Kind: types.QueueSteer, Text: "line1\nline2", At: 1}},
	}, 80, style)
	if len(qLines) != 1 || strings.Contains(qLines[0], "\n") {
		t.Fatalf("unexpected queue strip lines: %v", qLines)
	}

	if strings.Contains(ToolSummary(json.RawMessage(`{"command":"echo safe\rrm -rf /"}`)), "\n") {
		t.Fatal("command tool summary leaked newline")
	}
	if strings.Contains(ToolSummary(json.RawMessage(`{"path":"foo\nbar"}`)), "\n") {
		t.Fatal("path tool summary leaked newline")
	}

	// Height-only shrink clamps upward cursor movement to rows - 1.
	term := NewMemoryTerminalIO(MemoryTerminalOptions{Columns: 40, Rows: 20})
	renderer := NewScreenRenderer(term)
	lines15 := make([]string, 15)
	for i := range lines15 {
		lines15[i] = fmt.Sprintf("row-%d", i)
	}
	renderer.Render(RenderFrame{LiveLines: lines15, Cursor: &CursorPos{Row: 14, Col: 0}})
	term.ClearWrites()
	term.Resize(40, 8)
	renderer.Render(RenderFrame{LiveLines: []string{"injected\nline", "bottom"}, Cursor: &CursorPos{Row: 1, Col: 0}})
	shrinkOut := term.Output()
	if !strings.Contains(shrinkOut, "\x1b[7A") || strings.Contains(shrinkOut, "\x1b[14A") || !strings.Contains(shrinkOut, "injected line") {
		t.Fatalf("unexpected height shrink output: %q", shrinkOut)
	}
	renderer.Finalize()
}

func TestRenderMarkdownGlobsMathFencesItalics(t *testing.T) {
	style := CreateStyle(true)
	globLines := RenderMarkdown("Check packages/*/dist/*.js and 2*3*4 and *real italic*.", 80, style)
	plain := StripSGR(strings.Join(globLines, "\n"))
	if !strings.Contains(plain, "packages/*/dist/*.js") || !strings.Contains(plain, "2*3*4") {
		t.Fatalf("globs/math corrupted: %q", plain)
	}
	if !strings.Contains(globLines[0], "\x1b[3mreal italic\x1b[23m") {
		t.Fatalf("italic styling missing: %q", globLines[0])
	}

	fenced := RenderMarkdown("````markdown\n```ts\nconst x = 1;\n```\n````", 80, style)
	plainFence := StripSGR(strings.Join(fenced, "\n"))
	for _, want := range []string{"│ ```ts", "│ const x = 1;", "│ ```"} {
		if !strings.Contains(plainFence, want) {
			t.Fatalf("expected %q in fenced markdown %q", want, plainFence)
		}
	}
}

func TestFormatApprovalBanner(t *testing.T) {
	style := CreateStyle(false)
	cmdParts := make([]string, 10)
	cmdParts[0] = "rm -rf ./important"
	for i := 1; i < 10; i++ {
		cmdParts[i] = fmt.Sprintf("echo step %d", i)
	}
	cmdJSON, _ := json.Marshal(map[string]any{"command": strings.Join(cmdParts, "\n")})
	cmdBanner := FormatApprovalBanner(&ApprovalRequest{
		ID:    "a1",
		Name:  "run_command",
		Input: cmdJSON,
		Risk:  core.RiskExec,
	}, 1, true, 80, style, 100).Lines
	if !slices.ContainsFunc(cmdBanner, func(l string) bool { return strings.Contains(l, "rm -rf ./important") }) ||
		!slices.ContainsFunc(cmdBanner, func(l string) bool { return strings.Contains(l, "(+2 more lines)") }) {
		t.Fatalf("unexpected run_command banner: %v", cmdBanner)
	}

	editJSON, _ := json.Marshal(map[string]any{
		"path":       "src/foo.ts",
		"old_string": "const dangerous = true;\nline2",
		"new_string": "a\nb\nc\nd\ne\nf",
	})
	editBanner := FormatApprovalBanner(&ApprovalRequest{
		ID:    "a2",
		Name:  "edit_file",
		Input: editJSON,
		Risk:  core.RiskWrite,
	}, 1, true, 80, style, 100).Lines
	if !slices.ContainsFunc(editBanner, func(l string) bool { return strings.Contains(l, "- const dangerous = true;") }) ||
		!slices.ContainsFunc(editBanner, func(l string) bool { return strings.Contains(l, "+ a") }) ||
		!slices.ContainsFunc(editBanner, func(l string) bool { return strings.Contains(l, "(+2 more added)") }) {
		t.Fatalf("unexpected edit_file banner: %v", editBanner)
	}
}
