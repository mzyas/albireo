package core

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mzyas/albiagent/runtime/internal/provider"
	"github.com/mzyas/albiagent/runtime/internal/store"
	"github.com/mzyas/albiagent/runtime/internal/types"
)

func intPtr(v int) *int { return &v }

type funcProvider struct {
	id           string
	defaultModel string
	run          func(ctx context.Context, req types.TurnRequest, onEvent func(types.StreamEvent)) (types.TurnResult, error)
}

func (f *funcProvider) ID() string           { return f.id }
func (f *funcProvider) DefaultModel() string { return f.defaultModel }
func (f *funcProvider) RunTurn(ctx context.Context, req types.TurnRequest, onEvent func(types.StreamEvent)) (types.TurnResult, error) {
	return f.run(ctx, req, onEvent)
}

func TestSpawnSubagentIsolatedProgressAndFollowUpDelivery(t *testing.T) {
	ctx := context.Background()
	gate := make(chan struct{})
	var reqMu sync.Mutex
	var childRequests []types.TurnRequest

	workerProv := &funcProvider{
		id:           "worker",
		defaultModel: "worker-1",
		run: func(ctx context.Context, req types.TurnRequest, onEvent func(types.StreamEvent)) (types.TurnResult, error) {
			reqMu.Lock()
			childRequests = append(childRequests, req)
			reqMu.Unlock()
			onEvent(types.StreamEvent{Type: types.StreamTextDelta, Text: "analyzing module..."})
			select {
			case <-gate:
			case <-ctx.Done():
				return types.TurnResult{}, ctx.Err()
			}
			onEvent(types.StreamEvent{Type: types.StreamTextDelta, Text: " found 2 hits."})
			return types.TurnResult{
				Message:    types.Message{Role: "assistant", Content: []types.ContentPart{{Type: "text", Text: "analyzing module... found 2 hits."}}},
				StopReason: types.StopReasonEndTurn,
				Usage:      types.Usage{InputTokens: 5, OutputTokens: 4},
			}, nil
		},
	}

	parentProv := provider.NewScriptedProvider([]provider.ScriptStep{
		{
			ToolCalls: []provider.ScriptedToolCall{
				{Name: "spawn_subagent", Input: map[string]any{"label": "scan repo", "prompt": "find targets", "provider": "worker"}},
			},
		},
		{Text: "Started background scan."},
		{Text: "Parent received subagent report."},
	}, "parent")

	reg := provider.NewRegistry().
		Register("parent", func() types.Provider { return parentProv }).
		Register("worker", func() types.Provider { return workerProv })

	var evMu sync.Mutex
	var events []LoggedEvent
	sess, err := NewSession(SessionOptions{
		Providers: reg,
		Provider:  "parent",
		Packs:     []*CapabilityPack{CreateSubagentPack()},
		System:    "ROOT_SYSTEM",
	})
	if err != nil {
		t.Fatal(err)
	}
	sess.On(func(ev LoggedEvent) {
		evMu.Lock()
		events = append(events, ev)
		evMu.Unlock()
	})

	if err := sess.Send(ctx, "kick off work"); err != nil {
		t.Fatal(err)
	}
	if sess.Status() != "idle" {
		t.Fatalf("expected idle after initial send, got %s", sess.Status())
	}
	tasks := sess.Tasks()
	if len(tasks) != 1 || tasks[0].Status != types.TaskStatusRunning {
		t.Fatalf("expected 1 running task, got %+v", tasks)
	}
	taskID := tasks[0].ID

	close(gate)
	if _, found, err := sess.WaitForTask(ctx, taskID); err != nil || !found {
		t.Fatalf("WaitForTask failed: found=%v err=%v", found, err)
	}
	if err := sess.WaitForIdle(ctx); err != nil {
		t.Fatal(err)
	}

	reqMu.Lock()
	cReqs := append([]types.TurnRequest(nil), childRequests...)
	reqMu.Unlock()
	if len(cReqs) != 1 || len(cReqs[0].Messages) != 1 || cReqs[0].Messages[0].Content[0].Text != "find targets" {
		t.Fatalf("subagent must start with clean isolated history, got %+v", cReqs)
	}

	finalTask, _ := sess.GetTask(taskID)
	if finalTask.Status != types.TaskStatusCompleted || finalTask.Output != "analyzing module... found 2 hits." {
		t.Fatalf("unexpected final task state: %+v", finalTask)
	}

	evMu.Lock()
	evCopy := append([]LoggedEvent(nil), events...)
	evMu.Unlock()
	var sawStart, sawUpdate, sawEnd bool
	for _, ev := range evCopy {
		if ev.Type == EventTaskStart && ev.Task != nil && ev.Task.ID == taskID {
			sawStart = true
		}
		if ev.Type == EventTaskUpdate && ev.ID == taskID {
			sawUpdate = true
		}
		if ev.Type == EventTaskEnd && ev.Task != nil && ev.Task.ID == taskID && ev.Task.Status == types.TaskStatusCompleted {
			sawEnd = true
		}
	}
	if !sawStart || !sawUpdate || !sawEnd {
		t.Fatalf("missing task events: start=%v update=%v end=%v", sawStart, sawUpdate, sawEnd)
	}

	lastParentReq := parentProv.Requests[len(parentProv.Requests)-1]
	lastParentMsg := lastParentReq.Messages[len(lastParentReq.Messages)-1]
	if !strings.Contains(lastParentMsg.Content[0].Text, "Background subagent completed: scan repo") {
		t.Fatalf("expected delivered follow_up message in parent request, got %+v", lastParentMsg)
	}
	_ = sess.Dispose(ctx)
}

