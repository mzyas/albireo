package core

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/mzyas/albiagent/runtime/internal/fsutil"
	"github.com/mzyas/albiagent/runtime/internal/types"
)

const (
	DefaultMaxConcurrentTasks = 4
	DefaultMaxSubagentDepth   = 1
	DefaultSubagentMaxSteps   = 12
	DefaultTaskTimeout        = 180 * time.Second
	MaxTrackedTasks           = 50
	MaxTaskProgressChars      = 500
	MaxTaskOutputChars        = 8_000
)

// SubagentToolNames lists subagent management tool names excluded from auto-inherited child toolsets.
var SubagentToolNames = map[string]struct{}{
	"spawn_subagent": {},
	"check_tasks":    {},
	"cancel_task":    {},
}

// BackgroundTaskRunContext is passed to background task runners to stream progress updates.
type BackgroundTaskRunContext struct {
	ID             string
	ReportProgress func(progress string, text ...string)
}

// BackgroundTaskSpec describes an asynchronous background task tracked by TaskManager.
type BackgroundTaskSpec struct {
	Label    string
	Kind     types.BackgroundTaskKind
	Deliver  types.TaskDeliveryMode
	Timeout  time.Duration
	Provider string
	Model    string
	Run      func(ctx context.Context, rctx BackgroundTaskRunContext) (string, error)
}

// SubagentRequest configures SpawnSubagent via TaskHost or direct Session call.
type SubagentRequest struct {
	Label    string
	Prompt   string
	Provider string
	Model    string
	Deliver  types.TaskDeliveryMode
	MaxSteps int
	Timeout  time.Duration
	System   string
}

// SubagentOptions extends SubagentRequest with explicit child tool overrides and secret inheritance.
type SubagentOptions struct {
	SubagentRequest
	Tools          []*Tool
	InheritSecrets bool
}

// TaskHost is exposed to tools via ToolContext.Tasks without coupling tools directly to Session.
type TaskHost interface {
	SpawnSubagent(req SubagentRequest) (types.BackgroundTaskState, error)
	Tasks() []types.BackgroundTaskState
	GetTask(id string) (types.BackgroundTaskState, bool)
	CancelTask(id string) bool
}

// TaskManagerCallbacks routes lifecycle events and output delivery to the owning Session.
type TaskManagerCallbacks struct {
	OnStart       func(task types.BackgroundTaskState)
	OnUpdate      func(id string, progress *string, text string)
	OnEnd         func(task types.BackgroundTaskState)
	OnDeliver     func(mode types.TaskDeliveryMode, message string)
	OffloadOutput func(ctx context.Context, label, text string) (string, error)
}

// TaskManagerOptions configures NewTaskManager.
type TaskManagerOptions struct {
	MaxConcurrent int
	Callbacks     TaskManagerCallbacks
}

type taskEntry struct {
	state      types.BackgroundTaskState
	deliver    types.TaskDeliveryMode
	ctx        context.Context
	cancel     context.CancelFunc
	done       chan struct{}
	finalState types.BackgroundTaskState
	cancelled  bool
	timedOut   bool
	timer      *time.Timer
}

// TaskManager tracks asynchronous background tasks and subagents for a single Session.
type TaskManager struct {
	maxConcurrent int
	callbacks     TaskManagerCallbacks

	mu       sync.Mutex
	entries  map[string]*taskEntry
	order    []string
	seq      int64
	disposed bool
}

// NewTaskManager creates a TaskManager enforcing maxConcurrent active background tasks.
func NewTaskManager(opts TaskManagerOptions) *TaskManager {
	maxConc := opts.MaxConcurrent
	if maxConc <= 0 {
		maxConc = DefaultMaxConcurrentTasks
	}
	return &TaskManager{
		maxConcurrent: maxConc,
		callbacks:     opts.Callbacks,
		entries:       make(map[string]*taskEntry),
	}
}

// FormatTaskDeliveryMessage formats a settled task's result for parent turn injection.
func FormatTaskDeliveryMessage(task types.BackgroundTaskState) string {
	if task.Status == types.TaskStatusCompleted {
		out := task.Output
		if out == "" {
			out = "(no output)"
		}
		return fmt.Sprintf("[Background %s completed: %s (%s)]\n%s", task.Kind, task.Label, task.ID, out)
	}
	errText := task.Error
	if errText == "" {
		errText = "Unknown error"
	}
	return fmt.Sprintf("[Background %s %s: %s (%s)]\nError: %s", task.Kind, task.Status, task.Label, task.ID, errText)
}

