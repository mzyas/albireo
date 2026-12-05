package server

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/mzyas/albiagent/runtime/internal/core"
	"github.com/mzyas/albiagent/runtime/internal/provider"
	"github.com/mzyas/albiagent/runtime/internal/store"
)

// The kernel announces assistant_end just before it commits the reply, and a client may close the app
// as soon as it sees that. Shutting down at that moment must still save the reply.
func TestDisposeSavesAReplyThatIsBeingCommitted(t *testing.T) {
	root := t.TempDir()
	ss := store.NewSessionStore(filepath.Join(root, "sessions"))
	mgr := NewSessionManager(ManagerOptions{
		Registry: makeServerScriptedRegistry(provider.NewScriptedProvider([]provider.ScriptStep{{Text: "reply"}}, "mock")),
		Store:    ss,
		Provider: "mock",
		Cwd:      root,
	})
	managed, err := mgr.Create(context.Background(), CreateSessionOptions{})
	if err != nil {
		t.Fatal(err)
	}

	announced := make(chan struct{})
	release := make(chan struct{})
	managed.Session.On(func(ev core.LoggedEvent) {
		if ev.Type == core.EventAssistantEnd {
			close(announced)
			<-release // hold the turn between announcing the reply and committing it
		}
	})
	go func() { _ = managed.Session.Send(context.Background(), "hi") }()
	<-announced

	disposed := make(chan error, 1)
	go func() { disposed <- mgr.Dispose(context.Background()) }()
	time.Sleep(100 * time.Millisecond) // let shutdown get as far as it can while the turn is held
	close(release)
	if err := <-disposed; err != nil {
		t.Fatal(err)
	}

	list, err := ss.List(store.ListFilter{Cwd: root})
	if err != nil || len(list) != 1 || list[0].MessageCount != 2 {
		t.Fatalf("expected the user message and the reply to be saved, got %+v err=%v", list, err)
	}
}