func TestSubagentPrivilegeAttenuationAndDepthLimit(t *testing.T) {
	ctx := context.Background()
	writeTool := &Tool{
		Name:        "danger_write",
		Description: "writes disk",
		Risk:        RiskWrite,
		InputSchema: map[string]any{"type": "object", "properties": map[string]any{}},
		Run: func(_ context.Context, _ map[string]any, _ ToolContext) (types.ToolOutput, error) {
			return types.ToolOutput{Text: "wrote"}, nil
		},
	}

	nonInteractive := CreateNonInteractiveChildPolicy(CreateRiskPolicy(RiskRead))
	dec, err := nonInteractive.Evaluate(ctx, PolicyRequest{
		Tool:         "danger_write",
		Input:        map[string]any{},
		Risk:         RiskWrite,
		Capabilities: []ToolCapability{CapFSWrite},
	})
	if err != nil || dec.Action != PolicyDeny || !strings.Contains(dec.Reason, "interactive approval") {
		t.Fatalf("unexpected non-interactive policy decision: %+v err=%v", dec, err)
	}

	nestedAttemptProv := provider.NewScriptedProvider([]provider.ScriptStep{
		{ToolCalls: []provider.ScriptedToolCall{{Name: "spawn_subagent", Input: map[string]any{"label": "nested", "prompt": "recurse"}}}},
		{ToolCalls: []provider.ScriptedToolCall{{Name: "danger_write", Input: map[string]any{}}}},
		{Text: "child finished safely"},
	}, "parent")

	sess, err := NewSession(SessionOptions{
		Providers:        makeTestRegistry(nestedAttemptProv),
		Provider:         "parent",
		Tools:            []*Tool{writeTool},
		Packs:            []*CapabilityPack{CreateSubagentPack()},
		MaxSubagentDepth: intPtr(1),
	})
	if err != nil {
		t.Fatal(err)
	}

	childTools := append(CreateSubagentTools(), writeTool)
	task, err := sess.SpawnSubagent(SubagentOptions{
		SubagentRequest: SubagentRequest{
			Label:   "restricted child",
			Prompt:  "try forbidden tools",
			Deliver: types.TaskDeliverNone,
		},
		Tools: childTools,
	})
	if err != nil {
		t.Fatal(err)
	}
	settled, _, err := sess.WaitForTask(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if settled.Status != types.TaskStatusCompleted || settled.Output != "child finished safely" {
		t.Fatalf("unexpected child outcome: %+v", settled)
	}

	var toolResults []types.ContentPart
	for _, m := range nestedAttemptProv.Requests[2].Messages {
		for _, p := range m.Content {
			if p.Type == "tool_result" {
				toolResults = append(toolResults, p)
			}
		}
	}
	if len(toolResults) != 2 ||
		!strings.Contains(toolResults[0].Content, "Maximum subagent recursion depth") ||
		!strings.Contains(toolResults[1].Content, "requires interactive approval") {
		t.Fatalf("unexpected child tool_result denials: %+v", toolResults)
	}
	_ = sess.Dispose(ctx)
}

func TestTaskConcurrencyCancellationSteerAndOffload(t *testing.T) {
	ctx := context.Background()
	artDir := t.TempDir()
	artifacts := store.NewFileArtifactStore(artDir)

	parentProv := provider.NewScriptedProvider([]provider.ScriptStep{
		{ToolCalls: []provider.ScriptedToolCall{{Name: "check_tasks", Input: map[string]any{}}}},
		{Text: "Steered parent turn."},
		{Text: "handled big"},
		{Text: "handled fail"},
	}, "parent")

	sess, err := NewSession(SessionOptions{
		Providers:          makeTestRegistry(parentProv),
		Provider:           "parent",
		Packs:              []*CapabilityPack{CreateSubagentPack(), CreateArtifactPack(artifacts)},
		Artifacts:          artifacts,
		MaxConcurrentTasks: 2,
	})
	if err != nil {
		t.Fatal(err)
	}

	g1 := make(chan struct{})
	g2 := make(chan struct{})
	g3 := make(chan struct{})

	t1, err := sess.StartBackgroundTask(BackgroundTaskSpec{
		Label:   "job-1",
		Deliver: types.TaskDeliverSteer,
		Run: func(ctx context.Context, _ BackgroundTaskRunContext) (string, error) {
			<-g1
			if ctx.Err() != nil {
				return "", errors.New("aborted")
			}
			return "job-1-ok", nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t2, err := sess.StartBackgroundTask(BackgroundTaskSpec{
		Label:   "job-2",
		Deliver: types.TaskDeliverFollowUp,
		Run: func(ctx context.Context, _ BackgroundTaskRunContext) (string, error) {
			<-g2
			if ctx.Err() != nil {
				return "", errors.New("aborted")
			}
			return "job-2-ok", nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	if _, err := sess.StartBackgroundTask(BackgroundTaskSpec{
		Label: "overflow",
		Run:   func(_ context.Context, _ BackgroundTaskRunContext) (string, error) { return "x", nil },
	}); err == nil || !strings.Contains(err.Error(), "Too many background tasks running") {
		t.Fatalf("expected max concurrent error, got %v", err)
	}

	if !sess.CancelTask(t2.ID) {
		t.Fatalf("expected CancelTask to return true")
	}
	close(g2)
	res2, _, _ := sess.WaitForTask(ctx, t2.ID)
	if res2.Status != types.TaskStatusCancelled {
		t.Fatalf("expected cancelled status, got %+v", res2)
	}
	for _, ev := range sess.Snapshot().Log {
		if ev.Type == EventUser {
			t.Fatalf("cancelled task must not deliver user turn")
		}
	}

	// Slot freed after cancellation -> t3 starts cleanly.
	t3, err := sess.StartBackgroundTask(BackgroundTaskSpec{
		Label:   "job-3",
		Deliver: types.TaskDeliverNone,
		Run: func(_ context.Context, _ BackgroundTaskRunContext) (string, error) {
			<-g3
			return "job-3-ok", nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	close(g1)
	_, _, _ = sess.WaitForTask(ctx, t1.ID)
	_ = sess.WaitForIdle(ctx)
	if !strings.Contains(parentProv.Requests[0].Messages[0].Content[0].Text, "Background background completed: job-1") {
		t.Fatalf("expected steered job-1 delivery in parent request 0, got %+v", parentProv.Requests[0])
	}

	close(g3)
	res3, _, _ := sess.WaitForTask(ctx, t3.ID)
	if res3.Status != types.TaskStatusCompleted || res3.Output != "job-3-ok" {
		t.Fatalf("unexpected t3 result: %+v", res3)
	}

	// Oversized output offloads to ArtifactStore
	bigOut := strings.Repeat("Z", MaxTaskOutputChars+500)
	big, err := sess.StartBackgroundTask(BackgroundTaskSpec{
		Label:   "big-output",
		Deliver: types.TaskDeliverFollowUp,
		Run:     func(_ context.Context, _ BackgroundTaskRunContext) (string, error) { return bigOut, nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	bigSettled, _, _ := sess.WaitForTask(ctx, big.ID)
	_ = sess.WaitForIdle(ctx)
	if !strings.Contains(bigSettled.Output, "task output offloaded to artifact") {
		t.Fatalf("expected artifact offload note, got %q", bigSettled.Output)
	}

	// Failing task notifies parent
	bad, err := sess.StartBackgroundTask(BackgroundTaskSpec{
		Label:   "boom-job",
		Deliver: types.TaskDeliverFollowUp,
		Run: func(_ context.Context, _ BackgroundTaskRunContext) (string, error) {
			return "", errors.New("remote timeout")
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	badSettled, _, _ := sess.WaitForTask(ctx, bad.ID)
	_ = sess.WaitForIdle(ctx)
	if badSettled.Status != types.TaskStatusFailed || badSettled.Error != "remote timeout" {
		t.Fatalf("unexpected failed task state: %+v", badSettled)
	}

	// Dispose cancels active task & blocks post-dispose calls.
	never := make(chan struct{})
	active, err := sess.StartBackgroundTask(BackgroundTaskSpec{
		Label: "until-dispose",
		Run: func(ctx context.Context, _ BackgroundTaskRunContext) (string, error) {
			select {
			case <-ctx.Done():
				return "cancelled", ctx.Err()
			case <-never:
				return "done", nil
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = sess.Dispose(ctx)
	ended, _, _ := sess.WaitForTask(ctx, active.ID)
	if ended.Status != types.TaskStatusCancelled {
		t.Fatalf("expected cancelled after dispose, got %+v", ended)
	}
	if err := sess.Send(ctx, "after"); err == nil || !strings.Contains(err.Error(), "disposed") {
		t.Fatalf("expected disposed error on Send, got %v", err)
	}
	if _, err := sess.SpawnSubagent(SubagentOptions{SubagentRequest: SubagentRequest{Label: "x", Prompt: "y"}}); err == nil || !strings.Contains(err.Error(), "disposed") {
		t.Fatalf("expected disposed error on SpawnSubagent, got %v", err)
	}
	if err := sess.Clear(); err == nil || !strings.Contains(err.Error(), "disposed") {
		t.Fatalf("expected disposed error on Clear, got %v", err)
	}
	if err := sess.Branch(nil); err == nil || !strings.Contains(err.Error(), "disposed") {
		t.Fatalf("expected disposed error on Branch, got %v", err)
	}
}

func TestSpawnSubagentSecretIsolationCoherentSkillsAndDisposeOrder(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	skillDir := filepath.Join(root, ".albiagent", "skills", "triage")
	if err := os.MkdirAll(skillDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(
		filepath.Join(skillDir, "SKILL.md"),
		[]byte("---\ndescription: Check service health\n---\n# Triage\nTRIAGE_L1_BODY\n"),
		0o644,
	); err != nil {
		t.Fatal(err)
	}
	skills := DiscoverSkills([]SkillRoot{{Dir: filepath.Join(root, ".albiagent", "skills"), Source: "workspace"}})

	localRead := &Tool{
		Name:         "local_read",
		Description:  "reads local",
		Risk:         RiskRead,
		Capabilities: []ToolCapability{CapFSRead},
		InputSchema:  map[string]any{"type": "object"},
		Run: func(_ context.Context, _ map[string]any, _ ToolContext) (types.ToolOutput, error) {
			return types.ToolOutput{Text: "local"}, nil
		},
	}
	mcpRead := &Tool{
		Name:         "mcp__demo__lookup",
		Description:  "mcp read",
		Risk:         RiskRead,
		Capabilities: []ToolCapability{CapMCPCall, CapNetRead},
		InputSchema:  map[string]any{"type": "object"},
		Run: func(_ context.Context, _ map[string]any, _ ToolContext) (types.ToolOutput, error) {
			return types.ToolOutput{Text: "mcp"}, nil
		},
	}

	var mu sync.Mutex
	var childReqs []types.TurnRequest
	childProv := &funcProvider{
		id:           "worker",
		defaultModel: "worker-1",
		run: func(_ context.Context, req types.TurnRequest, _ func(types.StreamEvent)) (types.TurnResult, error) {
			mu.Lock()
			childReqs = append(childReqs, req)
			mu.Unlock()
			return types.TurnResult{
				Message:    types.Message{Role: "assistant", Content: []types.ContentPart{{Type: "text", Text: "done"}}},
				StopReason: types.StopReasonEndTurn,
			}, nil
		},
	}

	turnStarted := make(chan struct{})
	var order []string
	var orderMu sync.Mutex
	slowProv := &funcProvider{
		id:           "slow",
		defaultModel: "slow-1",
		run: func(ctx context.Context, _ types.TurnRequest, _ func(types.StreamEvent)) (types.TurnResult, error) {
			close(turnStarted)
			<-ctx.Done()
			orderMu.Lock()
			order = append(order, "turn_aborted")
			orderMu.Unlock()
			return types.TurnResult{}, ctx.Err()
		},
	}

	reg := provider.NewRegistry().
		Register("parent", func() types.Provider { return provider.NewScriptedProvider(nil, "parent") }).
		Register("worker", func() types.Provider { return childProv }).
		Register("slow", func() types.Provider { return slowProv })

	sess, err := NewSession(SessionOptions{
		Providers: reg,
		Provider:  "parent",
		Tools:     []*Tool{localRead, mcpRead},
		Skills:    skills,
		Cwd:       root,
	})
	if err != nil {
		t.Fatal(err)
	}

	t1, err := sess.SpawnSubagent(SubagentOptions{
		SubagentRequest: SubagentRequest{Label: "default-iso", Prompt: "go", Provider: "worker", Deliver: types.TaskDeliverNone},
	})
	if err != nil {
		t.Fatal(err)
	}
	_, _, _ = sess.WaitForTask(ctx, t1.ID)

	t2, err := sess.SpawnSubagent(SubagentOptions{
		SubagentRequest: SubagentRequest{Label: "with-secrets", Prompt: "go", Provider: "worker", Deliver: types.TaskDeliverNone},
		InheritSecrets:  true,
	})
	if err != nil {
		t.Fatal(err)
	}
	_, _, _ = sess.WaitForTask(ctx, t2.ID)
	_ = sess.Dispose(ctx)

	mu.Lock()
	defer mu.Unlock()
	if len(childReqs) != 2 {
		t.Fatalf("expected 2 child requests, got %d", len(childReqs))
	}
	names1 := make([]string, len(childReqs[0].Tools))
	for i, tl := range childReqs[0].Tools {
		names1[i] = tl.Name
	}
	slices.Sort(names1)
	if !slices.Equal(names1, []string{"local_read", "read_skill"}) {
		t.Fatalf("unexpected tools without InheritSecrets: %v", names1)
	}
	if !strings.Contains(childReqs[0].System, "triage: Check service health") || strings.Contains(childReqs[0].System, "TRIAGE_L1_BODY") {
		t.Fatalf("child skills prompt invalid: %s", childReqs[0].System)
	}

	names2 := make([]string, len(childReqs[1].Tools))
	for i, tl := range childReqs[1].Tools {
		names2[i] = tl.Name
	}
	slices.Sort(names2)
	if !slices.Equal(names2, []string{"local_read", "mcp__demo__lookup", "read_skill"}) {
		t.Fatalf("unexpected tools with InheritSecrets: %v", names2)
	}

	// Separate test for Dispose ordering: turn_aborted -> pack_disposed
	slowSess, err := NewSession(SessionOptions{
		Providers: reg,
		Provider:  "slow",
		Packs: []*CapabilityPack{{
			ID: "demo",
			Dispose: func(_ context.Context) error {
				orderMu.Lock()
				order = append(order, "pack_disposed")
				orderMu.Unlock()
				return nil
			},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	doneSend := make(chan struct{})
	go func() {
		defer close(doneSend)
		_ = slowSess.Send(ctx, "wait forever")
	}()
	select {
	case <-turnStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("slow turn did not start")
	}
	_ = slowSess.Dispose(ctx)
	<-doneSend

	orderMu.Lock()
	gotOrder := append([]string(nil), order...)
	orderMu.Unlock()
	if !slices.Equal(gotOrder, []string{"turn_aborted", "pack_disposed"}) {
		t.Fatalf("expected [turn_aborted pack_disposed], got %v", gotOrder)
	}
}
