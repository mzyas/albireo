package provider

import (
	"context"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"testing"

	"github.com/mzyas/albiagent/runtime/internal/types"
)

// Gemini streams text in small parts that are merged back into one for native replay. Rebuilding the
// merged string for every part is quadratic: 16k parts of 25 bytes would allocate ~3 GB.
func TestGoogleMergingStreamedTextIsLinear(t *testing.T) {
	const parts = 16_000
	piece := strings.Repeat("x", 25)
	var body strings.Builder
	for range parts {
		body.WriteString(`data: {"candidates":[{"content":{"parts":[{"text":"` + piece + `"}]}}]}` + "\n\n")
	}
	body.WriteString(`data: {"candidates":[{"content":{"parts":[{"text":"why","thought":true}]},"finishReason":"STOP"}]}` + "\n\n")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("content-type", "text/event-stream")
		_, _ = w.Write([]byte(body.String()))
	}))
	defer srv.Close()
	p := NewGoogleProvider(GoogleOptions{APIKey: "k", BaseURL: srv.URL})

	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	res, err := p.RunTurn(context.Background(), types.TurnRequest{
		Model:    "gemini-2.5-pro",
		Messages: []types.Message{{Role: "user", Content: []types.ContentPart{{Type: "text", Text: "hi"}}}},
	}, func(types.StreamEvent) {})
	runtime.ReadMemStats(&after)
	if err != nil {
		t.Fatal(err)
	}

	want := `[{"text":"` + strings.Repeat(piece, parts) + `"},{"text":"why","thought":true}]`
	if res.Message.Native == nil || string(res.Message.Native.Payload) != want {
		t.Fatal("the native payload should hold the merged text, then the thought")
	}
	if allocated, limit := after.TotalAlloc-before.TotalAlloc, uint64(512<<20); allocated > limit {
		t.Fatalf("streaming %d parts allocated %d MB, want < %d MB", parts, allocated>>20, limit>>20)
	}
}
