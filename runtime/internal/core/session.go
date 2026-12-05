package core

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/mzyas/albiagent/runtime/internal/fsutil"
	"github.com/mzyas/albiagent/runtime/internal/types"
)

const (
	maxEventLog    = 5000
	maxToolOutput  = 30000
	defaultMaxStep = 30
)

var previewWSRe = regexp.MustCompile(`\s+`)

// SessionOptions configures NewSession.
type SessionOptions struct {
	Providers          types.ProviderLookup
	Provider           string
	Model              string
	Tools              []*Tool
	Packs              []*CapabilityPack
	Cwd                string
	System             string
	Instructions       []InstructionFile
	AutoApprove        []Risk
	Policy             ApprovalPolicy
	Hooks              []SessionHooks
	TransformContext   []ContextTransform
	ConvertToLlm       ConvertToLlm
	AutoCompact        *AutoCompactOptions
	Artifacts          types.ArtifactStore
	ArtifactThreshold  int
	Resources          map[string]any
	Skills             []SkillEntry
	Secrets            types.SecretResolver
	MaxSteps           int
	SubagentDepth      int
	MaxSubagentDepth   *int
	MaxConcurrentTasks int
	History            []types.Message
	Tree               *types.SessionTreeState
}

// Session is the provider-neutral headless Agent microkernel.
type Session struct {
	mu sync.Mutex

	history           []types.Message
	nodes             map[string]*types.HistoryNode
	nodeOrder         []string
	headID            *string
	log               []LoggedEvent
	seq               int64
	running           bool
	turnCancel        context.CancelFunc
	idleCh            chan struct{}
	live              *liveBuffer
	liveTools         map[string]types.LiveToolState
	liveToolOrder     []string
	steerQueue        []types.QueuedInput
	followUpQueue     []types.QueuedInput
	queueSeq          int64
	pending           map[string]chan ApprovalResponse
	pendingEvents     map[string]KernelEvent
	pendingOrder      []string
	rememberedApprove map[string]struct{}

	eventListeners   map[int]func(LoggedEvent)
	messageListeners map[int]func(types.Message)
	historyListeners map[int]func(types.HistoryEvent)
	nextSubID        int

	toolRegistry      *ToolRegistry
	policy            ApprovalPolicy
	hooks             []SessionHooks
	contextTransforms []ContextTransform
	convertToLlm      ConvertToLlm
	autoCompact       *AutoCompactOptions
	artifacts         types.ArtifactStore
	artifactThreshold int
	lastContextTokens int
	baseResources     map[string]any
	secrets           types.SecretResolver
	taskManager       *TaskManager
	subagentDepth     int
	maxSubagentDepth  int
	disposed          bool
	maxSteps          int
	baseSystem        string
	rawInstructions   []InstructionFile
	instructions      []types.InstructionInfo
	rawSkills         []SkillEntry
	skills            []types.SkillInfo

	registry    types.ProviderLookup
	provider    types.Provider
	model       string
	modelPinned bool
	cwd         string
}

// NewSession constructs and initializes a Session, optionally restoring history/tree without emitting HistoryEvents.
func NewSession(opts SessionOptions) (*Session, error) {
	if opts.Policy != nil && opts.AutoApprove != nil {
		return nil, errors.New("Pass either policy or autoApprove, not both.")
	}
	if opts.Providers == nil {
		return nil, errors.New("Providers registry is required.")
	}
	prov, err := opts.Providers.Get(opts.Provider)
	if err != nil {
		return nil, err
	}
	model := opts.Model
	modelPinned := opts.Model != ""
	if model == "" {
		model = prov.DefaultModel()
	}

	toolReg, err := NewToolRegistry(opts.Tools, opts.Packs)
	if err != nil {
		return nil, err
	}

	policy := opts.Policy
	if policy == nil {
		auto := opts.AutoApprove
		if auto == nil {
			auto = []Risk{RiskRead}
		}
		policy = CreateRiskPolicy(auto...)
	}

	convertFn := opts.ConvertToLlm
	if convertFn == nil {
		convertFn = DefaultConvertToLlm
	}

	artThresh := opts.ArtifactThreshold
	if artThresh <= 0 {
		artThresh = maxToolOutput
	}
	maxSteps := opts.MaxSteps
	if maxSteps <= 0 {
		maxSteps = defaultMaxStep
	}
	maxSubagentDepth := DefaultMaxSubagentDepth
	if opts.MaxSubagentDepth != nil {
		maxSubagentDepth = *opts.MaxSubagentDepth
	}

	instInfos := make([]types.InstructionInfo, len(opts.Instructions))
	rawInst := make([]InstructionFile, len(opts.Instructions))
	for i, f := range opts.Instructions {
		rawInst[i] = f
		instInfos[i] = f.Info()
	}

	rawSkills := make([]SkillEntry, len(opts.Skills))
	copy(rawSkills, opts.Skills)
	skills := make([]types.SkillInfo, len(rawSkills))
	for i, sk := range rawSkills {
		skills[i] = sk.SkillInfo
	}
	if len(rawSkills) > 0 && !toolReg.Has("read_skill") && !slices.Contains(toolReg.PackIDs(), "skills") {
		if err := toolReg.Mount(CreateSkillsPack(rawSkills)); err != nil {
			return nil, err
		}
	}

	baseSystem := opts.System
	if baseSystem == "" {
		if opts.Cwd != "" {
			baseSystem = fmt.Sprintf(
				"You are Albiagent, a careful coding agent working in %s (platform: %s). Use the provided tools to inspect and change files. Be concise.",
				opts.Cwd, runtime.GOOS,
			)
		} else {
			baseSystem = fmt.Sprintf(
				"You are Albiagent, a careful general-purpose agent (platform: %s). Use the provided tools when helpful. Be concise.",
				runtime.GOOS,
			)
		}
	}

	s := &Session{
		nodes:             make(map[string]*types.HistoryNode),
		liveTools:         make(map[string]types.LiveToolState),
		pending:           make(map[string]chan ApprovalResponse),
		pendingEvents:     make(map[string]KernelEvent),
		rememberedApprove: make(map[string]struct{}),
		eventListeners:    make(map[int]func(LoggedEvent)),
		messageListeners:  make(map[int]func(types.Message)),
		historyListeners:  make(map[int]func(types.HistoryEvent)),
		toolRegistry:      toolReg,
		policy:            policy,
		hooks:             append([]SessionHooks(nil), opts.Hooks...),
		contextTransforms: append([]ContextTransform(nil), opts.TransformContext...),
		convertToLlm:      convertFn,
		autoCompact:       opts.AutoCompact,
		artifacts:         opts.Artifacts,
		artifactThreshold: artThresh,
		baseResources:     maps.Clone(opts.Resources),
		secrets:           opts.Secrets,
		maxSteps:          maxSteps,
		subagentDepth:     opts.SubagentDepth,
		maxSubagentDepth:  maxSubagentDepth,
		baseSystem:        baseSystem,
		rawInstructions:   rawInst,
		instructions:      instInfos,
		rawSkills:         rawSkills,
		skills:            skills,
		registry:          opts.Providers,
		provider:          prov,
		model:             model,
		modelPinned:       modelPinned,
		cwd:               opts.Cwd,
	}

	s.taskManager = NewTaskManager(TaskManagerOptions{
		MaxConcurrent: opts.MaxConcurrentTasks,
		Callbacks: TaskManagerCallbacks{
			OnStart: func(task types.BackgroundTaskState) {
				cp := task
				s.emit(KernelEvent{Type: EventTaskStart, Task: &cp})
			},
			OnUpdate: func(id string, progress *string, text string) {
				s.emit(KernelEvent{
					Type:            EventTaskUpdate,
					ID:              id,
					TaskProgressStr: progress,
					Text:            text,
				})
			},
			OnEnd: func(task types.BackgroundTaskState) {
				cp := task
				s.emit(KernelEvent{Type: EventTaskEnd, Task: &cp})
			},
			OnDeliver: func(mode types.TaskDeliveryMode, message string) {
				s.mu.Lock()
				disposed := s.disposed
				s.mu.Unlock()
				if disposed {
					return
				}
				if mode == types.TaskDeliverSteer {
					_, _ = s.Steer(message)
				} else {
					_, _ = s.FollowUp(message)
				}
			},
			OffloadOutput: func(ctx context.Context, label, text string) (string, error) {
				if s.artifacts == nil {
					return text, nil
				}
				meta, err := s.artifacts.Put(ctx, types.ArtifactPutInput{
					Data:     []byte(text),
					MimeType: "text/plain",
					Summary:  "Task output: " + label,
				})
				if err != nil {
					return "", err
				}
				preview := sliceRunes(text, 4000)
				return fmt.Sprintf(
					"%s\n…[task output offloaded to artifact %s (%d bytes); use read_artifact(id=%q, offset=0) to inspect]",
					preview, meta.ID, meta.Bytes, meta.ID,
				), nil
			},
		},
	})

	if opts.Tree != nil {
		for _, node := range opts.Tree.Nodes {
			cp := node
			s.nodes[cp.ID] = &cp
			s.nodeOrder = append(s.nodeOrder, cp.ID)
		}
		if opts.Tree.HeadID != nil {
			h := *opts.Tree.HeadID
			s.headID = &h
		}
		_, msgs := types.ReconstructBranchHistory(s.nodes, s.headID)
		s.history = append(s.history, msgs...)
	} else if len(opts.History) > 0 {
		var prevID *string
		baseAt := time.Now().UnixMilli()
		for _, raw := range opts.History {
			cp := raw
			id := cp.ID
			if id == "" {
				id = newHistoryID()
			}
			at := baseAt
			if cp.Meta != nil && cp.Meta.At != 0 {
				at = cp.Meta.At
			}
			var parentCopy *string
			if prevID != nil {
				p := *prevID
				parentCopy = &p
			}
			node := &types.HistoryNode{
				ID:          id,
				ParentID:    parentCopy,
				At:          at,
				Message:     cp,
				ResetBranch: cp.Kind == "compaction",
			}
			s.nodes[id] = node
			s.nodeOrder = append(s.nodeOrder, id)
			s.history = append(s.history, cp)
			pNext := id
			prevID = &pNext
		}
		s.headID = prevID
	}

	if len(s.history) > 0 {
		rebuilt := EventsFromHistory(s.history, func(name string) Risk {
			if t, ok := s.toolRegistry.Get(name); ok {
				return t.Risk
			}
			return RiskUnknown
		})
		for _, ev := range rebuilt {
			s.appendEventLocked(ev)
		}
	}

	return s, nil
}

