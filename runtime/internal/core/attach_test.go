package core

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/mzyas/albiagent/runtime/internal/types"
)

// attachWhile subscribes again and again while run streams, the way a panel connecting mid-turn does,
// and checks that each late client's snapshot plus the deltas it then receives is exactly the stream:
// nothing twice, nothing missing.
func attachWhile(t *testing.T, sess *Session, kind KernelEventType, draft func(Snapshot) (string, bool), full string) {
	t.Helper()
	type client struct {
		mu    sync.Mutex
		draft string
		later strings.Builder
	}
	done := make(chan error, 1)
	go func() { done <- sess.Send(context.Background(), "hi") }()

	var clients []*client
	for running := true; running; {
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
			running = false
		default:
			if _, streaming := draft(sess.Snapshot()); !streaming || len(clients) >= 300 {
				continue
			}
			c := &client{}
			snap, off := sess.SnapshotAndSubscribe(func(ev LoggedEvent) {
				if ev.Type == kind {
					c.mu.Lock()
					c.later.WriteString(ev.Text)
					c.mu.Unlock()
				}
			})
			text, streaming := draft(snap)
			if !streaming {
				off()
				continue
			}
			c.draft = text
			clients = append(clients, c)
		}
	}

	if len(clients) == 0 {
		t.Fatal("no client attached mid-stream")
	}
	wrong := 0
	for _, c := range clients {
		if c.draft+c.later.String() != full {
			wrong++
		}
	}
	if wrong > 0 {
		t.Fatalf("%d of %d clients that attached mid-stream saw a different text than was streamed", wrong, len(clients))
	}
}

func numbered(n int) ([]string, string) {
	parts := make([]string, n)
	for i := range parts {
		parts[i] = strconv.Itoa(i) + ","
	}
	return parts, strings.Join(parts, "")
}

func TestAttachingMidAnswerRepeatsNothing(t *testing.T) {
	parts, full := numbered(20_000)
	sess := newDeltaSession(t, &deltaProvider{text: parts})
	attachWhile(t, sess, EventTextDelta, func(s Snapshot) (string, bool) {
		if s.Live == nil {
			return "", false
		}
		return s.Live.Text, true
	}, full)
}

func TestAttachingMidToolOutputRepeatsNothing(t *testing.T) {
	parts, full := numbered(4_000) // short enough that the live tail is not clipped
	steps := 0
	p := &funcProvider{id: "tooling", defaultModel: "m", run: func(context.Context, types.TurnRequest, func(types.StreamEvent)) (types.TurnResult, error) {
		steps++
		if steps == 1 {
			return types.TurnResult{
				Message:    types.Message{Role: "assistant", Content: []types.ContentPart{{Type: "tool_call", ID: "t1", Name: "chatter", Input: json.RawMessage(`{}`)}}},
				StopReason: types.StopReasonToolUse,
			}, nil
		}
		return types.TurnResult{Message: types.Message{Role: "assistant", Content: []types.ContentPart{{Type: "text", Text: "done"}}}, StopReason: types.StopReasonEndTurn}, nil
	}}
	chatter := &Tool{
		Name:        "chatter",
		Description: "prints a lot",
		InputSchema: map[string]any{"type": "object"},
		Risk:        RiskRead,
		Run: func(_ context.Context, _ map[string]any, tctx ToolContext) (types.ToolOutput, error) {
			for _, part := range parts {
				tctx.OnUpdate(types.ToolUpdate{Text: &part})
			}
			return types.ToolOutput{Text: "ok"}, nil
		},
	}
	sess, err := NewSession(SessionOptions{Providers: makeTestRegistry(p), Provider: p.id, Tools: []*Tool{chatter}})
	if err != nil {
		t.Fatal(err)
	}
	attachWhile(t, sess, EventToolUpdate, func(s Snapshot) (string, bool) {
		if len(s.LiveTools) == 0 {
			return "", false
		}
		return s.LiveTools[0].Text, true
	}, full)
}