// Start registers and launches an asynchronous background task.
func (m *TaskManager) Start(spec BackgroundTaskSpec) (types.BackgroundTaskState, error) {
	label := strings.TrimSpace(spec.Label)
	if label == "" {
		return types.BackgroundTaskState{}, errors.New("Task label must not be empty.")
	}
	if spec.Run == nil {
		return types.BackgroundTaskState{}, errors.New("Task runner function is required.")
	}

	kind := spec.Kind
	if kind == "" {
		kind = types.TaskKindBackground
	}
	deliver := spec.Deliver
	if deliver == "" {
		deliver = types.TaskDeliverFollowUp
	}

	m.mu.Lock()
	if m.disposed {
		m.mu.Unlock()
		return types.BackgroundTaskState{}, errors.New("Session has been disposed.")
	}
	if m.runningCountLocked() >= m.maxConcurrent {
		m.mu.Unlock()
		return types.BackgroundTaskState{}, fmt.Errorf("Too many background tasks running (max %d).", m.maxConcurrent)
	}

	m.seq++
	id := fmt.Sprintf("task_%d_%s", m.seq, randomTaskHex(3))
	ctx, cancel := context.WithCancel(context.Background())
	state := types.BackgroundTaskState{
		ID:        id,
		Kind:      kind,
		Label:     label,
		Status:    types.TaskStatusRunning,
		StartedAt: time.Now().UnixMilli(),
		Provider:  spec.Provider,
		Model:     spec.Model,
	}
	entry := &taskEntry{
		state:   state,
		deliver: deliver,
		ctx:     ctx,
		cancel:  cancel,
		done:    make(chan struct{}),
	}
	if spec.Timeout > 0 {
		entry.timer = time.AfterFunc(spec.Timeout, func() {
			m.mu.Lock()
			if entry.state.Status != types.TaskStatusRunning || entry.cancelled {
				m.mu.Unlock()
				return
			}
			entry.timedOut = true
			cancelFn := entry.cancel
			m.mu.Unlock()
			cancelFn()
		})
	}

	m.entries[id] = entry
	m.order = append(m.order, id)
	m.pruneSettledLocked()
	initialSnap := cloneTaskState(state)
	m.mu.Unlock()

	if m.callbacks.OnStart != nil {
		m.callbacks.OnStart(initialSnap)
	}

	runCtx := BackgroundTaskRunContext{
		ID: id,
		ReportProgress: func(progress string, text ...string) {
			m.mu.Lock()
			if entry.state.Status != types.TaskStatusRunning || entry.cancelled || entry.ctx.Err() != nil {
				m.mu.Unlock()
				return
			}
			clippedProg := clipTaskText(progress, MaxTaskProgressChars)
			entry.state.Progress = clippedProg
			var clippedText string
			if len(text) > 0 {
				clippedText = clipTaskText(text[0], MaxTaskProgressChars)
			}
			m.mu.Unlock()

			if m.callbacks.OnUpdate != nil {
				m.callbacks.OnUpdate(id, &clippedProg, clippedText)
			}
		},
	}

	go func() {
		defer cancel()

		finish := func(deliverResult bool) {
			m.mu.Lock()
			if entry.timer != nil {
				entry.timer.Stop()
				entry.timer = nil
			}
			snapshot := cloneTaskState(entry.state)
			entry.finalState = snapshot
			disposed := m.disposed
			m.mu.Unlock()

			if m.callbacks.OnEnd != nil {
				m.callbacks.OnEnd(snapshot)
			}
			if deliverResult && !disposed && deliver != types.TaskDeliverNone && m.callbacks.OnDeliver != nil {
				func() {
					defer func() { _ = recover() }()
					m.callbacks.OnDeliver(deliver, FormatTaskDeliveryMessage(snapshot))
				}()
			}
			close(entry.done)
		}

		rawOut, runErr := spec.Run(ctx, runCtx)
		endedAt := time.Now().UnixMilli()

		m.mu.Lock()
		cancelled := entry.cancelled
		timedOut := entry.timedOut
		if cancelled {
			entry.state.Status = types.TaskStatusCancelled
			entry.state.EndedAt = &endedAt
			entry.state.Error = "Cancelled."
			m.mu.Unlock()
			finish(false)
			return
		}
		if timedOut && runErr == nil {
			runErr = fmt.Errorf("Timed out after %s.", spec.Timeout)
		}
		m.mu.Unlock()

		if runErr != nil {
			errMsg := runErr.Error()
			if timedOut {
				errMsg = fmt.Sprintf("Timed out after %s.", spec.Timeout)
			}
			if strings.TrimSpace(errMsg) == "" {
				errMsg = "Task failed."
			}
			errEnd := time.Now().UnixMilli()
			m.mu.Lock()
			if entry.cancelled {
				entry.state.Status = types.TaskStatusCancelled
				entry.state.EndedAt = &errEnd
				entry.state.Error = "Cancelled."
				m.mu.Unlock()
				finish(false)
				return
			}
			entry.state.Status = types.TaskStatusFailed
			entry.state.EndedAt = &errEnd
			entry.state.Error = clipTaskText(errMsg, 1000)
			m.mu.Unlock()
			finish(true)
			return
		}

		output := rawOut
		if len([]rune(output)) > MaxTaskOutputChars {
			if m.callbacks.OffloadOutput != nil {
				offloaded, offErr := m.callbacks.OffloadOutput(context.Background(), label, output)
				if offErr == nil && offloaded != "" {
					output = offloaded
				} else {
					output = truncateTaskOutput(output)
				}
			} else {
				output = truncateTaskOutput(output)
			}
		}

		doneAt := time.Now().UnixMilli()
		m.mu.Lock()
		if entry.cancelled {
			entry.state.Status = types.TaskStatusCancelled
			entry.state.EndedAt = &doneAt
			entry.state.Error = "Cancelled."
			m.mu.Unlock()
			finish(false)
			return
		}
		entry.state.Status = types.TaskStatusCompleted
		entry.state.EndedAt = &doneAt
		entry.state.Output = output
		m.mu.Unlock()
		finish(true)
	}()

	return initialSnap, nil
}