func (s *Session) ProviderID() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.provider.ID()
}

func (s *Session) Model() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.model
}

func (s *Session) Cwd() string {
	return s.cwd
}

func (s *Session) Status() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.running {
		return "running"
	}
	return "idle"
}

func (s *Session) History() []types.Message {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]types.Message, len(s.history))
	copy(out, s.history)
	return out
}

func (s *Session) Tools() []*Tool {
	return s.toolRegistry.List()
}

func (s *Session) Packs() []string {
	return s.toolRegistry.PackIDs()
}

func (s *Session) PendingApprovals() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.pendingEvents)
}

func (s *Session) CanRetry() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.canRetryLocked()
}

func (s *Session) canRetryLocked() bool {
	if s.running || len(s.history) == 0 {
		return false
	}
	last := s.history[len(s.history)-1]
	return last.Role == "user" && last.Kind != "compaction" && last.Kind != "notice"
}

func (s *Session) On(listener func(LoggedEvent)) func() {
	s.mu.Lock()
	id := s.nextSubID
	s.nextSubID++
	s.eventListeners[id] = listener
	s.mu.Unlock()
	return func() {
		s.mu.Lock()
		delete(s.eventListeners, id)
		s.mu.Unlock()
	}
}

func (s *Session) OnMessage(listener func(types.Message)) func() {
	s.mu.Lock()
	id := s.nextSubID
	s.nextSubID++
	s.messageListeners[id] = listener
	s.mu.Unlock()
	return func() {
		s.mu.Lock()
		delete(s.messageListeners, id)
		s.mu.Unlock()
	}
}

func (s *Session) OnHistoryEvent(listener func(types.HistoryEvent)) func() {
	s.mu.Lock()
	id := s.nextSubID
	s.nextSubID++
	s.historyListeners[id] = listener
	s.mu.Unlock()
	return func() {
		s.mu.Lock()
		delete(s.historyListeners, id)
		s.mu.Unlock()
	}
}

func (s *Session) Queues() QueuesSnapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.queuesLocked()
}

func (s *Session) queuesLocked() QueuesSnapshot {
	steer := make([]types.QueuedInput, len(s.steerQueue))
	copy(steer, s.steerQueue)
	follow := make([]types.QueuedInput, len(s.followUpQueue))
	copy(follow, s.followUpQueue)
	return QueuesSnapshot{Steer: steer, FollowUp: follow}
}

func (s *Session) Checkpoints() []types.CheckpointInfo {
	s.mu.Lock()
	defer s.mu.Unlock()
	activeNodes, _ := types.ReconstructBranchHistory(s.nodes, s.headID)
	activeSet := make(map[string]struct{}, len(activeNodes))
	for _, n := range activeNodes {
		activeSet[n.ID] = struct{}{}
	}
	out := make([]types.CheckpointInfo, 0, len(s.nodeOrder))
	for _, id := range s.nodeOrder {
		n := s.nodes[id]
		if n == nil {
			continue
		}
		kind := n.Message.Kind
		if kind == "" {
			kind = "message"
		}
		_, isActive := activeSet[id]
		out = append(out, types.CheckpointInfo{
			ID:       n.ID,
			ParentID: n.ParentID,
			At:       n.At,
			Role:     n.Message.Role,
			Kind:     kind,
			Preview:  messagePreview(n.Message),
			Active:   isActive,
		})
	}
	return out
}

func (s *Session) TreeState() types.SessionTreeState {
	s.mu.Lock()
	defer s.mu.Unlock()
	var headCopy *string
	if s.headID != nil {
		h := *s.headID
		headCopy = &h
	}
	nodes := make([]types.HistoryNode, 0, len(s.nodeOrder))
	for _, id := range s.nodeOrder {
		if n := s.nodes[id]; n != nil {
			nodes = append(nodes, *n)
		}
	}
	return types.SessionTreeState{HeadID: headCopy, Nodes: nodes}
}

func (s *Session) Snapshot() Snapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.snapshotLocked()
}

// SnapshotAndSubscribe atomically captures the current Session snapshot and subscribes listener
// under one lock so SSE clients neither miss nor duplicate events across attach.
func (s *Session) SnapshotAndSubscribe(listener func(LoggedEvent)) (Snapshot, func()) {
	s.mu.Lock()
	snap := s.snapshotLocked()
	id := s.nextSubID
	s.nextSubID++
	s.eventListeners[id] = listener
	s.mu.Unlock()
	return snap, func() {
		s.mu.Lock()
		delete(s.eventListeners, id)
		s.mu.Unlock()
	}
}

func (s *Session) snapshotLocked() Snapshot {
	logCopy := make([]LoggedEvent, len(s.log))
	copy(logCopy, s.log)

	var liveCopy *LiveDraft
	if s.live != nil {
		liveCopy = s.live.draft()
	}

	liveTools := make([]types.LiveToolState, 0, len(s.liveToolOrder))
	for _, id := range s.liveToolOrder {
		if lt, ok := s.liveTools[id]; ok {
			liveTools = append(liveTools, lt)
		}
	}

	pending := make([]KernelEvent, 0, len(s.pendingOrder))
	for _, id := range s.pendingOrder {
		if ev, ok := s.pendingEvents[id]; ok {
			pending = append(pending, ev)
		}
	}

	q := s.queuesLocked()
	status := "idle"
	if s.running {
		status = "running"
	}

	return Snapshot{
		Log:          logCopy,
		Live:         liveCopy,
		LiveTools:    liveTools,
		Queues:       &q,
		Tasks:        s.taskManager.List(),
		Status:       status,
		Provider:     s.provider.ID(),
		Model:        s.model,
		Providers:    s.registry.IDs(),
		Pending:      pending,
		Cwd:          s.cwd,
		Instructions: append([]types.InstructionInfo(nil), s.instructions...),
		Skills:       append([]types.SkillInfo(nil), s.skills...),
		CanRetry:     s.canRetryLocked(),
	}
}

func (s *Session) SetTools(tools []*Tool) error {
	s.mu.Lock()
	running := s.running
	s.mu.Unlock()
	if running {
		return errors.New("Cannot change tools while a turn is running")
	}
	return s.toolRegistry.ReplaceStandalone(tools)
}

func (s *Session) MountPack(pack *CapabilityPack) error {
	s.mu.Lock()
	running := s.running
	s.mu.Unlock()
	if running {
		return errors.New("Cannot mount a capability pack while a turn is running")
	}
	return s.toolRegistry.Mount(pack)
}

func (s *Session) UnmountPack(ctx context.Context, packID string) (bool, error) {
	s.mu.Lock()
	running := s.running
	s.mu.Unlock()
	if running {
		return false, errors.New("Cannot unmount a capability pack while a turn is running")
	}
	return s.toolRegistry.Unmount(ctx, packID)
}

func (s *Session) ClearRememberedApprovals() {
	s.mu.Lock()
	s.rememberedApprove = make(map[string]struct{})
	s.mu.Unlock()
}

