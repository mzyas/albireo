package core

import (
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/mzyas/albiagent/runtime/internal/types"
)

func allocatedBy(run func()) uint64 {
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	run()
	runtime.ReadMemStats(&after)
	return after.TotalAlloc - before.TotalAlloc
}

// A subagent's progress is the end of what it has streamed. Taking it from the whole stream on every
// delta redoes everything received so far: 20k deltas of 16 bytes would allocate ~13 GB.
func TestSubagentProgressIsLinear(t *testing.T) {
	text := make([]string, 20_000)
	for i := range text {
		text[i] = "0123456789汉字" // 16 bytes, 12 runes
	}
	sess := newDeltaSession(t, &deltaProvider{text: text})
	var progress string
	ended := make(chan struct{})
	sess.On(func(ev LoggedEvent) {
		if ev.Type == EventTaskUpdate && ev.TaskProgressStr != nil {
			progress = *ev.TaskProgressStr
		}
		if ev.Type == EventTaskEnd {
			close(ended)
		}
	})

	allocated := allocatedBy(func() {
		if _, err := sess.SpawnSubagent(SubagentOptions{SubagentRequest: SubagentRequest{Label: "long", Prompt: "go", Deliver: types.TaskDeliverNone}}); err != nil {
			t.Fatal(err)
		}
		select {
		case <-ended:
		case <-time.After(60 * time.Second):
			t.Fatal("the subagent did not finish")
		}
	})

	if want := "…" + strings.Repeat("0123456789汉字", 20); progress != want {
		t.Fatalf("last progress = %q, want the last 240 characters after an ellipsis", progress)
	}
	if limit := uint64(512 << 20); allocated > limit {
		t.Fatalf("the subagent run allocated %d MB, want < %d MB", allocated>>20, limit>>20)
	}
}

// A long-running command updates its live output thousands of times; finding where the kept tail
// starts must not convert the whole tail to runes each time.
func TestClipLiveTailDoesNotCopyTheTail(t *testing.T) {
	text := strings.Repeat("汉", maxToolOutput+10)
	var got string
	allocated := allocatedBy(func() {
		for range 1000 {
			got = clipLiveTail(text)
		}
	})
	if got != strings.Repeat("汉", maxToolOutput) {
		t.Fatalf("kept %d bytes, want the last %d characters", len(got), maxToolOutput)
	}
	if allocated > 1<<20 {
		t.Fatalf("1000 clips allocated %d KB, want almost nothing", allocated>>10)
	}
}