// List returns snapshots of all tracked tasks in start order.
func (m *TaskManager) List() []types.BackgroundTaskState {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]types.BackgroundTaskState, 0, len(m.order))
	for _, id := range m.order {
		if e, ok := m.entries[id]; ok {
			out = append(out, cloneTaskState(e.state))
		}
	}
	return out
}

// Get returns a snapshot of the task matching id.
func (m *TaskManager) Get(id string) (types.BackgroundTaskState, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	e, ok := m.entries[id]
	if !ok {
		return types.BackgroundTaskState{}, false
	}
	return cloneTaskState(e.state), true
}

// RunningCount returns the number of currently active tasks.
func (m *TaskManager) RunningCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.runningCountLocked()
}

func (m *TaskManager) runningCountLocked() int {
	count := 0
	for _, e := range m.entries {
		if e.state.Status == types.TaskStatusRunning {
			count++
		}
	}
	return count
}

// Cancel aborts a running task without delivering its output into the parent session.
func (m *TaskManager) Cancel(id string) bool {
	m.mu.Lock()
	entry, ok := m.entries[id]
	if !ok || entry.state.Status != types.TaskStatusRunning || entry.cancelled {
		m.mu.Unlock()
		return false
	}
	entry.cancelled = true
	if entry.timer != nil {
		entry.timer.Stop()
		entry.timer = nil
	}
	cancelFn := entry.cancel
	m.mu.Unlock()

	cancelFn()
	return true
}

// CancelAll cancels every running task and returns the number cancelled.
func (m *TaskManager) CancelAll() int {
	m.mu.Lock()
	ids := append([]string(nil), m.order...)
	m.mu.Unlock()

	count := 0
	for _, id := range ids {
		if m.Cancel(id) {
			count++
		}
	}
	return count
}

// WaitFor blocks until task id settles or ctx is cancelled.
func (m *TaskManager) WaitFor(ctx context.Context, id string) (types.BackgroundTaskState, bool, error) {
	m.mu.Lock()
	entry, ok := m.entries[id]
	m.mu.Unlock()
	if !ok {
		return types.BackgroundTaskState{}, false, nil
	}
	select {
	case <-entry.done:
		return cloneTaskState(entry.finalState), true, nil
	case <-ctx.Done():
		return types.BackgroundTaskState{}, true, ctx.Err()
	}
}