func (s *Session) SwitchProvider(id string, model ...string) error {
	s.mu.Lock()
	if s.disposed {
		s.mu.Unlock()
		return errors.New("Session has been disposed.")
	}
	if s.running {
		s.mu.Unlock()
		return errors.New("Cannot switch provider while a turn is running")
	}
	s.mu.Unlock()

	prov, err := s.registry.Get(id)
	if err != nil {
		return err
	}
	chosenModel := prov.DefaultModel()
	pinned := false
	if len(model) > 0 && model[0] != "" {
		chosenModel = model[0]
		pinned = true
	}

	s.mu.Lock()
	s.provider = prov
	s.model = chosenModel
	s.modelPinned = pinned
	s.mu.Unlock()

	s.emit(KernelEvent{Type: EventProviderChanged, Provider: prov.ID(), Model: chosenModel})
	return nil
}

func (s *Session) RefreshProvider() error {
	s.mu.Lock()
	if s.disposed {
		s.mu.Unlock()
		return errors.New("Session has been disposed.")
	}
	if s.running {
		s.mu.Unlock()
		return errors.New("Cannot refresh provider while a turn is running")
	}
	provID := s.provider.ID()
	before := s.model
	pinned := s.modelPinned
	s.mu.Unlock()

	prov, err := s.registry.Get(provID)
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.provider = prov
	if !pinned {
		s.model = prov.DefaultModel()
	}
	after := s.model
	s.mu.Unlock()

	if after != before {
		s.emit(KernelEvent{Type: EventProviderChanged, Provider: prov.ID(), Model: after})
	}
	return nil
}

func (s *Session) Approve(id string, resp ApprovalResponse) {
	s.mu.Lock()
	ch, ok := s.pending[id]
	s.mu.Unlock()
	if ok {
		select {
		case ch <- resp:
		default:
		}
	}
}

func (s *Session) Abort() {
	s.mu.Lock()
	queueCleared := len(s.steerQueue) > 0 || len(s.followUpQueue) > 0
	if queueCleared {
		s.steerQueue = nil
		s.followUpQueue = nil
	}
	q := s.queuesLocked()
	cancel := s.turnCancel
	s.mu.Unlock()

	if queueCleared {
		s.emit(KernelEvent{Type: EventQueueChanged, Steer: q.Steer, FollowUp: q.FollowUp})
	}
	if cancel != nil {
		cancel()
	}
}

func (s *Session) WaitForIdle(ctx context.Context) error {
	s.mu.Lock()
	if !s.running {
		s.mu.Unlock()
		return nil
	}
	ch := s.idleCh
	s.mu.Unlock()

	select {
	case <-ch:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *Session) Skills() []types.SkillInfo {
	return append([]types.SkillInfo(nil), s.skills...)
}

func (s *Session) Tasks() []types.BackgroundTaskState {
	return s.taskManager.List()
}

func (s *Session) GetTask(id string) (types.BackgroundTaskState, bool) {
	return s.taskManager.Get(id)
}

func (s *Session) StartBackgroundTask(spec BackgroundTaskSpec) (types.BackgroundTaskState, error) {
	return s.taskManager.Start(spec)
}

// SpawnSubagent launches an isolated background subagent under non-interactive child policy.
func (s *Session) SpawnSubagent(opts SubagentOptions) (types.BackgroundTaskState, error) {
	s.mu.Lock()
	if s.disposed {
		s.mu.Unlock()
		return types.BackgroundTaskState{}, errors.New("Session has been disposed.")
	}
	if s.subagentDepth >= s.maxSubagentDepth {
		maxD := s.maxSubagentDepth
		s.mu.Unlock()
		return types.BackgroundTaskState{}, fmt.Errorf("Maximum subagent recursion depth (%d) reached.", maxD)
	}
	curProviderID := s.provider.ID()
	curModel := s.model
	maxDepth := s.maxSubagentDepth
	childDepth := s.subagentDepth + 1
	maxSteps := s.maxSteps
	cwd := s.cwd
	policy := s.policy
	artifacts := s.artifacts
	secrets := s.secrets
	rawInstructions := append([]InstructionFile(nil), s.rawInstructions...)
	rawSkills := append([]SkillEntry(nil), s.rawSkills...)
	registry := s.registry
	toolRegistry := s.toolRegistry
	s.mu.Unlock()

	providerID := opts.Provider
	if providerID == "" {
		providerID = curProviderID
	}
	resolvedProv, err := registry.Get(providerID)
	if err != nil {
		return types.BackgroundTaskState{}, err
	}
	model := opts.Model
	if model == "" {
		if providerID == curProviderID {
			model = curModel
		} else {
			model = resolvedProv.DefaultModel()
		}
	}

	inheritSkills := opts.Tools == nil && len(rawSkills) > 0
	var childTools []*Tool
	if opts.Tools != nil {
		childTools = append([]*Tool(nil), opts.Tools...)
	} else {
		childTools = filterAutoSubagentTools(toolRegistry.List(), opts.InheritSecrets, inheritSkills)
	}

	childPolicy := CreateNonInteractiveChildPolicy(policy)
	childSystem := opts.System
	if childSystem == "" {
		if cwd != "" {
			childSystem = fmt.Sprintf(
				"You are an isolated Albiagent subagent handling %q in %s (platform: %s). Be thorough, accurate, and return a clear final answer.",
				opts.Label, cwd, runtime.GOOS,
			)
		} else {
			childSystem = fmt.Sprintf(
				"You are an isolated Albiagent subagent handling %q (platform: %s). Be thorough, accurate, and return a clear final answer.",
				opts.Label, runtime.GOOS,
			)
		}
	}

	childMaxSteps := DefaultSubagentMaxSteps
	if opts.MaxSteps > 0 {
		childMaxSteps = opts.MaxSteps
	}
	if childMaxSteps > maxSteps {
		childMaxSteps = maxSteps
	}

	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = DefaultTaskTimeout
	}
	deliver := opts.Deliver
	if deliver == "" {
		deliver = types.TaskDeliverFollowUp
	}

	var childSecrets types.SecretResolver
	if opts.InheritSecrets {
		childSecrets = secrets
	}
	var childSkills []SkillEntry
	if inheritSkills {
		childSkills = rawSkills
	}

	return s.taskManager.Start(BackgroundTaskSpec{
		Kind:     types.TaskKindSubagent,
		Label:    opts.Label,
		Deliver:  deliver,
		Timeout:  timeout,
		Provider: providerID,
		Model:    model,
		Run: func(ctx context.Context, rctx BackgroundTaskRunContext) (string, error) {
			if ctx.Err() != nil {
				return "", errors.New("Cancelled.")
			}
			child, err := NewSession(SessionOptions{
				Providers:        registry,
				Provider:         providerID,
				Model:            model,
				Tools:            childTools,
				Cwd:              cwd,
				System:           childSystem,
				Instructions:     rawInstructions,
				Skills:           childSkills,
				Policy:           childPolicy,
				Artifacts:        artifacts,
				Secrets:          childSecrets,
				MaxSteps:         childMaxSteps,
				SubagentDepth:    childDepth,
				MaxSubagentDepth: &maxDepth,
			})
			if err != nil {
				return "", err
			}
			defer func() {
				_ = child.Dispose(context.Background())
			}()

			var errMu sync.Mutex
			var lastErr string
			var tail string // the end of what the child has streamed
			var cut bool
			off := child.On(func(ev LoggedEvent) {
				switch ev.Type {
				case EventToolCall:
					rctx.ReportProgress(fmt.Sprintf("Running %s…", ev.Name))
				case EventTextDelta:
					errMu.Lock()
					var dropped bool
					tail, dropped = LastRunes(tail+ev.Text, 240)
					cut = cut || dropped
					snippet := tail
					if cut {
						snippet = "…" + tail
					}
					errMu.Unlock()
					rctx.ReportProgress(snippet, ev.Text)
				case EventError:
					errMu.Lock()
					lastErr = ev.Message
					errMu.Unlock()
				}
			})
			defer off()

			_ = child.Send(ctx, opts.Prompt)

			if ctx.Err() != nil {
				return "", errors.New("Aborted.")
			}

			errMu.Lock()
			recordedErr := lastErr
			errMu.Unlock()

			hist := child.History()
			var lastAssistant *types.Message
			for i := len(hist) - 1; i >= 0; i-- {
				if hist[i].Role == "assistant" {
					msg := hist[i]
					lastAssistant = &msg
					break
				}
			}
			if lastAssistant == nil && recordedErr != "" {
				return "", errors.New(recordedErr)
			}
			var answerBuf strings.Builder
			if lastAssistant != nil {
				for _, p := range lastAssistant.Content {
					if p.Type == "text" && p.Text != "" {
						answerBuf.WriteString(p.Text)
					}
				}
			}
			answer := strings.TrimSpace(answerBuf.String())
			if answer == "" && recordedErr != "" {
				return "", errors.New(recordedErr)
			}
			if answer == "" {
				return "(Subagent completed with no text output.)", nil
			}
			return answer, nil
		},
	})
}

func (s *Session) CancelTask(id string) bool {
	return s.taskManager.Cancel(id)
}

func (s *Session) CancelAllTasks() int {
	return s.taskManager.CancelAll()
}

