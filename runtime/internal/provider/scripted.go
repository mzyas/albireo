package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"

	"github.com/mzyas/albiagent/runtime/internal/fsutil"
	"github.com/mzyas/albiagent/runtime/internal/types"
)

// ScriptedToolCall specifies a deterministic tool call emitted by ScriptedProvider.
type ScriptedToolCall struct {
	ID    string
	Name  string
	Input any
}

// ScriptStep describes one turn replayed by ScriptedProvider.
type ScriptStep struct {
	Text      string
	Reasoning string
	ToolCalls []ScriptedToolCall
	Usage     *types.Usage
	Stop      types.StopReason
	Native    *types.NativePayload
	Err       error
	DelayFn   func(ctx context.Context) error
}

// ScriptedProvider is a deterministic Provider for offline unit tests.
type ScriptedProvider struct {
	id           string
	defaultModel string

	mu       sync.Mutex
	steps    []ScriptStep
	callSeq  int
	Requests []types.TurnRequest
}

// NewScriptedProvider constructs a ScriptedProvider replaying steps in order.
func NewScriptedProvider(steps []ScriptStep, id ...string) *ScriptedProvider {
	pid := "scripted"
	if len(id) > 0 && id[0] != "" {
		pid = id[0]
	}
	copied := make([]ScriptStep, len(steps))
	copy(copied, steps)
	return &ScriptedProvider{
		id:           pid,
		defaultModel: "scripted-1",
		steps:        copied,
	}
}

func (s *ScriptedProvider) ID() string           { return s.id }
func (s *ScriptedProvider) DefaultModel() string { return s.defaultModel }

func (s *ScriptedProvider) RunTurn(ctx context.Context, req types.TurnRequest, onEvent func(types.StreamEvent)) (types.TurnResult, error) {
	s.mu.Lock()
	s.Requests = append(s.Requests, req)
	step := ScriptStep{Text: "(script exhausted)"}
	if len(s.steps) > 0 {
		step = s.steps[0]
		s.steps = s.steps[1:]
	}
	s.mu.Unlock()

	if step.DelayFn != nil {
		if err := step.DelayFn(ctx); err != nil {
			return types.TurnResult{}, err
		}
	}
	if err := ctx.Err(); err != nil {
		return types.TurnResult{}, err
	}
	if step.Err != nil {
		return types.TurnResult{}, step.Err
	}

	var content []types.ContentPart
	if step.Reasoning != "" {
		onEvent(types.StreamEvent{Type: types.StreamReasoningDelta, Text: step.Reasoning})
	}
	if step.Text != "" {
		onEvent(types.StreamEvent{Type: types.StreamTextDelta, Text: step.Text})
		content = append(content, types.ContentPart{Type: "text", Text: step.Text})
	}
	for _, tc := range step.ToolCalls {
		s.mu.Lock()
		s.callSeq++
		seq := s.callSeq
		s.mu.Unlock()
		id := tc.ID
		if id == "" {
			id = fmt.Sprintf("call_%d", seq)
		}
		var rawInput json.RawMessage
		if tc.Input != nil {
			if r, ok := tc.Input.(json.RawMessage); ok {
				rawInput = r
			} else {
				b, err := fsutil.MarshalJSONNoEscape(tc.Input)
				if err != nil {
					return types.TurnResult{}, err
				}
				rawInput = b
			}
		} else {
			rawInput = json.RawMessage(`{}`)
		}
		content = append(content, types.ContentPart{
			Type:  "tool_call",
			ID:    id,
			Name:  tc.Name,
			Input: rawInput,
		})
	}
	if content == nil {
		content = []types.ContentPart{}
	}

	stop := step.Stop
	if stop == "" {
		if len(step.ToolCalls) > 0 {
			stop = types.StopReasonToolUse
		} else {
			stop = types.StopReasonEndTurn
		}
	}
	var usage types.Usage
	if step.Usage != nil {
		usage = *step.Usage
	}
	return types.TurnResult{
		Message: types.Message{
			Role:    "assistant",
			Content: content,
			Native:  step.Native,
		},
		StopReason: stop,
		Usage:      usage,
	}, nil
}
