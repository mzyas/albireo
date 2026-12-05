package core

import (
	"context"
	"runtime"
	"strings"
	"testing"

	"github.com/mzyas/albiagent/runtime/internal/types"
)

// deltaProvider streams a fixed number of small deltas, then returns their concatenation.
type deltaProvider struct {
	reasoning []string
	text      []string
	// midway runs after half of the text deltas have been streamed.
	midway func()
}

func (p *deltaProvider) ID() string           { return "deltas" }
func (p *deltaProvider) DefaultModel() string { return "deltas-model" }

func (p *deltaProvider) RunTurn(_ context.Context, _ types.TurnRequest, onEvent func(types.StreamEvent)) (types.TurnResult, error) {
	for _, r := range p.reasoning {
		onEvent(types.StreamEvent{Type: types.StreamReasoningDelta, Text: r})
	}
	for i, t := range p.text {
		if i == len(p.text)/2 && p.midway != nil {
			p.midway()
		}
		onEvent(types.StreamEvent{Type: types.StreamTextDelta, Text: t})
	}
	return types.TurnResult{
		Message:    types.Message{Role: "assistant", Content: []types.ContentPart{{Type: "text", Text: strings.Join(p.text, "")}}},
		StopReason: types.StopReasonEndTurn,
	}, nil
}

func newDeltaSession(t *testing.T, p *deltaProvider) *Session {
	t.Helper()
	sess, err := NewSession(SessionOptions{Providers: makeTestRegistry(p), Provider: p.ID()})
	if err != nil {
		t.Fatal(err)
	}
	return sess
}

func TestLiveDraftSnapshotsTheStreamSoFar(t *testing.T) {
	p := &deltaProvider{
		reasoning: []string{"think", "ing"},
		text:      []string{"a", "b", "c", "d", "e", "f"},
	}
	sess := newDeltaSession(t, p)

	var mid Snapshot
	p.midway = func() { mid = sess.Snapshot() }
	if err := sess.Send(context.Background(), "hi"); err != nil {
		t.Fatal(err)
	}

	if mid.Live == nil {
		t.Fatal("expected a live draft while streaming")
	}
	// Deltas streamed after the snapshot must not leak into it.
	if mid.Live.Text != "abc" || mid.Live.Reasoning != "thinking" {
		t.Fatalf("live draft mid-stream = %+v, want text %q reasoning %q", *mid.Live, "abc", "thinking")
	}
	if after := sess.Snapshot(); after.Live != nil {
		t.Fatalf("expected no live draft after the turn, got %+v", *after.Live)
	}
}

// Building the draft with `s += delta` copies everything streamed so far on every delta:
// 20k deltas of 16 bytes would allocate ~3.2 GB. A linear buffer stays in the low megabytes.
func TestLiveDraftAccumulationIsLinear(t *testing.T) {
	const deltas = 20_000
	piece := strings.Repeat("x", 16)
	text := make([]string, deltas)
	for i := range text {
		text[i] = piece
	}
	sess := newDeltaSession(t, &deltaProvider{text: text})

	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	if err := sess.Send(context.Background(), "hi"); err != nil {
		t.Fatal(err)
	}
	runtime.ReadMemStats(&after)

	const limit = 256 << 20
	if allocated := after.TotalAlloc - before.TotalAlloc; allocated > limit {
		t.Fatalf("streaming %d deltas allocated %d MB, want < %d MB (quadratic draft accumulation?)",
			deltas, allocated>>20, limit>>20)
	}
}