func (s *Session) WaitForTask(ctx context.Context, id string) (types.BackgroundTaskState, bool, error) {
	return s.taskManager.WaitFor(ctx, id)
}

func (s *Session) WaitForTasks(ctx context.Context) error {
	return s.taskManager.WaitForAll(ctx)
}

type sessionTaskHost struct {
	s *Session
}

func (h sessionTaskHost) SpawnSubagent(req SubagentRequest) (types.BackgroundTaskState, error) {
	return h.s.SpawnSubagent(SubagentOptions{SubagentRequest: req})
}

func (h sessionTaskHost) Tasks() []types.BackgroundTaskState {
	return h.s.Tasks()
}

func (h sessionTaskHost) GetTask(id string) (types.BackgroundTaskState, bool) {
	return h.s.GetTask(id)
}

func (h sessionTaskHost) CancelTask(id string) bool {
	return h.s.CancelTask(id)
}

func (s *Session) taskHost() TaskHost {
	return sessionTaskHost{s: s}
}

func (s *Session) Dispose(ctx context.Context) error {
	s.mu.Lock()
	s.disposed = true
	running := s.running
	ch := s.idleCh
	s.mu.Unlock()

	s.Abort()
	if running && ch != nil {
		timer := time.NewTimer(2 * time.Second)
		select {
		case <-ch:
			timer.Stop()
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
		}
	}
	_ = s.taskManager.Dispose(ctx)
	for _, packID := range s.toolRegistry.PackIDs() {
		_, _ = s.toolRegistry.Unmount(ctx, packID)
	}
	return nil
}

func (s *Session) Steer(text string) (types.QueuedInput, error) {
	s.mu.Lock()
	if s.disposed {
		s.mu.Unlock()
		return types.QueuedInput{}, errors.New("Session has been disposed.")
	}
	s.queueSeq++
	item := types.QueuedInput{
		ID:   fmt.Sprintf("q_%d", s.queueSeq),
		Kind: types.QueueSteer,
		Text: text,
		At:   time.Now().UnixMilli(),
	}
	s.steerQueue = append(s.steerQueue, item)
	q := s.queuesLocked()
	var turnCtx context.Context
	var cancel context.CancelFunc
	if !s.running {
		turnCtx, cancel = context.WithCancel(context.Background())
		s.running = true
		s.turnCancel = cancel
		s.idleCh = make(chan struct{})
	}
	s.mu.Unlock()

	s.emit(KernelEvent{Type: EventQueueChanged, Steer: q.Steer, FollowUp: q.FollowUp})
	if turnCtx != nil {
		go s.runLoopStarted(turnCtx, cancel, loopEntry{kind: "drain"})
	}
	return item, nil
}

func (s *Session) FollowUp(text string) (types.QueuedInput, error) {
	s.mu.Lock()
	if s.disposed {
		s.mu.Unlock()
		return types.QueuedInput{}, errors.New("Session has been disposed.")
	}
	s.queueSeq++
	item := types.QueuedInput{
		ID:   fmt.Sprintf("q_%d", s.queueSeq),
		Kind: types.QueueFollowUp,
		Text: text,
		At:   time.Now().UnixMilli(),
	}
	s.followUpQueue = append(s.followUpQueue, item)
	q := s.queuesLocked()
	var turnCtx context.Context
	var cancel context.CancelFunc
	if !s.running {
		turnCtx, cancel = context.WithCancel(context.Background())
		s.running = true
		s.turnCancel = cancel
		s.idleCh = make(chan struct{})
	}
	s.mu.Unlock()

	s.emit(KernelEvent{Type: EventQueueChanged, Steer: q.Steer, FollowUp: q.FollowUp})
	if turnCtx != nil {
		go s.runLoopStarted(turnCtx, cancel, loopEntry{kind: "drain"})
	}
	return item, nil
}

func (s *Session) CancelQueued(id string) bool {
	s.mu.Lock()
	removed := false
	for i, q := range s.steerQueue {
		if q.ID == id {
			s.steerQueue = append(s.steerQueue[:i], s.steerQueue[i+1:]...)
			removed = true
			break
		}
	}
	if !removed {
		for i, q := range s.followUpQueue {
			if q.ID == id {
				s.followUpQueue = append(s.followUpQueue[:i], s.followUpQueue[i+1:]...)
				removed = true
				break
			}
		}
	}
	q := s.queuesLocked()
	s.mu.Unlock()
	if removed {
		s.emit(KernelEvent{Type: EventQueueChanged, Steer: q.Steer, FollowUp: q.FollowUp})
	}
	return removed
}

func (s *Session) Clear() error {
	s.mu.Lock()
	if s.disposed {
		s.mu.Unlock()
		return errors.New("Session has been disposed.")
	}
	if s.running {
		s.mu.Unlock()
		return errors.New("Cannot clear while a turn is running")
	}
	prevHead := s.headID
	at := time.Now().UnixMilli()
	id := newHistoryID()
	s.headID = nil
	s.history = nil
	s.lastContextTokens = 0
	s.mu.Unlock()

	s.notifyHistory(types.HistoryEvent{
		Type:     types.HistoryEventClear,
		ID:       id,
		ParentID: prevHead,
		At:       at,
	})
	s.rebuildLogAndReset("cleared", "Conversation cleared. External side effects from earlier turns are not undone.")
	return nil
}

func (s *Session) Branch(targetID *string) error {
	s.mu.Lock()
	if s.disposed {
		s.mu.Unlock()
		return errors.New("Session has been disposed.")
	}
	if s.running {
		s.mu.Unlock()
		return errors.New("Cannot branch while a turn is running")
	}
	if targetID != nil {
		if _, ok := s.nodes[*targetID]; !ok {
			s.mu.Unlock()
			return fmt.Errorf("Unknown checkpoint: %s", *targetID)
		}
	}
	at := time.Now().UnixMilli()
	if targetID == nil {
		s.headID = nil
	} else {
		h := *targetID
		s.headID = &h
	}
	_, msgs := types.ReconstructBranchHistory(s.nodes, s.headID)
	s.history = msgs
	s.lastContextTokens = 0
	s.mu.Unlock()

	s.notifyHistory(types.HistoryEvent{
		Type:     types.HistoryEventBranch,
		TargetID: targetID,
		At:       at,
	})
	notice := "Branched to earlier checkpoint. External side effects from earlier turns are not undone."
	if targetID == nil {
		notice = "Branched to empty root. External side effects from earlier turns are not undone."
	}
	s.rebuildLogAndReset("branched", notice)
	return nil
}

func (s *Session) Compact(ctx context.Context, opts CompactOptions) (CompactResult, error) {
	s.mu.Lock()
	if s.disposed {
		s.mu.Unlock()
		return CompactResult{}, errors.New("Session has been disposed.")
	}
	if s.running {
		s.mu.Unlock()
		return CompactResult{}, errors.New("Cannot compact while a turn is running")
	}
	turnCtx, cancel := context.WithCancel(ctx)
	s.running = true
	s.turnCancel = cancel
	s.idleCh = make(chan struct{})
	s.mu.Unlock()

	s.emit(KernelEvent{Type: EventStatus, State: "running"})
	defer func() {
		cancel()
		s.mu.Lock()
		s.running = false
		s.turnCancel = nil
		ch := s.idleCh
		canRetry := s.canRetryLocked()
		s.mu.Unlock()
		s.emit(KernelEvent{Type: EventStatus, State: "idle", CanRetry: &canRetry})
		if ch != nil {
			close(ch)
		}
	}()

	return s.compactInternal(turnCtx, opts)
}

func (s *Session) Send(ctx context.Context, text string) error {
	s.mu.Lock()
	if s.disposed {
		s.mu.Unlock()
		return errors.New("Session has been disposed.")
	}
	s.mu.Unlock()
	s.runLoop(ctx, loopEntry{kind: "send", text: text})
	return nil
}

func (s *Session) Retry(ctx context.Context) error {
	s.mu.Lock()
	if s.disposed {
		s.mu.Unlock()
		return errors.New("Session has been disposed.")
	}
	if !s.running && !s.canRetryLocked() {
		s.mu.Unlock()
		s.emit(KernelEvent{Type: EventError, Message: "There is nothing to retry"})
		return nil
	}
	s.mu.Unlock()
	s.runLoop(ctx, loopEntry{kind: "retry"})
	return nil
}

type loopEntry struct {
	kind string // "send" | "retry" | "drain"
	text string
}

func (s *Session) runLoop(ctx context.Context, entry loopEntry) {
	s.mu.Lock()
	if s.running {
		s.mu.Unlock()
		s.emit(KernelEvent{Type: EventError, Message: "A turn is already running"})
		return
	}
	turnCtx, cancel := context.WithCancel(ctx)
	s.running = true
	s.turnCancel = cancel
	s.idleCh = make(chan struct{})
	s.mu.Unlock()

	s.runLoopStarted(turnCtx, cancel, entry)
}