// WaitForAll blocks until every tracked task settles or ctx is cancelled.
func (m *TaskManager) WaitForAll(ctx context.Context) error {
	m.mu.Lock()
	chans := make([]chan struct{}, 0, len(m.order))
	for _, id := range m.order {
		if e, ok := m.entries[id]; ok {
			chans = append(chans, e.done)
		}
	}
	m.mu.Unlock()

	for _, ch := range chans {
		select {
		case <-ch:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

// Dispose marks the manager disposed, cancels all active tasks, and waits for settlement.
func (m *TaskManager) Dispose(ctx context.Context) error {
	m.mu.Lock()
	m.disposed = true
	m.mu.Unlock()
	m.CancelAll()
	return m.WaitForAll(ctx)
}

func (m *TaskManager) pruneSettledLocked() {
	if len(m.entries) <= MaxTrackedTasks {
		return
	}
	keptOrder := m.order[:0]
	for _, id := range m.order {
		e := m.entries[id]
		if e == nil {
			continue
		}
		if len(m.entries) > MaxTrackedTasks && e.state.Status != types.TaskStatusRunning {
			delete(m.entries, id)
			continue
		}
		keptOrder = append(keptOrder, id)
	}
	m.order = keptOrder
}

// CreateSubagentTools constructs `spawn_subagent`, `check_tasks`, and `cancel_task`.
func CreateSubagentTools() []*Tool {
	spawn := &Tool{
		Name:         "spawn_subagent",
		Description:  "Launch an asynchronous background subagent with an isolated fresh context (read-only non-interactive tools by default) to perform parallel research or analysis. Returns a task ID immediately while running in the background.",
		Risk:         RiskRead,
		Capabilities: []ToolCapability{CapAgentSpawn},
		Concurrency:  ConcurrencyParallel,
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"label": map[string]any{
					"type":        "string",
					"minLength":   1,
					"maxLength":   120,
					"description": "Short human-readable task label.",
				},
				"prompt": map[string]any{
					"type":        "string",
					"minLength":   1,
					"description": "Self-contained instructions for the subagent.",
				},
				"provider": map[string]any{
					"type":        "string",
					"minLength":   1,
					"description": "Optional registered provider ID override.",
				},
				"model": map[string]any{
					"type":        "string",
					"minLength":   1,
					"description": "Optional model ID override.",
				},
				"deliver": map[string]any{
					"type":        "string",
					"enum":        []string{string(types.TaskDeliverFollowUp), string(types.TaskDeliverSteer), string(types.TaskDeliverNone)},
					"description": "How to report completion to the parent session (default: follow_up).",
				},
				"maxSteps": map[string]any{
					"type":        "integer",
					"minimum":     1,
					"maximum":     30,
					"description": "Optional step cap for the child agent.",
				},
			},
			"required":             []string{"label", "prompt"},
			"additionalProperties": false,
		},
		Run: func(_ context.Context, input map[string]any, tctx ToolContext) (types.ToolOutput, error) {
			if tctx.Tasks == nil {
				return types.ToolOutput{}, errors.New("Subagent scheduler is not available in this session.")
			}
			deliver := types.TaskDeliveryMode(InputString(input, "deliver"))
			effectiveDeliver := deliver
			if effectiveDeliver == "" {
				effectiveDeliver = types.TaskDeliverFollowUp
			}
			task, err := tctx.Tasks.SpawnSubagent(SubagentRequest{
				Label:    InputString(input, "label"),
				Prompt:   InputString(input, "prompt"),
				Provider: InputString(input, "provider"),
				Model:    InputString(input, "model"),
				Deliver:  deliver,
				MaxSteps: InputInt(input, "maxSteps", 0),
			})
			if err != nil {
				return types.ToolOutput{}, err
			}
			payload := struct {
				ID       string                     `json:"id"`
				Label    string                     `json:"label"`
				Status   types.BackgroundTaskStatus `json:"status"`
				Provider string                     `json:"provider,omitempty"`
				Model    string                     `json:"model,omitempty"`
				Deliver  types.TaskDeliveryMode     `json:"deliver"`
			}{
				ID:       task.ID,
				Label:    task.Label,
				Status:   task.Status,
				Provider: task.Provider,
				Model:    task.Model,
				Deliver:  effectiveDeliver,
			}
			raw, err := fsutil.MarshalJSONIndentNoEscape(payload, "", "  ")
			if err != nil {
				return types.ToolOutput{}, err
			}
			return types.ToolOutput{Text: strings.TrimSuffix(string(raw), "\n")}, nil
		},
	}

	check := &Tool{
		Name:         "check_tasks",
		Description:  "Inspect status, progress, and results of background tasks and subagents in this session.",
		Risk:         RiskRead,
		Capabilities: []ToolCapability{CapAgentSpawn},
		Concurrency:  ConcurrencyParallel,
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"id": map[string]any{
					"type":        "string",
					"minLength":   1,
					"description": "Optional specific task ID; omits to list all tasks.",
				},
			},
			"additionalProperties": false,
		},
		Run: func(_ context.Context, input map[string]any, tctx ToolContext) (types.ToolOutput, error) {
			if tctx.Tasks == nil {
				return types.ToolOutput{}, errors.New("Subagent scheduler is not available in this session.")
			}
			if id := InputString(input, "id"); id != "" {
				task, found := tctx.Tasks.GetTask(id)
				if !found {
					return types.ToolOutput{Text: fmt.Sprintf("Task %q not found.", id)}, nil
				}
				raw, err := fsutil.MarshalJSONIndentNoEscape(task, "", "  ")
				if err != nil {
					return types.ToolOutput{}, err
				}
				return types.ToolOutput{Text: strings.TrimSuffix(string(raw), "\n")}, nil
			}
			list := tctx.Tasks.Tasks()
			if len(list) == 0 {
				return types.ToolOutput{Text: "No background tasks recorded in this session."}, nil
			}
			raw, err := fsutil.MarshalJSONIndentNoEscape(list, "", "  ")
			if err != nil {
				return types.ToolOutput{}, err
			}
			return types.ToolOutput{Text: strings.TrimSuffix(string(raw), "\n")}, nil
		},
	}

	cancelTool := &Tool{
		Name:         "cancel_task",
		Description:  "Cancel a running background task or subagent by its task ID.",
		Risk:         RiskRead,
		Capabilities: []ToolCapability{CapAgentSpawn},
		Concurrency:  ConcurrencySequential,
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"id": map[string]any{
					"type":        "string",
					"minLength":   1,
					"description": "Task ID to cancel.",
				},
			},
			"required":             []string{"id"},
			"additionalProperties": false,
		},
		Run: func(_ context.Context, input map[string]any, tctx ToolContext) (types.ToolOutput, error) {
			if tctx.Tasks == nil {
				return types.ToolOutput{}, errors.New("Subagent scheduler is not available in this session.")
			}
			id := InputString(input, "id")
			if tctx.Tasks.CancelTask(id) {
				return types.ToolOutput{Text: fmt.Sprintf("Cancellation requested for task %q.", id)}, nil
			}
			return types.ToolOutput{Text: fmt.Sprintf("Task %q is not running.", id)}, nil
		},
	}

	return []*Tool{spawn, check, cancelTool}
}

