package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mzyas/albiagent/runtime/internal/store"
	"github.com/mzyas/albiagent/runtime/internal/tui"
)

func TestTuiCommandEndToEndAndContinue(t *testing.T) {
	var reqCount int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reqCount++
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("content-type", "text/event-stream")
		reply := fmt.Sprintf("tui reply #%d", reqCount)
		_, _ = fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":%q},\"finish_reason\":\"stop\"}]}\n\n", reply)
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	root := t.TempDir()
	cfgDir := filepath.Join(root, "config")
	workDir := filepath.Join(root, "work")
	_ = os.MkdirAll(cfgDir, 0o700)
	_ = os.MkdirAll(workDir, 0o755)

	providersJSON := fmt.Sprintf(`{"providers":{"mock":{"name":"Mock","api":"openai-completions","baseURL":%q,"auth":"none","defaultModel":"m1"}}}`, srv.URL+"/v1")
	_ = os.WriteFile(filepath.Join(cfgDir, "providers.json"), []byte(providersJSON), 0o600)

	// 1. Fresh interactive TUI session
	args1, err := parseRootArgs([]string{"--tui", "--provider", "mock", "--cwd", workDir, "--config-dir", cfgDir})
	if err != nil {
		t.Fatal(err)
	}
	term1 := tui.NewMemoryTerminalIO(tui.MemoryTerminalOptions{Columns: 90, Rows: 24})
	var readyMu sync.Mutex
	var ctrl1 tui.TuiController
	var errBuf bytes.Buffer

	done1 := make(chan int, 1)
	go func() {
		done1 <- RunTuiCommand(context.Background(), args1, TuiIO{
			Stderr:           &errBuf,
			WorkingDir:       workDir,
			ConfigDir:        cfgDir,
			Terminal:         term1,
			DisableProtector: true,
			OnReady: func(c tui.TuiController) {
				readyMu.Lock()
				ctrl1 = c
				readyMu.Unlock()
			},
		})
	}()

	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		readyMu.Lock()
		ready := ctrl1 != nil
		readyMu.Unlock()
		if ready {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if ctrl1 == nil {
		t.Fatalf("first TUI failed to start (stderr=%s)", errBuf.String())
	}

	term1.EmitData("first tui turn\r")
	deadline = time.Now().Add(4 * time.Second)
	for !strings.Contains(term1.Output(), "tui reply #1") && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if !strings.Contains(term1.Output(), "tui reply #1") {
		t.Fatalf("expected 'tui reply #1', got %q", term1.Output())
	}

	term1.EmitData("/exit\r")
	select {
	case code := <-done1:
		if code != 0 {
			t.Fatalf("RunTuiCommand #1 exited with %d (stderr=%s)", code, errBuf.String())
		}
	case <-time.After(4 * time.Second):
		t.Fatal("RunTuiCommand #1 timed out on /exit")
	}

	ss := store.NewSessionStore(filepath.Join(cfgDir, "sessions"))
	list, err := ss.List(store.ListFilter{Cwd: workDir})
	if err != nil || len(list) != 1 || list[0].MessageCount != 2 {
		t.Fatalf("expected 1 persisted session with 2 messages, got %+v err=%v", list, err)
	}

	// 2. Resume latest conversation in TUI with --continue
	args2, err := parseRootArgs([]string{"--tui", "--continue", "--cwd", workDir, "--config-dir", cfgDir})
	if err != nil {
		t.Fatal(err)
	}
	term2 := tui.NewMemoryTerminalIO(tui.MemoryTerminalOptions{Columns: 90, Rows: 24})
	var ctrl2 tui.TuiController
	errBuf.Reset()

	done2 := make(chan int, 1)
	go func() {
		done2 <- RunTuiCommand(context.Background(), args2, TuiIO{
			Stderr:           &errBuf,
			WorkingDir:       workDir,
			ConfigDir:        cfgDir,
			Terminal:         term2,
			DisableProtector: true,
			OnReady: func(c tui.TuiController) {
				readyMu.Lock()
				ctrl2 = c
				readyMu.Unlock()
			},
		})
	}()

	deadline = time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		readyMu.Lock()
		ready := ctrl2 != nil
		readyMu.Unlock()
		if ready {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if ctrl2 == nil {
		t.Fatalf("continued TUI failed to start (stderr=%s)", errBuf.String())
	}

	out2 := term2.Output()
	if !strings.Contains(out2, "first tui turn") || !strings.Contains(out2, "tui reply #1") {
		t.Fatalf("continued TUI did not replay prior conversation: %q", out2)
	}

	term2.EmitData("/exit\r")
	select {
	case code := <-done2:
		if code != 0 {
			t.Fatalf("RunTuiCommand #2 exited with %d (stderr=%s)", code, errBuf.String())
		}
	case <-time.After(4 * time.Second):
		t.Fatal("RunTuiCommand #2 timed out on /exit")
	}
}