func (s *Session) runLoopStarted(turnCtx context.Context, cancel context.CancelFunc, entry loopEntry) {
	s.emit(KernelEvent{Type: EventStatus, State: "running"})

	// Set once the session has been released because both queues ran empty.
	var ended *turnEnd
	defer func() {
		if ended == nil {
			// Aborted, failed or panicking: whatever is still queued stays queued.
			cancel()
			s.mu.Lock()
			ended = s.endTurnLocked()
			s.mu.Unlock()
		}
		s.announceTurnEnd(ended)
		cancel()
	}()

	first := true
	for turnCtx.Err() == nil {
		if first && entry.kind == "send" {
			s.commitUserText(entry.text)
		} else if !first || entry.kind == "drain" {
			if ended = s.dequeueNextUserTurn(); ended != nil {
				return
			}
		}
		first = false

		if err := s.runSteps(turnCtx); err != nil {
			if turnCtx.Err() != nil {
				s.emit(KernelEvent{Type: EventNotice, Text: "Aborted."})
			} else {
				s.emit(KernelEvent{Type: EventError, Message: err.Error()})
			}
			return
		}
	}
}

// turnEnd is what remains to be announced after a turn has released the session.
type turnEnd struct {
	pending  []chan ApprovalResponse
	idle     chan struct{}
	canRetry bool
}

func (s *Session) endTurnLocked() *turnEnd {
	s.live = nil
	s.liveTools = make(map[string]types.LiveToolState)
	s.liveToolOrder = nil
	end := &turnEnd{pending: make([]chan ApprovalResponse, 0, len(s.pending))}
	for _, ch := range s.pending {
		end.pending = append(end.pending, ch)
	}
	s.running = false
	s.turnCancel = nil
	end.idle = s.idleCh
	end.canRetry = s.canRetryLocked()
	return end
}

func (s *Session) announceTurnEnd(end *turnEnd) {
	for _, ch := range end.pending {
		select {
		case ch <- ApprovalResponse{Allow: false}:
		default:
		}
	}
	s.emit(KernelEvent{Type: EventStatus, State: "idle", CanRetry: &end.canRetry})
	if end.idle != nil {
		close(end.idle)
	}
}

func (s *Session) runSteps(ctx context.Context) error {
	autoCompactPaused := false
	for step := 0; step < s.maxSteps; step++ {
		if s.autoCompact != nil && !autoCompactPaused {
			s.mu.Lock()
			histSnap := append([]types.Message(nil), s.history...)
			lastTok := s.lastContextTokens
			s.mu.Unlock()

			check := ShouldAutoCompact(histSnap, lastTok, *s.autoCompact)
			if check.Trigger {
				beforeTokens := EstimateTokens(histSnap)
				compacted, err := s.compactInternal(ctx, CompactOptions{
					KeepRecent:   s.autoCompact.KeepRecent,
					Instructions: s.autoCompact.Instructions,
					Summarizer:   s.autoCompact.Summarizer,
				})
				if err != nil {
					return err
				}
				s.mu.Lock()
				afterTokens := EstimateTokens(s.history)
				s.mu.Unlock()
				if !compacted.Compacted || afterTokens >= beforeTokens {
					autoCompactPaused = true
				}
			}
		}

		s.mu.Lock()
		prov := s.provider
		model := s.model
		lastTok := s.lastContextTokens
		messages := append([]types.Message(nil), s.history...)
		s.mu.Unlock()

		system := s.buildSystemPrompt()
		tools := s.toolRegistry.Specs()

		for _, transform := range s.contextTransforms {
			nextMsgs, err := transform(ctx, messages, ContextTransformContext{
				Provider:          prov.ID(),
				Model:             model,
				Step:              step,
				Cwd:               s.cwd,
				LastContextTokens: lastTok,
			})
			if err != nil {
				return err
			}
			messages = nextMsgs
		}
		var err error
		messages, err = s.convertToLlm(messages)
		if err != nil {
			return err
		}

		for _, hook := range s.hooks {
			if hook.BeforeModelCall == nil {
				continue
			}
			res, err := hook.BeforeModelCall(ctx, BeforeModelCallContext{
				Provider: prov.ID(),
				Model:    model,
				Step:     step,
				System:   system,
				Messages: messages,
				Tools:    tools,
				Cwd:      s.cwd,
			})
			if err != nil {
				return err
			}
			if res != nil {
				if res.System != nil {
					system = *res.System
				}
				if res.Messages != nil {
					messages = append([]types.Message(nil), res.Messages...)
				}
				if res.Tools != nil {
					tools = append([]types.ToolSpec(nil), res.Tools...)
				}
			}
		}

		if ctx.Err() != nil {
			s.emit(KernelEvent{Type: EventNotice, Text: "Aborted."})
			return nil
		}

		s.mu.Lock()
		s.live = &liveBuffer{}
		s.mu.Unlock()

		res, turnErr := prov.RunTurn(ctx, types.TurnRequest{
			Model:    model,
			System:   system,
			Messages: messages,
			Tools:    tools,
		}, func(ev types.StreamEvent) {
			s.emitApplying(func() {
				if s.live == nil {
					return
				}
				if ev.Type == types.StreamTextDelta {
					s.live.text.WriteString(ev.Text)
				} else {
					s.live.reasoning.WriteString(ev.Text)
				}
			}, KernelEvent{
				Type: KernelEventType(ev.Type),
				Text: ev.Text,
			})
		})

		s.mu.Lock()
		s.live = nil
		s.mu.Unlock()
		if turnErr != nil {
			return turnErr
		}

		var textBuf strings.Builder
		var calls []types.ContentPart
		for _, p := range res.Message.Content {
			if p.Type == "text" {
				textBuf.WriteString(p.Text)
			} else if p.Type == "tool_call" {
				calls = append(calls, p)
			}
		}
		cacheRead := 0
		if res.Usage.CacheReadTokens != nil {
			cacheRead = *res.Usage.CacheReadTokens
		}
		s.mu.Lock()
		s.lastContextTokens = res.Usage.InputTokens + cacheRead
		s.mu.Unlock()

		s.emit(KernelEvent{
			Type:       EventAssistantEnd,
			Text:       textBuf.String(),
			StopReason: res.StopReason,
			Usage:      res.Usage,
			Provider:   prov.ID(),
			Model:      model,
		})

		if res.StopReason == types.StopReasonRefusal {
			s.emit(KernelEvent{Type: EventNotice, Text: "The model refused this request."})
			return nil
		}

		msg := res.Message
		msg.Meta = &types.MessageMeta{
			Provider:   prov.ID(),
			Model:      model,
			StopReason: res.StopReason,
			Usage:      res.Usage,
			At:         time.Now().UnixMilli(),
		}
		s.commit(msg)

		if len(calls) == 0 {
			if res.StopReason == types.StopReasonMaxTokens {
				s.emit(KernelEvent{Type: EventNotice, Text: "Output hit the token limit."})
			}
			if ctx.Err() == nil && s.hasPendingSteer() && step < s.maxSteps-1 {
				s.drainSteerQueue()
				continue
			}
			return nil
		}

		batches := s.groupToolBatches(calls)
		results := make([]types.ContentPart, 0, len(calls))
		stopTurn := false
		var notices []string

		for _, batch := range batches {
			if res.StopReason == types.StopReasonMaxTokens {
				for _, call := range batch {
					results = append(results, s.failTool(call.ID, call.Name, "Output was truncated at the token limit; retry with a smaller call."))
				}
				continue
			}
			if ctx.Err() != nil {
				for _, call := range batch {
					results = append(results, s.failTool(call.ID, call.Name, "Aborted by user."))
				}
				continue
			}
			if stopTurn {
				for _, call := range batch {
					results = append(results, s.failTool(call.ID, call.Name, "Skipped because the turn was stopped."))
				}
				continue
			}
			if s.hasPendingSteer() {
				for _, call := range batch {
					results = append(results, s.failTool(call.ID, call.Name, "Skipped due to user steering message."))
				}
				continue
			}

			outcomes := make([]callOutcome, len(batch))
			if len(batch) == 1 {
				outcomes[0] = s.runCall(ctx, batch[0])
			} else {
				var wg sync.WaitGroup
				for idx, call := range batch {
					wg.Add(1)
					go func(i int, c types.ContentPart) {
						defer wg.Done()
						outcomes[i] = s.runCall(ctx, c)
					}(idx, call)
				}
				wg.Wait()
			}
			for _, o := range outcomes {
				results = append(results, o.part)
				if o.stopTurn {
					stopTurn = true
				}
				if o.notice != "" {
					notices = append(notices, o.notice)
				}
			}
		}

		s.commit(types.Message{Role: "user", Content: results})
		if ctx.Err() != nil {
			s.emit(KernelEvent{Type: EventNotice, Text: "Aborted."})
			return nil
		}
		for _, n := range notices {
			s.emit(KernelEvent{Type: EventNotice, Text: n})
		}
		if stopTurn {
			return nil
		}
		if s.hasPendingSteer() && step < s.maxSteps-1 {
			s.drainSteerQueue()
			continue
		}
		if step == s.maxSteps-1 {
			s.emit(KernelEvent{Type: EventNotice, Text: fmt.Sprintf("Stopped after %d steps.", s.maxSteps)})
		}
	}
	return nil
}

