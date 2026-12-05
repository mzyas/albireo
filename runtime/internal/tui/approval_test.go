package tui

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mzyas/albiagent/runtime/internal/core"
	"github.com/mzyas/albiagent/runtime/internal/provider"
	"github.com/mzyas/albiagent/runtime/internal/tools"
	"github.com/mzyas/albiagent/runtime/internal/types"
)

func TestApprovalTooLongForItsBoxIsPrintedInFull(t *testing.T) {
	numbered := func(n int, format string) string {
		out := make([]string, n)
		for i := range out {
			out[i] = fmt.Sprintf(format, i)
		}
		return strings.Join(out, "\n")
	}
	call := func(name string, input map[string]any) provider.ScriptStep {
		return provider.ScriptStep{ToolCalls: []provider.ScriptedToolCall{{Name: name, Input: input}}}
	}
	h := setupTuiHarness(t, []provider.ScriptStep{
		call("run_command", map[string]any{"command": "echo FIRST-MARKER\n" + numbered(30, "echo step %d") + "\necho LAST-MARKER"}),
		call("run_command", map[string]any{"command": "echo WIDE-START " + strings.Repeat("x", 2400) + " ; echo WIDE-END"}),
		call("edit_file", map[string]any{"path": "README.md", "old_string": numbered(12, "OLD-%d;"), "new_string": numbered(12, "NEW-%d;")}),
		call("remote_search", map[string]any{"query": strings.Repeat("q", 3000) + " ARGS-END"}),
		call("run_command", map[string]any{"command": "echo SHORT"}),
		{Text: "All answered."},
	}, nil)
	// A tool the approval box has no special layout for.
	if err := h.managed.Session.SetTools(append(tools.BuiltinTools(), &core.Tool{
		Name:        "remote_search",
		Description: "searches",
		Risk:        core.RiskExec,
		InputSchema: map[string]any{"type": "object", "properties": map[string]any{"query": map[string]any{"type": "string"}}},
		Run: func(context.Context, map[string]any, core.ToolContext) (types.ToolOutput, error) {
			return types.ToolOutput{Text: "ok"}, nil
		},
	})); err != nil {
		t.Fatal(err)
	}
	h.terminal.Resize(90, 24)

	var mu sync.Mutex
	var controller TuiController
	doneCh := make(chan error, 1)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		doneCh <- RunTui(ctx, TuiOptions{
			Manager:          h.manager,
			Secrets:          h.secrets,
			InitialSessionID: h.managed.ID,
			Terminal:         h.terminal,
			OnReady: func(c TuiController) {
				mu.Lock()
				controller = c
				mu.Unlock()
			},
		})
	}()
	waitUntil(t, "controller ready", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return controller != nil
	})
	// Long lines wrap, so look for markers in the output with the line breaks removed.
	printed := func() string { return strings.ReplaceAll(h.terminal.Output(), "\n", "") }
	// A resize redraws the whole bottom region at once: exactly what is on screen below the scrollback.
	bottomRegion := func() string {
		rows := 23
		if h.terminal.Rows() == 23 {
			rows = 24
		}
		h.terminal.ClearWrites()
		h.terminal.Resize(90, rows)
		waitUntil(t, "redraw", func() bool { return len(h.terminal.Writes()) > 0 })
		return h.terminal.Writes()[0]
	}

	h.terminal.EmitData("go\r")
	for _, markers := range [][]string{
		{"echo FIRST-MARKER", "echo step 29", "echo LAST-MARKER"},
		{"WIDE-START", "WIDE-END"},
		{"- OLD-0;", "- OLD-11;", "+ NEW-0;", "+ NEW-11;"},
		{"ARGS-END"},
	} {
		last := markers[len(markers)-1]
		waitUntil(t, "the whole request up to "+last, func() bool {
			out := printed()
			for _, m := range markers {
				if !strings.Contains(out, m) {
					return false
				}
			}
			return h.managed.Session.PendingApprovals() == 1
		})
		screen := bottomRegion()
		for _, want := range []string{"Approval required", "Full request printed above", "Allow once"} {
			if !strings.Contains(screen, want) {
				t.Fatalf("%s: %q is missing from the bottom region:\n%s", last, want, screen)
			}
		}
		if rows := strings.Count(screen, "\n") + 1; rows >= h.terminal.Rows() {
			t.Fatalf("%s: bottom region has %d rows on a %d row screen", last, rows, h.terminal.Rows())
		}
		if strings.Contains(screen, "awaiting approval") {
			t.Fatalf("%s: the full request must be printed once, not on every frame", last)
		}
		h.terminal.ClearWrites()
		h.terminal.EmitData("n")
	}

	waitUntil(t, "short request", func() bool {
		return strings.Contains(printed(), "echo SHORT") && strings.Contains(printed(), "Allow once")
	})
	if strings.Contains(printed(), "awaiting approval") {
		t.Fatal("a request that fits must not be printed twice")
	}
	h.terminal.EmitData("n")
	waitUntil(t, "turn finished", func() bool { return strings.Contains(printed(), "All answered.") })

	h.terminal.EmitData("/exit\r")
	select {
	case err := <-doneCh:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(4 * time.Second):
		t.Fatal("TUI did not exit")
	}
}
