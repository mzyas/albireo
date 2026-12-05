package server

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/mzyas/albiagent/runtime/internal/core"
	"github.com/mzyas/albiagent/runtime/internal/types"
)

// deltaBurst streams n deltas as fast as it can. Each delta starts with its index.
type deltaBurst struct{ n, size int }

func (p deltaBurst) ID() string           { return "burst" }
func (p deltaBurst) DefaultModel() string { return "m" }
func (p deltaBurst) RunTurn(_ context.Context, _ types.TurnRequest, onEvent func(types.StreamEvent)) (types.TurnResult, error) {
	filler := strings.Repeat("x", p.size)
	for i := range p.n {
		onEvent(types.StreamEvent{Type: types.StreamTextDelta, Text: fmt.Sprintf("%d|%s", i, filler)})
	}
	return types.TurnResult{
		Message:    types.Message{Role: "assistant", Content: []types.ContentPart{{Type: "text", Text: "done"}}},
		StopReason: types.StopReasonEndTurn,
	}, nil
}

func startBurstServer(t *testing.T, p deltaBurst) (*core.Session, *PanelServer) {
	t.Helper()
	sess, err := core.NewSession(core.SessionOptions{Providers: makeServerScriptedRegistry(p), Provider: "burst", Cwd: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sess.Dispose(context.Background()) })
	srv, err := StartSingleSessionServer(sess, PanelServerOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = srv.Close(context.Background()) })
	return sess, srv
}

// openEventReader connects to /events and reads only when asked, so a test controls how far behind it is.
func openEventReader(t *testing.T, srv *PanelServer) func() (map[string]any, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	t.Cleanup(cancel)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+srv.Addr+"/events?token="+url.QueryEscape(srv.Token), nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	br := bufio.NewReader(resp.Body)
	next := func() (map[string]any, error) {
		for {
			line, err := br.ReadString('\n')
			if err != nil {
				return nil, err
			}
			if data, ok := strings.CutPrefix(line, "data: "); ok {
				var ev map[string]any
				return ev, json.Unmarshal([]byte(data), &ev)
			}
		}
	}
	if ev, err := next(); err != nil || ev["type"] != "snapshot" {
		t.Fatalf("expected a snapshot first, got %v (err %v)", ev["type"], err)
	}
	return next
}

func deltaIndex(t *testing.T, ev map[string]any) int {
	t.Helper()
	text, _ := ev["text"].(string)
	head, _, _ := strings.Cut(text, "|")
	i, err := strconv.Atoi(head)
	if err != nil {
		t.Fatalf("unexpected delta %.40q", text)
	}
	return i
}

func TestSSEDeliversEveryEventOfABurst(t *testing.T) {
	const n = 5000
	sess, srv := startBurstServer(t, deltaBurst{n: n, size: 4})
	next := openEventReader(t, srv)
	go func() { _ = sess.Send(context.Background(), "go") }()

	got := 0
	for {
		ev, err := next()
		if err != nil {
			t.Fatalf("no idle status after %d of %d deltas: %v", got, n, err)
		}
		if ev["type"] == "text_delta" {
			if i := deltaIndex(t, ev); i != got {
				t.Fatalf("delta %d arrived where %d was expected", i, got)
			}
			got++
		}
		if ev["type"] == "status" && ev["state"] == "idle" {
			break
		}
	}
	if got != n {
		t.Fatalf("a client that keeps reading received %d of %d deltas", got, n)
	}
}

// A stream must never carry on with a hole in it: the client cannot know that anything is missing.
// Disconnecting makes it reconnect, and a new stream starts from a complete snapshot.
func TestSSEDisconnectsAClientThatFallsBehindInsteadOfSkipping(t *testing.T) {
	const n, size = 2000, 32 << 10 // about 64 MiB, more than a stream may hold for a client that is not reading
	sess, srv := startBurstServer(t, deltaBurst{n: n, size: size})
	next := openEventReader(t, srv)
	if err := sess.Send(context.Background(), "go"); err != nil { // must not wait for the client
		t.Fatal(err)
	}

	got := 0
	for {
		ev, err := next()
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			break
		}
		if err != nil {
			t.Fatalf("the stream stayed open after delivering %d of %d deltas: %v", got, n, err)
		}
		if ev["type"] == "text_delta" {
			if i := deltaIndex(t, ev); i != got {
				t.Fatalf("delta %d arrived where %d was expected", i, got)
			}
			got++
		}
	}
	if got >= n {
		t.Fatalf("expected the stream to be cut before all %d deltas", n)
	}

	openEventReader(t, srv) // reconnecting works and begins with a snapshot
}