type callOutcome struct {
	part     types.ContentPart
	stopTurn bool
	notice   string
}

func (s *Session) runCall(ctx context.Context, call types.ContentPart) callOutcome {
	tool, ok := s.toolRegistry.Get(call.Name)
	risk := RiskUnknown
	if ok {
		risk = tool.Risk
	}
	inRaw := call.Input
	if len(inRaw) == 0 {
		inRaw = json.RawMessage(`{}`)
	}
	s.emit(KernelEvent{
		Type:  EventToolCall,
		ID:    call.ID,
		Name:  call.Name,
		Input: inRaw,
		Risk:  risk,
	})
	if !ok {
		return callOutcome{part: s.failTool(call.ID, call.Name, "Unknown tool: "+call.Name)}
	}

	validated, err := ValidateToolInput(tool.InputSchema, inRaw)
	if err != nil {
		return callOutcome{part: s.failTool(call.ID, call.Name, "Invalid input: "+err.Error())}
	}

	caps := ToolCapabilities(tool)
	effectiveInput, reason, okBefore := s.runBeforeToolHooks(ctx, call.ID, tool, validated, caps)
	if !okBefore {
		return callOutcome{part: s.failTool(call.ID, call.Name, reason)}
	}

	allow, authReason := s.authorizeToolCall(ctx, call.ID, tool, effectiveInput, caps)
	if !allow {
		return callOutcome{part: s.failTool(call.ID, call.Name, authReason)}
	}

	execOut, execErr := s.executeToolCall(ctx, call.ID, tool, effectiveInput)
	finalOut, finalErr, stopTurn, notice := s.runAfterToolHooks(ctx, call.ID, tool, effectiveInput, caps, execOut, execErr)

	s.emit(KernelEvent{
		Type:    EventToolResult,
		ID:      call.ID,
		Name:    call.Name,
		Content: finalOut.Text,
		IsError: finalErr,
	})
	part := types.ContentPart{
		Type:    "tool_result",
		CallID:  call.ID,
		Content: finalOut.Text,
		Parts:   finalOut.Parts,
	}
	if finalErr {
		isErr := true
		part.IsError = &isErr
	}
	return callOutcome{part: part, stopTurn: stopTurn, notice: notice}
}

func (s *Session) runBeforeToolHooks(
	ctx context.Context,
	callID string,
	tool *Tool,
	initialInput map[string]any,
	caps []ToolCapability,
) (map[string]any, string, bool) {
	effective := initialInput
	for _, h := range s.hooks {
		if h.BeforeToolCall == nil {
			continue
		}
		res, err := h.BeforeToolCall(ctx, BeforeToolCallContext{
			CallID:       callID,
			Name:         tool.Name,
			Input:        effective,
			Risk:         tool.Risk,
			Capabilities: caps,
			Cwd:          s.cwd,
		})
		if err != nil {
			return nil, "Blocked by beforeToolCall hook: " + err.Error(), false
		}
		if res == nil {
			continue
		}
		if res.Block {
			reason := res.Reason
			if reason == "" {
				reason = "Blocked by beforeToolCall hook."
			}
			return nil, reason, false
		}
		if res.Input != nil {
			revalidated, err := ValidateToolInputMap(tool.InputSchema, res.Input)
			if err != nil {
				return nil, "Invalid hook input: " + err.Error(), false
			}
			effective = revalidated
		}
	}
	return effective, "", true
}

func (s *Session) authorizeToolCall(
	ctx context.Context,
	callID string,
	tool *Tool,
	input map[string]any,
	caps []ToolCapability,
) (bool, string) {
	dec, err := s.policy.Evaluate(ctx, PolicyRequest{
		Tool:         tool.Name,
		Input:        input,
		Risk:         tool.Risk,
		Capabilities: caps,
		Cwd:          s.cwd,
	})
	if err != nil {
		return false, "Approval policy error: " + err.Error()
	}
	if dec.Action == PolicyDeny {
		reason := dec.Reason
		if reason == "" {
			reason = "Denied by approval policy."
		}
		return false, reason
	}
	if dec.Action == PolicyAsk {
		scopeKey := dec.ScopeKey
		if scopeKey == "" {
			scopeKey = "tool:" + tool.Name
		}
		s.mu.Lock()
		_, remembered := s.rememberedApprove[scopeKey]
		s.mu.Unlock()
		if !remembered {
			resp := s.waitForApproval(ctx, callID, tool, input, caps, dec)
			if !resp.Allow {
				reason := resp.Reason
				if reason == "" {
					reason = "The user denied this tool call."
				}
				return false, reason
			}
			if resp.Remember == "session" {
				s.mu.Lock()
				s.rememberedApprove[scopeKey] = struct{}{}
				s.mu.Unlock()
			}
		}
	}
	return true, ""
}

func (s *Session) waitForApproval(
	ctx context.Context,
	callID string,
	tool *Tool,
	input map[string]any,
	caps []ToolCapability,
	dec PolicyDecision,
) ApprovalResponse {
	inBytes, _ := fsutil.MarshalJSONNoEscape(input)
	ev := KernelEvent{
		Type:         EventApprovalRequest,
		ID:           callID,
		Name:         tool.Name,
		Input:        inBytes,
		Risk:         tool.Risk,
		Capabilities: append([]ToolCapability(nil), caps...),
		Reason:       dec.Reason,
		ScopeKey:     dec.ScopeKey,
	}
	ch := make(chan ApprovalResponse, 1)

	s.mu.Lock()
	s.pending[callID] = ch
	s.pendingEvents[callID] = ev
	s.pendingOrder = append(s.pendingOrder, callID)
	s.mu.Unlock()

	s.emit(ev)

	var resp ApprovalResponse
	select {
	case resp = <-ch:
	case <-ctx.Done():
		resp = ApprovalResponse{Allow: false}
	}

	s.mu.Lock()
	delete(s.pending, callID)
	delete(s.pendingEvents, callID)
	for i, oid := range s.pendingOrder {
		if oid == callID {
			s.pendingOrder = append(s.pendingOrder[:i], s.pendingOrder[i+1:]...)
			break
		}
	}
	s.mu.Unlock()

	s.emit(KernelEvent{Type: EventApprovalResolved, ID: callID, Allow: resp.Allow})
	return resp
}

func (s *Session) executeToolCall(
	ctx context.Context,
	callID string,
	tool *Tool,
	input map[string]any,
) (types.ToolOutput, bool) {
	s.mu.Lock()
	s.liveTools[callID] = types.LiveToolState{ID: callID, Name: tool.Name, Text: ""}
	s.liveToolOrder = append(s.liveToolOrder, callID)
	s.mu.Unlock()

	var doneMu sync.Mutex
	toolDone := false
	tracker := newSecretTracker()

	defer func() {
		doneMu.Lock()
		toolDone = true
		doneMu.Unlock()
		tracker.Clear()
		s.mu.Lock()
		delete(s.liveTools, callID)
		for i, lid := range s.liveToolOrder {
			if lid == callID {
				s.liveToolOrder = append(s.liveToolOrder[:i], s.liveToolOrder[i+1:]...)
				break
			}
		}
		s.mu.Unlock()
	}()

	var scopedSecrets types.ScopedSecretResolver
	if s.secrets != nil && tool.SecretScope != "" {
		inner, err := s.secrets.ForScope(tool.SecretScope)
		if err != nil {
			return clipOutput(types.ToolOutput{Text: err.Error()}), true
		}
		scopedSecrets = TrackScopedSecrets(inner, tracker)
	}

	baseRes := maps.Clone(s.baseResources)
	if baseRes == nil {
		baseRes = make(map[string]any)
	}
	if s.artifacts != nil {
		baseRes["artifacts"] = s.artifacts
	}
	mergedRes := s.toolRegistry.Resources(baseRes)

	onUpdate := func(upd types.ToolUpdate) {
		doneMu.Lock()
		ignore := toolDone || ctx.Err() != nil
		doneMu.Unlock()
		if ignore {
			return
		}
		accessed := tracker.Snapshot()
		var safeText *string
		if upd.Text != nil {
			t := RedactSecrets(*upd.Text, accessed)
			safeText = &t
		}
		var safeStatus *string
		if upd.Status != nil {
			st := RedactSecrets(*upd.Status, accessed)
			safeStatus = &st
		}
		ev := KernelEvent{
			Type:     EventToolUpdate,
			ID:       callID,
			Name:     tool.Name,
			Status:   safeStatus,
			Progress: upd.Progress,
		}
		if safeText != nil {
			ev.Text = *safeText
		}
		s.emitApplying(func() {
			lt, ok := s.liveTools[callID]
			if !ok {
				return
			}
			if safeText != nil {
				lt.Text = clipLiveTail(lt.Text + *safeText)
			}
			if safeStatus != nil {
				lt.Status = *safeStatus
			}
			if upd.Progress != nil {
				lt.Progress = upd.Progress
			}
			s.liveTools[callID] = lt
		}, ev)
	}

	rawOut, runErr := tool.Run(ctx, input, ToolContext{
		Cwd:       s.cwd,
		OnUpdate:  onUpdate,
		Resources: mergedRes,
		Secrets:   scopedSecrets,
		Tasks:     s.taskHost(),
	})
	accessed := tracker.Snapshot()
	if runErr != nil {
		return clipOutput(types.ToolOutput{Text: RedactSecrets(runErr.Error(), accessed)}), true
	}

	redacted := redactToolOutput(rawOut, accessed)
	if s.artifacts != nil && len([]rune(redacted.Text)) > s.artifactThreshold {
		return s.offloadArtifact(ctx, tool.Name, redacted), false
	}
	return clipOutput(redacted), false
}

