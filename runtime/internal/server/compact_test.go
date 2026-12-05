package server

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/mzyas/albiagent/runtime/internal/core"
	"github.com/mzyas/albiagent/runtime/internal/provider"
	"github.com/mzyas/albiagent/runtime/internal/store"
)

// keepRecent 0 summarizes the whole conversation, as it does in the TS runtime.
func TestCompactKeepingNoRecentMessages(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	ss := store.NewSessionStore(filepath.Join(root, "sessions"))
	mgr := NewSessionManager(ManagerOptions{
		Registry: makeServerScriptedRegistry(provider.NewScriptedProvider([]provider.ScriptStep{{Text: "reply"}, {Text: "summary"}}, "mock")),
		Store:    ss,
		Provider: "mock",
		Cwd:      root,
	})
	defer func() { _ = mgr.Dispose(ctx) }()
	managed, err := mgr.Create(ctx, CreateSessionOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := managed.Session.Send(ctx, "hi"); err != nil {
		t.Fatal(err)
	}

	keep := 0
	res, err := managed.Session.Compact(ctx, core.CompactOptions{KeepRecent: &keep})
	if err != nil || !res.Compacted || res.KeptCount != 0 || res.DroppedCount != 2 {
		t.Fatalf("expected both messages to be summarized, got %+v err=%v", res, err)
	}
	if h := managed.Session.History(); len(h) != 1 || h[0].Kind != "compaction" {
		t.Fatalf("expected only the summary to remain, got %+v", h)
	}

	mgr.Flush()
	loaded, err := ss.Load(managed.ID)
	if err != nil || len(loaded.Messages) != 1 || loaded.Messages[0].Kind != "compaction" {
		t.Fatalf("expected the saved session to hold only the summary, got %+v err=%v", loaded.Messages, err)
	}
}
