package tui

import (
	"runtime"
	"strings"
	"testing"

	"github.com/mzyas/albiagent/runtime/internal/core"
)

func TestApplyEventStreamsOntoSnapshotDraft(t *testing.T) {
	s := &TuiChatState{}
	ApplySnapshot(s, core.Snapshot{Status: "running", Live: &core.LiveDraft{Text: "Hel", Reasoning: "th"}})
	for _, ev := range []core.KernelEvent{
		{Type: core.EventReasoningDelta, Text: "ink"},
		{Type: core.EventTextDelta, Text: "lo"},
		{Type: core.EventTextDelta, Text: ", world"},
	} {
		ApplyEvent(s, ev)
	}
	item := lastChatItem(s)
	if item == nil || item.Text != "Hello, world" || item.Reasoning != "think" {
		t.Fatalf("live item = %+v, want text %q reasoning %q", item, "Hello, world", "think")
	}

	// A draft replaced from outside the event stream is the new base for later deltas.
	item.Text = "Reset"
	ApplyEvent(s, core.KernelEvent{Type: core.EventTextDelta, Text: "!"})
	if item.Text != "Reset!" {
		t.Fatalf("text after replacement = %q, want %q", item.Text, "Reset!")
	}
}

// `item.Text += delta` copies everything streamed so far on every delta: 20k deltas of 16 bytes
// would allocate ~3.2 GB.
func TestApplyEventTextAccumulationIsLinear(t *testing.T) {
	const deltas = 20_000
	piece := strings.Repeat("x", 16)
	s := &TuiChatState{}

	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	for range deltas {
		ApplyEvent(s, core.KernelEvent{Type: core.EventTextDelta, Text: piece})
	}
	runtime.ReadMemStats(&after)

	if got := lastChatItem(s).Text; len(got) != deltas*len(piece) {
		t.Fatalf("accumulated %d bytes, want %d", len(got), deltas*len(piece))
	}
	const limit = 64 << 20
	if allocated := after.TotalAlloc - before.TotalAlloc; allocated > limit {
		t.Fatalf("applying %d deltas allocated %d MB, want < %d MB (quadratic accumulation?)",
			deltas, allocated>>20, limit>>20)
	}
}

// Live tool output is trimmed to its end on every update; converting it to runes each time would
// allocate ~360 MB here.
func TestApplyEventLiveToolOutputKeepsATail(t *testing.T) {
	s := &TuiChatState{}
	ApplyEvent(s, core.KernelEvent{Type: core.EventToolCall, ID: "t1", Name: "run_command"})
	ApplyEvent(s, core.KernelEvent{Type: core.EventToolUpdate, ID: "t1", Text: strings.Repeat("x", maxLiveToolRunes)})

	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	for range 2000 {
		ApplyEvent(s, core.KernelEvent{Type: core.EventToolUpdate, ID: "t1", Text: "汉\n"})
	}
	runtime.ReadMemStats(&after)

	call := findToolCall(s, "t1")
	if got := []rune(call.Live.Text); len(got) != maxLiveToolRunes || !strings.HasSuffix(call.Live.Text, "汉\n汉\n") {
		t.Fatalf("live output holds %d characters, want the last %d", len(got), maxLiveToolRunes)
	}
	if allocated, limit := after.TotalAlloc-before.TotalAlloc, uint64(150<<20); allocated > limit {
		t.Fatalf("2000 updates allocated %d MB, want < %d MB", allocated>>20, limit>>20)
	}
}