func (s *Session) offloadArtifact(ctx context.Context, toolName string, normalized types.ToolOutput) types.ToolOutput {
	full := normalized.Text
	charCount := len([]rune(full))
	summary := fmt.Sprintf("%s output (%d chars)", toolName, charCount)
	meta, err := s.artifacts.Put(ctx, types.ArtifactPutInput{
		Data:     []byte(full),
		MimeType: "text/plain",
		Summary:  summary,
	})
	if err != nil {
		return clipOutput(normalized)
	}
	previewLen := min(2000, max(80, s.artifactThreshold/2))
	preview := sliceRunes(full, previewLen)
	text := fmt.Sprintf(
		"%s\n…[output offloaded to artifact %s (%d bytes, %d chars); use read_artifact(id=%q, offset=%d) to inspect the rest]",
		preview, meta.ID, meta.Bytes, charCount, meta.ID, previewLen,
	)
	parts := append([]types.ToolResultPart(nil), normalized.Parts...)
	bytesCopy := meta.Bytes
	parts = append(parts, types.ToolResultPart{
		Type:     "artifact_ref",
		ID:       meta.ID,
		MimeType: meta.MimeType,
		Summary:  meta.Summary,
		Bytes:    &bytesCopy,
	})
	out := normalized
	out.Text = text
	out.Parts = parts
	return clipOutput(out)
}

func (s *Session) runAfterToolHooks(
	ctx context.Context,
	callID string,
	tool *Tool,
	input map[string]any,
	caps []ToolCapability,
	initialOut types.ToolOutput,
	initialErr bool,
) (types.ToolOutput, bool, bool, string) {
	out := initialOut
	isErr := initialErr
	stopTurn := false
	notice := ""

	for _, h := range s.hooks {
		if h.AfterToolCall == nil {
			continue
		}
		res, err := h.AfterToolCall(ctx, AfterToolCallContext{
			CallID:       callID,
			Name:         tool.Name,
			Input:        input,
			Risk:         tool.Risk,
			Capabilities: caps,
			Output:       out,
			IsError:      isErr,
			Cwd:          s.cwd,
		})
		if err != nil {
			return types.ToolOutput{Text: "afterToolCall hook failed: " + err.Error()}, true, stopTurn, notice
		}
		if res == nil {
			continue
		}
		if res.Output != nil {
			out = clipOutput(*res.Output)
		}
		if res.IsError != nil {
			isErr = *res.IsError
		}
		if res.StopTurn {
			stopTurn = true
		}
		if res.Notice != nil {
			notice = *res.Notice
		}
	}
	return out, isErr, stopTurn, notice
}

func (s *Session) compactInternal(ctx context.Context, opts CompactOptions) (CompactResult, error) {
	keepRecent := 4
	if opts.KeepRecent != nil {
		keepRecent = *opts.KeepRecent
	}

	s.mu.Lock()
	histSnap := append([]types.Message(nil), s.history...)
	prov := s.provider
	model := s.model
	s.mu.Unlock()

	cut := FindCompactionCut(histSnap, keepRecent)
	if cut <= 0 {
		s.emit(KernelEvent{Type: EventNotice, Text: "Nothing to compact yet."})
		return CompactResult{Compacted: false, KeptCount: len(histSnap)}, nil
	}

	dropped := histSnap[:cut]
	kept := histSnap[cut:]
	summary, err := s.summarizeMessages(ctx, prov, model, dropped, opts)
	if err != nil {
		return CompactResult{}, err
	}

	formatted := FormatCompactionSummary(summary)
	at := time.Now().UnixMilli()
	nodeID := newHistoryID()
	compMsg := types.Message{
		ID:      nodeID,
		Role:    "user",
		Kind:    "compaction",
		Content: []types.ContentPart{{Type: "text", Text: formatted}},
	}

	s.mu.Lock()
	var prevHead *string
	if s.headID != nil {
		h := *s.headID
		prevHead = &h
	}
	compNode := types.HistoryNode{
		ID:          nodeID,
		ParentID:    prevHead,
		At:          at,
		Message:     compMsg,
		ResetBranch: true,
	}
	s.nodes[compNode.ID] = &compNode
	s.nodeOrder = append(s.nodeOrder, compNode.ID)

	prevID := compNode.ID
	keptNodes := make([]types.HistoryNode, 0, len(kept))
	nextHistory := make([]types.Message, 0, 1+len(kept))
	nextHistory = append(nextHistory, compMsg)

	for _, msg := range kept {
		nid := newHistoryID()
		cloned := msg
		cloned.ID = nid
		p := prevID
		node := types.HistoryNode{ID: nid, ParentID: &p, At: at, Message: cloned}
		s.nodes[nid] = &node
		s.nodeOrder = append(s.nodeOrder, nid)
		keptNodes = append(keptNodes, node)
		nextHistory = append(nextHistory, cloned)
		prevID = nid
	}
	headCopy := prevID
	s.headID = &headCopy
	s.history = nextHistory
	s.lastContextTokens = 0
	s.mu.Unlock()

	s.notifyHistory(types.HistoryEvent{
		Type:    types.HistoryEventCompaction,
		Node:    &compNode,
		Summary: summary,
		Kept:    keptNodes,
	})
	s.rebuildLogAndReset("compacted", fmt.Sprintf("Compacted %d earlier message(s); kept %d.", len(dropped), len(kept)))
	return CompactResult{
		Compacted:    true,
		Summary:      summary,
		DroppedCount: len(dropped),
		KeptCount:    len(kept),
		NodeID:       compNode.ID,
	}, nil
}

func (s *Session) summarizeMessages(
	ctx context.Context,
	prov types.Provider,
	model string,
	dropped []types.Message,
	opts CompactOptions,
) (string, error) {
	if opts.Summarizer != nil {
		text, err := opts.Summarizer(ctx, dropped, opts.Instructions)
		if err != nil {
			return "", err
		}
		trimmed := strings.TrimSpace(text)
		if trimmed != "" {
			return trimmed, nil
		}
		return BuildExtractiveSummary(dropped), nil
	}

	llmMsgs, err := DefaultConvertToLlm(dropped)
	if err != nil {
		return BuildExtractiveSummary(dropped), nil
	}
	promptLines := []string{
		"Summarize the conversation above concisely so work can continue without losing context.",
		"Preserve user goals, decisions made, files or artifacts touched, tool outcomes, errors, and next steps.",
	}
	if strings.TrimSpace(opts.Instructions) != "" {
		promptLines = append(promptLines, "Additional focus: "+strings.TrimSpace(opts.Instructions))
	}
	llmMsgs = append(llmMsgs, types.Message{
		Role:    "user",
		Content: []types.ContentPart{{Type: "text", Text: strings.Join(promptLines, "\n")}},
	})

	res, err := prov.RunTurn(ctx, types.TurnRequest{
		Model:    model,
		System:   "You are a precise conversation summarizer. Return plain markdown summary text only.",
		Messages: llmMsgs,
	}, func(types.StreamEvent) {})
	if err != nil {
		if ctx.Err() != nil {
			return "", err
		}
		return BuildExtractiveSummary(dropped), nil
	}
	var buf strings.Builder
	for _, p := range res.Message.Content {
		if p.Type == "text" {
			buf.WriteString(p.Text)
		}
	}
	trimmed := strings.TrimSpace(buf.String())
	if trimmed != "" {
		return trimmed, nil
	}
	return BuildExtractiveSummary(dropped), nil
}