// CreateSubagentPack wraps CreateSubagentTools in a mountable CapabilityPack.
func CreateSubagentPack() *CapabilityPack {
	return &CapabilityPack{
		ID:          "subagent",
		Description: "Asynchronous background subagent delegation, inspection, and cancellation",
		Prompt:      "You can delegate independent research or analysis to background subagents with `spawn_subagent`. Subagents run asynchronously with isolated history and non-interactive read-only privileges, and deliver results back to your queue upon completion; inspect with `check_tasks` or stop with `cancel_task`.",
		Tools:       CreateSubagentTools(),
	}
}

func cloneTaskState(t types.BackgroundTaskState) types.BackgroundTaskState {
	cp := t
	if t.EndedAt != nil {
		end := *t.EndedAt
		cp.EndedAt = &end
	}
	return cp
}

func clipTaskText(text string, maxRunes int) string {
	r := []rune(text)
	if len(r) <= maxRunes {
		return text
	}
	return string(r[:maxRunes-1]) + "…"
}

func truncateTaskOutput(text string) string {
	return sliceRunes(text, MaxTaskOutputChars) + "\n…[truncated]"
}

func randomTaskHex(nBytes int) string {
	b := make([]byte, nBytes)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func filterAutoSubagentTools(tools []*Tool, inheritSecrets, inheritSkills bool) []*Tool {
	var out []*Tool
	for _, t := range tools {
		if t.Risk != RiskRead {
			continue
		}
		if _, isSub := SubagentToolNames[t.Name]; isSub {
			continue
		}
		if !inheritSecrets && slices.Contains(ToolCapabilities(t), CapMCPCall) {
			continue
		}
		if inheritSkills && t.Name == "read_skill" {
			continue
		}
		out = append(out, t)
	}
	return out
}
