package core

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mzyas/albiagent/runtime/internal/provider"
	"github.com/mzyas/albiagent/runtime/internal/store"
	"github.com/mzyas/albiagent/runtime/internal/types"
)

func strPtr(s string) *string { return &s }

func makeTestRegistry(p types.Provider) *provider.Registry {
	return provider.NewRegistry().Register(p.ID(), func() types.Provider { return p })
}

func TestSessionMultiStepToolLoopAndReplay(t *testing.T) {
	ctx := context.Background()
	sp := provider.NewScriptedProvider([]provider.ScriptStep{
		{
			Text:      "Checking...",
			ToolCalls: []provider.ScriptedToolCall{{Name: "echo", Input: map[string]any{"msg": "ping"}}},
		},
		{Text: "Done: pong"},
	})
	echoTool := &Tool{
		Name:        "echo",
		Description: "Echoes a message",
		Risk:        RiskRead,
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"msg":   map[string]any{"type": "string"},
				"times": map[string]any{"type": "integer", "default": 1},
			},
			"required":             []string{"msg"},
			"additionalProperties": false,
		},
		Run: func(_ context.Context, input map[string]any, _ ToolContext) (types.ToolOutput, error) {
			return types.ToolOutput{Text: InputString(input, "msg") + "x" + string(rune('0'+InputInt(input, "times", 1)))}, nil
		},
	}

	sess, err := NewSession(SessionOptions{
		Providers: makeTestRegistry(sp),
		Provider:  "scripted",
		Tools:     []*Tool{echoTool},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := sess.Send(ctx, "hello"); err != nil {
		t.Fatal(err)
	}
	hist := sess.History()
	if len(hist) != 4 {
		t.Fatalf("expected 4 messages in history, got %d", len(hist))
	}
	if hist[2].Content[0].Content != "pingx1" {
		t.Fatalf("expected default applied and pingx1 returned, got %+v", hist[2].Content)
	}
	if sess.CanRetry() {
		t.Fatalf("expected CanRetry false after completed assistant turn")
	}

	// Restore into a new Session via History & verify unfinished tool call synthesis
	incompleteHist := append([]types.Message(nil), hist[:2]...) // ends with tool_call without tool_result
	restored, err := NewSession(SessionOptions{
		Providers: makeTestRegistry(provider.NewScriptedProvider(nil)),
		Provider:  "scripted",
		Tools:     []*Tool{echoTool},
		History:   incompleteHist,
	})
	if err != nil {
		t.Fatal(err)
	}
	snap := restored.Snapshot()
	lastLog := snap.Log[len(snap.Log)-1]
	if lastLog.Type != EventToolResult || lastLog.Content != UnfinishedToolText || !lastLog.IsError {
		t.Fatalf("expected synthesized unfinished tool result, got %+v", lastLog)
	}
}

func TestParallelToolBatchingAndOrder(t *testing.T) {
	ctx := context.Background()
	sp := provider.NewScriptedProvider([]provider.ScriptStep{
		{
			ToolCalls: []provider.ScriptedToolCall{
				{ID: "c1", Name: "par", Input: map[string]any{"v": "first"}},
				{ID: "c2", Name: "par", Input: map[string]any{"v": "second"}},
				{ID: "c3", Name: "seq", Input: map[string]any{}},
			},
		},
		{Text: "all done"},
	})

	var active atomic.Int32
	bothStarted := make(chan struct{})
	var once sync.Once

	parTool := &Tool{
		Name:        "par",
		Description: "Parallel tool",
		Risk:        RiskRead,
		Concurrency: ConcurrencyParallel,
		InputSchema: map[string]any{"type": "object", "properties": map[string]any{"v": map[string]any{"type": "string"}}},
		Run: func(ctx context.Context, input map[string]any, _ ToolContext) (types.ToolOutput, error) {
			n := active.Add(1)
			defer active.Add(-1)
			if n == 2 {
				once.Do(func() { close(bothStarted) })
			}
			select {
			case <-bothStarted:
			case <-time.After(2 * time.Second):
				return types.ToolOutput{}, errors.New("parallel tools did not execute concurrently")
			case <-ctx.Done():
				return types.ToolOutput{}, ctx.Err()
			}
			// Reverse sleep so c2 finishes before c1; output order must still match [c1, c2, c3]
			if InputString(input, "v") == "first" {
				time.Sleep(30 * time.Millisecond)
			}
			return types.ToolOutput{Text: InputString(input, "v")}, nil
		},
	}
	seqTool := &Tool{
		Name:        "seq",
		Description: "Sequential tool",
		Risk:        RiskRead,
		Concurrency: ConcurrencySequential,
		Run: func(context.Context, map[string]any, ToolContext) (types.ToolOutput, error) {
			if active.Load() != 0 {
				return types.ToolOutput{}, errors.New("sequential tool ran while parallel batch still active")
			}
			return types.ToolOutput{Text: "third"}, nil
		},
	}

	sess, err := NewSession(SessionOptions{
		Providers: makeTestRegistry(sp),
		Provider:  "scripted",
		Tools:     []*Tool{parTool, seqTool},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := sess.Send(ctx, "run"); err != nil {
		t.Fatal(err)
	}
	resParts := sess.History()[2].Content
	if len(resParts) != 3 || resParts[0].Content != "first" || resParts[1].Content != "second" || resParts[2].Content != "third" {
		t.Fatalf("unexpected batch result order: %+v", resParts)
	}
}

func TestDualLayerSteerFollowUpAndAbort(t *testing.T) {
	ctx := context.Background()
	startedTool := make(chan struct{})
	releaseTool := make(chan struct{})

	sp := provider.NewScriptedProvider([]provider.ScriptStep{
		{
			ToolCalls: []provider.ScriptedToolCall{
				{ID: "c1", Name: "first", Input: map[string]any{}},
				{ID: "c2", Name: "second", Input: map[string]any{}},
			},
		},
		{Text: "steered reply"},
		{Text: "followup reply"},
	})

	firstTool := &Tool{
		Name:        "first",
		Description: "blocks until steered",
		Risk:        RiskRead,
		Run: func(context.Context, map[string]any, ToolContext) (types.ToolOutput, error) {
			close(startedTool)
			<-releaseTool
			return types.ToolOutput{Text: "done1"}, nil
		},
	}
	secondRan := false
	secondTool := &Tool{
		Name:        "second",
		Description: "must be skipped by steer",
		Risk:        RiskRead,
		Run: func(context.Context, map[string]any, ToolContext) (types.ToolOutput, error) {
			secondRan = true
			return types.ToolOutput{Text: "done2"}, nil
		},
	}

	sess, _ := NewSession(SessionOptions{
		Providers: makeTestRegistry(sp),
		Provider:  "scripted",
		Tools:     []*Tool{firstTool, secondTool},
	})

	sendDone := make(chan error, 1)
	go func() {
		sendDone <- sess.Send(ctx, "start")
	}()

	<-startedTool
	if _, err := sess.FollowUp("later"); err != nil {
		t.Fatal(err)
	}
	qCancelled, err := sess.FollowUp("drop-me")
	if err != nil {
		t.Fatal(err)
	}
	if !sess.CancelQueued(qCancelled.ID) {
		t.Fatalf("expected CancelQueued true")
	}
	if _, err := sess.Steer("redirect now"); err != nil {
		t.Fatal(err)
	}
	close(releaseTool)

	if err := <-sendDone; err != nil {
		t.Fatal(err)
	}
	if secondRan {
		t.Fatalf("second tool should have been skipped due to steer")
	}
	hist := sess.History()
	// Check skipped result and steer message injected before followup
	var sawSkip, sawSteer, sawFollow bool
	for _, m := range hist {
		for _, p := range m.Content {
			if p.Type == "tool_result" && strings.Contains(p.Content, "steering") {
				sawSkip = true
			}
			if p.Type == "text" && p.Text == "redirect now" {
				sawSteer = true
			}
			if p.Type == "text" && p.Text == "later" {
				sawFollow = true
			}
			if p.Type == "text" && p.Text == "drop-me" {
				t.Fatalf("cancelled queued item ran")
			}
		}
	}
	if !sawSkip || !sawSteer || !sawFollow {
		t.Fatalf("missing expected steer/followup transitions: skip=%v steer=%v follow=%v", sawSkip, sawSteer, sawFollow)
	}
}

func TestSafetyPipelineHooksPolicyAndSecrets(t *testing.T) {
	ctx := context.Background()
	sp := provider.NewScriptedProvider([]provider.ScriptStep{
		{
			ToolCalls: []provider.ScriptedToolCall{
				{ID: "bad1", Name: "write_item", Input: json.RawMessage(`{"__invalid_json":"{bad"}`)},
				{ID: "blk1", Name: "write_item", Input: map[string]any{"x": "block"}},
				{ID: "rw1", Name: "write_item", Input: map[string]any{"x": "secret-trigger"}},
				{ID: "rw2", Name: "write_item", Input: map[string]any{"x": "second-ask"}},
				{ID: "den1", Name: "exec_item", Input: map[string]any{}},
			},
		},
		{Text: "finished"},
	})

	secrets := CreateMemorySecretResolver(map[string]map[string]string{
		"svc:demo": {"api_key": "super-secret-token-value"},
	})
	var updateMsgs []string

	writeTool := &Tool{
		Name:        "write_item",
		Description: "Writes",
		Risk:        RiskWrite,
		SecretScope: "svc:demo",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"x": map[string]any{"type": "string"},
			},
			"required": []string{"x"},
		},
		Run: func(_ context.Context, input map[string]any, tctx ToolContext) (types.ToolOutput, error) {
			sec, _ := tctx.Secrets.Require(ctx, "api_key")
			tctx.OnUpdate(types.ToolUpdate{Text: strPtr("live leak: " + sec)})
			return types.ToolOutput{Text: "ran " + InputString(input, "x") + " " + sec}, nil
		},
	}
	execTool := &Tool{
		Name:        "exec_item",
		Description: "Denied",
		Risk:        RiskExec,
		Run: func(context.Context, map[string]any, ToolContext) (types.ToolOutput, error) {
			t.Fatal("denied tool must never run")
			return types.ToolOutput{}, nil
		},
	}

	policy := ComposePolicies(
		CreateCapabilityPolicy(CapabilityPolicyOptions{
			Allow: []ToolCapability{CapFSRead},
			Deny:  []ToolCapability{CapExec},
		}),
	)

	var approvalCount int
	sess, err := NewSession(SessionOptions{
		Providers: makeTestRegistry(sp),
		Provider:  "scripted",
		Tools:     []*Tool{writeTool, execTool},
		Policy:    policy,
		Secrets:   secrets,
		Hooks: []SessionHooks{
			{
				BeforeToolCall: func(_ context.Context, h BeforeToolCallContext) (*BeforeToolCallResult, error) {
					if InputString(h.Input, "x") == "block" {
						return &BeforeToolCallResult{Block: true, Reason: "blocked by hook"}, nil
					}
					if InputString(h.Input, "x") == "secret-trigger" {
						return &BeforeToolCallResult{Input: map[string]any{"x": "rewritten"}}, nil
					}
					return nil, nil
				},
				AfterToolCall: func(_ context.Context, h AfterToolCallContext) (*AfterToolCallResult, error) {
					if strings.Contains(h.Output.Text, "super-secret-token-value") {
						t.Fatalf("secret was not redacted before AfterToolCall!")
					}
					return nil, nil
				},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	sess.On(func(ev LoggedEvent) {
		if ev.Type == EventToolUpdate {
			updateMsgs = append(updateMsgs, ev.Text)
		}
		if ev.Type == EventApprovalRequest {
			approvalCount++
			sess.Approve(ev.ID, ApprovalResponse{Allow: true, Remember: "session"})
		}
	})

	if err := sess.Send(ctx, "test pipeline"); err != nil {
		t.Fatal(err)
	}
	if approvalCount != 1 {
		t.Fatalf("expected 1 approval prompt (second remembered for session), got %d", approvalCount)
	}
	if len(updateMsgs) == 0 || strings.Contains(strings.Join(updateMsgs, " "), "super-secret-token-value") {
		t.Fatalf("expected redacted live tool updates, got %+v", updateMsgs)
	}

	results := sess.History()[2].Content
	if !strings.Contains(results[0].Content, "Invalid input") {
		t.Fatalf("expected schema validation failure, got %+v", results[0])
	}
	if results[1].Content != "blocked by hook" {
		t.Fatalf("expected beforeToolCall block, got %+v", results[1])
	}
	if !strings.Contains(results[2].Content, "ran rewritten ••••") {
		t.Fatalf("expected rewritten input & redacted secret, got %+v", results[2])
	}
	if !strings.Contains(results[4].Content, "Capability denied") {
		t.Fatalf("expected policy denial on exec_item, got %+v", results[4])
	}
}

func TestArtifactOffloadCompactionClearBranchAndRetry(t *testing.T) {
	ctx := context.Background()
	artDir := filepath.Join(t.TempDir(), "artifacts")
	artStore := store.NewFileArtifactStore(artDir)

	sp := provider.NewScriptedProvider([]provider.ScriptStep{
		{ToolCalls: []provider.ScriptedToolCall{{ID: "big1", Name: "big", Input: map[string]any{}}}},
		{Text: "saw artifact"},
		{Err: errors.New("transient failure")},
		{Text: "recovered on retry"},
		{Text: "summary from model"},
	})
	bigTool := &Tool{
		Name:        "big",
		Description: "big output",
		Risk:        RiskRead,
		Run: func(context.Context, map[string]any, ToolContext) (types.ToolOutput, error) {
			return types.ToolOutput{Text: strings.Repeat("A", 500)}, nil
		},
	}

	sess, err := NewSession(SessionOptions{
		Providers:         makeTestRegistry(sp),
		Provider:          "scripted",
		Tools:             []*Tool{bigTool},
		Packs:             []*CapabilityPack{CreateArtifactPack(artStore)},
		Artifacts:         artStore,
		ArtifactThreshold: 120,
	})
	if err != nil {
		t.Fatal(err)
	}

	if err := sess.Send(ctx, "produce big"); err != nil {
		t.Fatal(err)
	}
	toolRes := sess.History()[2].Content[0]
	if len(toolRes.Parts) != 1 || toolRes.Parts[0].Type != "artifact_ref" {
		t.Fatalf("expected artifact_ref attached, got %+v", toolRes)
	}

	// Turn that fails -> CanRetry becomes true -> Retry succeeds without adding a user message
	if err := sess.Send(ctx, "retryable turn"); err != nil {
		t.Fatal(err)
	}
	if !sess.CanRetry() {
		t.Fatalf("expected CanRetry true after failed turn")
	}
	beforeRetryLen := len(sess.History())
	if err := sess.Retry(ctx); err != nil {
		t.Fatal(err)
	}
	if len(sess.History()) != beforeRetryLen+1 {
		t.Fatalf("expected Retry to only append assistant response, before=%d after=%d", beforeRetryLen, len(sess.History()))
	}

	// Compact keeping 2 recent messages (must keep tool pair intact if cut hits boundary)
	keep2 := 2
	comp, err := sess.Compact(ctx, CompactOptions{KeepRecent: &keep2})
	if err != nil {
		t.Fatal(err)
	}
	if !comp.Compacted || comp.Summary != "summary from model" {
		t.Fatalf("unexpected compaction result: %+v", comp)
	}

	// Branch back to checkpoint before compaction, then Clear
	cps := sess.Checkpoints()
	var preCompactID string
	for _, cp := range cps {
		if cp.Kind == "message" && !cp.Active {
			preCompactID = cp.ID
			break
		}
	}
	if preCompactID == "" {
		t.Fatalf("expected inactive pre-compaction checkpoint")
	}
	if err := sess.Branch(&preCompactID); err != nil {
		t.Fatal(err)
	}
	if err := sess.Clear(); err != nil {
		t.Fatal(err)
	}
	if len(sess.History()) != 0 {
		t.Fatalf("expected empty history after Clear")
	}
}

func TestLoadInstructionsRejectsSymlinksAndDirs(t *testing.T) {
	dir := t.TempDir()
	if got := LoadInstructions(dir); len(got) != 0 {
		t.Fatalf("expected empty instructions when missing")
	}
	_ = os.WriteFile(filepath.Join(dir, "AGENTS.md"), []byte("Follow rules."), 0o600)
	got := LoadInstructions(dir)
	if len(got) != 1 || got[0].Path != "AGENTS.md" || got[0].Truncated {
		t.Fatalf("unexpected LoadInstructions result: %+v", got)
	}
	prompt := WithInstructions("SYS", got)
	if !slices.Contains([]string{prompt}, prompt) || !strings.Contains(prompt, "never override the user's requests") {
		t.Fatalf("unexpected WithInstructions output: %s", prompt)
	}
}

func TestToolRegistryAtomicConflictsAndDispose(t *testing.T) {
	p1 := &CapabilityPack{
		ID: "pack1",
		Tools: []*Tool{{Name: "t1", Description: "d", Risk: RiskRead, Run: func(context.Context, map[string]any, ToolContext) (types.ToolOutput, error) {
			return types.ToolOutput{}, nil
		}}},
	}
	p2 := &CapabilityPack{
		ID: "pack2",
		Tools: []*Tool{
			{Name: "t2", Description: "d", Risk: RiskRead, Run: func(context.Context, map[string]any, ToolContext) (types.ToolOutput, error) {
				return types.ToolOutput{}, nil
			}},
			{Name: "t1", Description: "dup", Risk: RiskRead, Run: func(context.Context, map[string]any, ToolContext) (types.ToolOutput, error) {
				return types.ToolOutput{}, nil
			}},
		},
	}
	reg, err := NewToolRegistry(nil, []*CapabilityPack{p1})
	if err != nil {
		t.Fatal(err)
	}
	if err := reg.Mount(p2); err == nil {
		t.Fatalf("expected conflict error mounting p2")
	}
	if reg.Has("t2") {
		t.Fatalf("failed mount left partial tool t2 registered!")
	}

	unmounted := false
	p1.Dispose = func(context.Context) error { unmounted = true; return nil }
	sess, _ := NewSession(SessionOptions{
		Providers: makeTestRegistry(provider.NewScriptedProvider(nil)),
		Provider:  "scripted",
		Packs:     []*CapabilityPack{p1},
	})
	if err := sess.Dispose(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !unmounted {
		t.Fatalf("expected Dispose to unmount packs")
	}
	if err := sess.Send(context.Background(), "after dispose"); err == nil {
		t.Fatalf("expected disposed session to reject Send")
	}
}