func (s *Session) rebuildLogAndReset(reason, noticeText string) {
	s.mu.Lock()
	s.log = nil
	s.pending = make(map[string]chan ApprovalResponse)
	s.pendingEvents = make(map[string]KernelEvent)
	s.pendingOrder = nil

	rebuilt := EventsFromHistory(s.history, func(name string) Risk {
		if t, ok := s.toolRegistry.Get(name); ok {
			return t.Risk
		}
		return RiskUnknown
	})
	for _, ev := range rebuilt {
		s.appendEventLocked(ev)
	}
	if noticeText != "" {
		s.appendEventLocked(KernelEvent{Type: EventNotice, Text: noticeText})
	}
	snap := s.snapshotLocked()
	s.mu.Unlock()

	s.emit(KernelEvent{Type: EventHistoryReset, ResetReason: reason, Snapshot: &snap})
}

func (s *Session) groupToolBatches(calls []types.ContentPart) [][]types.ContentPart {
	var batches [][]types.ContentPart
	var parallel []types.ContentPart
	flush := func() {
		if len(parallel) > 0 {
			batches = append(batches, parallel)
			parallel = nil
		}
	}
	for _, c := range calls {
		if t, ok := s.toolRegistry.Get(c.Name); ok && ToolConcurrencyOf(t) == ConcurrencyParallel {
			parallel = append(parallel, c)
		} else {
			flush()
			batches = append(batches, []types.ContentPart{c})
		}
	}
	flush()
	return batches
}

func (s *Session) hasPendingSteer() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.steerQueue) > 0
}

func (s *Session) drainSteerQueue() {
	s.mu.Lock()
	if len(s.steerQueue) == 0 {
		s.mu.Unlock()
		return
	}
	drained := s.steerQueue
	s.steerQueue = nil
	q := s.queuesLocked()
	s.mu.Unlock()

	s.emit(KernelEvent{Type: EventQueueChanged, Steer: q.Steer, FollowUp: q.FollowUp})
	for _, item := range drained {
		s.commitUserText(item.Text)
	}
}

// dequeueNextUserTurn commits the next queued input and returns nil. With nothing queued it ends the
// turn under the same lock: releasing the session any later would let Steer or FollowUp see a running
// turn and leave their input behind a loop that has already decided to stop.
func (s *Session) dequeueNextUserTurn() *turnEnd {
	s.mu.Lock()
	var next types.QueuedInput
	switch {
	case len(s.steerQueue) > 0:
		next, s.steerQueue = s.steerQueue[0], s.steerQueue[1:]
	case len(s.followUpQueue) > 0:
		next, s.followUpQueue = s.followUpQueue[0], s.followUpQueue[1:]
	default:
		end := s.endTurnLocked()
		s.mu.Unlock()
		return end
	}
	q := s.queuesLocked()
	s.mu.Unlock()
	s.emit(KernelEvent{Type: EventQueueChanged, Steer: q.Steer, FollowUp: q.FollowUp})
	s.commitUserText(next.Text)
	return nil
}

func (s *Session) commitUserText(text string) {
	s.commit(types.Message{Role: "user", Content: []types.ContentPart{{Type: "text", Text: text}}})
	s.emit(KernelEvent{Type: EventUser, Text: text})
}

func (s *Session) buildSystemPrompt() string {
	parts := []string{s.baseSystem}
	parts = append(parts, s.toolRegistry.Prompts()...)
	return WithInstructions(strings.Join(parts, "\n\n"), s.rawInstructions)
}

func (s *Session) failTool(id, name, message string) types.ContentPart {
	s.emit(KernelEvent{
		Type:    EventToolResult,
		ID:      id,
		Name:    name,
		Content: message,
		IsError: true,
	})
	isErr := true
	return types.ContentPart{
		Type:    "tool_result",
		CallID:  id,
		Content: message,
		IsError: &isErr,
	}
}

func (s *Session) commit(message types.Message) {
	s.mu.Lock()
	id := message.ID
	if id == "" {
		id = newHistoryID()
	}
	committed := message
	committed.ID = id
	at := time.Now().UnixMilli()
	if committed.Meta != nil && committed.Meta.At != 0 {
		at = committed.Meta.At
	}
	var parentCopy *string
	if s.headID != nil {
		p := *s.headID
		parentCopy = &p
	}
	node := types.HistoryNode{
		ID:          id,
		ParentID:    parentCopy,
		At:          at,
		Message:     committed,
		ResetBranch: committed.Kind == "compaction",
	}
	s.nodes[id] = &node
	s.nodeOrder = append(s.nodeOrder, id)
	headCopy := id
	s.headID = &headCopy
	s.history = append(s.history, committed)

	msgListeners := make([]func(types.Message), 0, len(s.messageListeners))
	for _, fn := range s.messageListeners {
		msgListeners = append(msgListeners, fn)
	}
	s.mu.Unlock()

	for _, fn := range msgListeners {
		safeInvokeMsg(fn, committed)
	}
	s.notifyHistory(types.HistoryEvent{Type: types.HistoryEventMessage, Node: &node})
}

func (s *Session) notifyHistory(ev types.HistoryEvent) {
	s.mu.Lock()
	listeners := make([]func(types.HistoryEvent), 0, len(s.historyListeners))
	for _, fn := range s.historyListeners {
		listeners = append(listeners, fn)
	}
	s.mu.Unlock()
	for _, fn := range listeners {
		safeInvokeHistory(fn, ev)
	}
}

func (s *Session) appendEventLocked(e KernelEvent) LoggedEvent {
	s.seq++
	logged := LoggedEvent{KernelEvent: e, Seq: s.seq}
	if !IsTransient(e.Type) {
		s.log = append(s.log, logged)
		if len(s.log) > maxEventLog {
			s.log = s.log[1:]
		}
	}
	return logged
}

func (s *Session) emit(e KernelEvent) {
	s.emitApplying(nil, e)
}

// emitApplying emits e and, under the same lock that picks its listeners, runs apply to update the
// state a snapshot reports. A client attaching meanwhile then gets e's content from its snapshot or
// from the event, never both. apply must not call anything that takes s.mu.
func (s *Session) emitApplying(apply func(), e KernelEvent) {
	s.mu.Lock()
	if apply != nil {
		apply()
	}
	logged := s.appendEventLocked(e)
	listeners := make([]func(LoggedEvent), 0, len(s.eventListeners))
	for _, fn := range s.eventListeners {
		listeners = append(listeners, fn)
	}
	s.mu.Unlock()

	for _, fn := range listeners {
		fn(logged)
	}
}

func safeInvokeMsg(fn func(types.Message), m types.Message) {
	defer func() { _ = recover() }()
	fn(m)
}

func safeInvokeHistory(fn func(types.HistoryEvent), ev types.HistoryEvent) {
	defer func() { _ = recover() }()
	fn(ev)
}

func newHistoryID() string {
	var rnd [4]byte
	_, _ = rand.Read(rnd[:])
	return "e_" + strconv.FormatInt(time.Now().UnixMilli(), 36) + "_" + hex.EncodeToString(rnd[:])
}

func clipOutput(out types.ToolOutput) types.ToolOutput {
	if len([]rune(out.Text)) <= maxToolOutput {
		return out
	}
	cp := out
	cp.Text = sliceRunes(out.Text, maxToolOutput) + "\n…[truncated]"
	return cp
}

func clipLiveTail(text string) string {
	tail, _ := LastRunes(text, maxToolOutput)
	return tail
}

// LastRunes returns the last n characters of text and whether anything was cut off before them. It
// reads only that end, so keeping the tail of a stream costs the same however long the stream gets.
func LastRunes(text string, n int) (string, bool) {
	if len(text) <= n {
		return text, false
	}
	start := len(text)
	for ; n > 0 && start > 0; n-- {
		_, size := utf8.DecodeLastRuneInString(text[:start])
		start -= size
	}
	return text[start:], start > 0
}

func redactToolOutput(out types.ToolOutput, secrets []string) types.ToolOutput {
	if len(secrets) == 0 {
		return out
	}
	redText := RedactSecrets(out.Text, secrets)
	var redParts []types.ToolResultPart
	if len(out.Parts) > 0 {
		redParts = make([]types.ToolResultPart, len(out.Parts))
		for i, p := range out.Parts {
			if p.Type == "text" {
				p.Text = RedactSecrets(p.Text, secrets)
			}
			redParts[i] = p
		}
	}
	out.Text = redText
	out.Parts = redParts
	return out
}

func messagePreview(m types.Message) string {
	var parts []string
	for _, p := range m.Content {
		switch p.Type {
		case "text":
			if t := strings.TrimSpace(p.Text); t != "" {
				parts = append(parts, t)
			}
		case "image":
			parts = append(parts, "[image: "+p.MimeType+"]")
		case "tool_call":
			parts = append(parts, "["+p.Name+"]")
		case "tool_result":
			if p.IsError != nil && *p.IsError {
				parts = append(parts, "[tool error]")
			} else {
				parts = append(parts, "[tool result]")
			}
		}
	}
	joined := strings.TrimSpace(previewWSRe.ReplaceAllString(strings.Join(parts, " "), " "))
	r := []rune(joined)
	if len(r) > 80 {
		return string(r[:79]) + "…"
	}
	return joined
}
