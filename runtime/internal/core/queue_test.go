package core

import (
	"context"
	"testing"
	"time"

	"github.com/mzyas/albiagent/runtime/internal/provider"
	"github.com/mzyas/albiagent/runtime/internal/types"
)

// teardownContext runs hook while the run loop cancels its turn context, which happens after the loop
// has found both queues empty. It reaches that narrow window deterministically.
type teardownContext struct {
	context.Context
	done chan struct{}
	hook func()
}

func (c *teardownContext) Done() <-chan struct{} { return c.done }
func (c *teardownContext) Err() error            { return nil }
func (c *teardownContext) AfterFunc(func()) func() bool {
	return func() bool {
		if hook := c.hook; hook != nil {
			c.hook = nil
			hook()
		}
		return true
	}
}

func TestInputQueuedWhileATurnWindsDownStillRuns(t *testing.T) {
	for name, enqueue := range map[string]func(*Session, string) (types.QueuedInput, error){
		"steer":     (*Session).Steer,
		"follow-up": (*Session).FollowUp,
	} {
		t.Run(name, func(t *testing.T) {
			sess, err := NewSession(SessionOptions{
				Providers: makeTestRegistry(provider.NewScriptedProvider([]provider.ScriptStep{{Text: "one"}, {Text: "two"}})),
				Provider:  "scripted",
			})
			if err != nil {
				t.Fatal(err)
			}
			defer sess.Dispose(context.Background())

			ctx := &teardownContext{Context: context.Background(), done: make(chan struct{})}
			ctx.hook = func() {
				if _, err := enqueue(sess, "late"); err != nil {
					t.Error(err)
				}
			}
			if err := sess.Send(ctx, "first"); err != nil {
				t.Fatal(err)
			}
			waitCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if err := sess.WaitForIdle(waitCtx); err != nil {
				t.Fatal(err)
			}

			if q := sess.Queues(); len(q.Steer)+len(q.FollowUp) != 0 {
				t.Fatalf("input is stranded on an idle session: %+v", q)
			}
			hist := sess.History()
			if len(hist) != 4 || hist[2].Content[0].Text != "late" || hist[3].Role != "assistant" {
				t.Fatalf("expected the late input to be answered, got %+v", hist)
			}
		})
	}
}
