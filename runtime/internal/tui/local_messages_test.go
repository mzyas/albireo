package tui

import (
	"context"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/mzyas/albiagent/runtime/internal/types"
)

var screenToken = regexp.MustCompile(`\x1b\[[?>=<]?([0-9;]*)([a-zA-Z~])|\r|\n|[^\x1b\r\n]+`)

// screenOf returns what the terminal shows after everything written to it, scrollback included: it
// replays the cursor movement and erase sequences the renderer uses and ignores the rest.
func screenOf(output string) string {
	lines := [][]rune{nil}
	row, col := 0, 0
	for _, m := range screenToken.FindAllStringSubmatch(output, -1) {
		token, command := m[0], m[2]
		count, err := strconv.Atoi(m[1])
		if err != nil || count == 0 {
			count = 1
		}
		switch {
		case command == "A":
			row = max(0, row-count)
		case command == "B":
			row += count
		case command == "C":
			col += count
		case command == "K":
			lines[row] = lines[row][:min(col, len(lines[row]))]
		case command == "J":
			lines = lines[:row+1]
			lines[row] = lines[row][:min(col, len(lines[row]))]
		case command != "":
		case token == "\r":
			col = 0
		case token == "\n":
			row, col = row+1, 0
		default:
			text := []rune(token)
			for len(lines[row]) < col+len(text) {
				lines[row] = append(lines[row], ' ')
			}
			copy(lines[row][col:], text)
			col += len(text)
		}
		for len(lines) <= row {
			lines = append(lines, nil)
		}
	}
	out := make([]string, len(lines))
	for i, line := range lines {
		out[i] = string(line)
	}
	return strings.Join(out, "\n")
}

func TestOwnMessagesLeaveAStreamingAnswerWhole(t *testing.T) {
	gate := make(chan struct{})
	pausing := &funcProvider{
		id:           "scripted",
		defaultModel: "m1",
		run: func(ctx context.Context, _ types.TurnRequest, onEvent func(types.StreamEvent)) (types.TurnResult, error) {
			onEvent(types.StreamEvent{Type: types.StreamTextDelta, Text: "The answer "})
			<-gate
			onEvent(types.StreamEvent{Type: types.StreamTextDelta, Text: "is forty-two."})
			<-gate
			return types.TurnResult{
				Message:    types.Message{Role: "assistant", Content: []types.ContentPart{{Type: "text", Text: "The answer is forty-two."}}},
				StopReason: types.StopReasonEndTurn,
				Usage:      types.Usage{InputTokens: 1, OutputTokens: 1},
			}, nil
		},
	}
	h := setupTuiHarness(t, nil, map[string]types.Provider{"scripted": pausing})
	defer close(gate) // frees the provider if the test fails early

	ready := make(chan TuiController, 1)
	done := make(chan error, 1)
	go func() {
		done <- RunTui(context.Background(), TuiOptions{
			Manager:          h.manager,
			Secrets:          h.secrets,
			InitialSessionID: h.managed.ID,
			Terminal:         h.terminal,
			OnReady:          func(c TuiController) { ready <- c },
		})
	}()
	controller := <-ready
	screen := func() string { return screenOf(h.terminal.Output()) }
	shows := func(text string) func() bool {
		return func() bool { return strings.Contains(screen(), text) }
	}

	h.terminal.EmitData("go\r")
	waitUntil(t, "first part of the answer", shows("The answer"))
	h.terminal.EmitData("/help\r")
	waitUntil(t, "/help output", shows("Slash commands"))
	gate <- struct{}{}
	waitUntil(t, "second part of the answer", shows("is forty-two."))

	// A host notice (a failed save, say) and a rejected command, with nothing more to stream after them.
	controller.PushNotice("disk is full")
	h.terminal.EmitData("/model nowhere m1\r")
	waitUntil(t, "/model error", shows("Unknown provider"))
	gate <- struct{}{}
	waitUntil(t, "turn finished", shows("○ idle"))

	shown := screen()
	if n := strings.Count(shown, "is forty-two."); n != 1 {
		t.Fatalf("the answer is printed %d times, want once:\n%s", n, shown)
	}
	if !strings.Contains(shown, "The answer is forty-two.") {
		t.Fatalf("the answer is not in one piece:\n%s", shown)
	}
	for _, message := range []string{"Slash commands", "disk is full", "Unknown provider"} {
		if strings.Index(shown, message) > strings.Index(shown, "The answer") {
			t.Fatalf("%q should be above the answer:\n%s", message, shown)
		}
	}

	h.terminal.EmitData("/exit\r")
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}
