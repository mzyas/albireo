package core

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/mzyas/albiagent/runtime/internal/types"
)

// KernelEventType enumerates all 18 kernel event types emitted by Session.
type KernelEventType string

const (
	EventUser             KernelEventType = "user"
	EventTextDelta        KernelEventType = "text_delta"
	EventReasoningDelta   KernelEventType = "reasoning_delta"
	EventAssistantEnd     KernelEventType = "assistant_end"
	EventToolCall         KernelEventType = "tool_call"
	EventToolUpdate       KernelEventType = "tool_update"
	EventApprovalRequest  KernelEventType = "approval_request"
	EventApprovalResolved KernelEventType = "approval_resolved"
	EventToolResult       KernelEventType = "tool_result"
	EventQueueChanged     KernelEventType = "queue_changed"
	EventTaskStart        KernelEventType = "task_start"
	EventTaskUpdate       KernelEventType = "task_update"
	EventTaskEnd          KernelEventType = "task_end"
	EventHistoryReset     KernelEventType = "history_reset"
	EventProviderChanged  KernelEventType = "provider_changed"
	EventStatus           KernelEventType = "status"
	EventNotice           KernelEventType = "notice"
	EventError            KernelEventType = "error"
)

// IsTransient reports whether t is a streaming/ephemeral event excluded from Snapshot.Log.
func IsTransient(t KernelEventType) bool {
	switch t {
	case EventTextDelta, EventReasoningDelta, EventToolUpdate, EventTaskUpdate, EventQueueChanged, EventHistoryReset:
		return true
	default:
		return false
	}
}

// KernelEvent is the discriminated union consumed by CLI, TUI, and Web Panel clients.
type KernelEvent struct {
	Type KernelEventType

	// Common / text fields
	Text    string
	Message string

	// assistant_end
	StopReason types.StopReason
	Usage      types.Usage
	Provider   string
	Model      string

	// tool_call / tool_update / approval_* / tool_result
	ID           string
	Name         string
	Input        json.RawMessage
	Risk         Risk
	Capabilities []ToolCapability
	Reason       string
	ScopeKey     string
	Allow        bool
	Content      string
	IsError      bool
	Status       *string
	Progress     *float64

	// queue_changed
	Steer    []types.QueuedInput
	FollowUp []types.QueuedInput

	// task_*
	Task            *types.BackgroundTaskState
	TaskProgressStr *string

	// history_reset
	ResetReason string
	Snapshot    *Snapshot

	// status
	State    string
	CanRetry *bool
}

func marshalEventNoEscape(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

// MarshalJSON produces the exact wire JSON shape matching TS KernelEvent.
func (e KernelEvent) MarshalJSON() ([]byte, error) {
	return marshalEventNoEscape(e.toWireMap())
}

func (e KernelEvent) toWireMap() map[string]any {
	m := map[string]any{"type": e.Type}
	switch e.Type {
	case EventUser, EventTextDelta, EventReasoningDelta, EventNotice:
		m["text"] = e.Text
	case EventError:
		m["message"] = e.Message
	case EventAssistantEnd:
		m["text"] = e.Text
		m["stopReason"] = e.StopReason
		m["usage"] = e.Usage
		m["provider"] = e.Provider
		m["model"] = e.Model
	case EventToolCall:
		in := e.Input
		if len(in) == 0 {
			in = json.RawMessage(`{}`)
		}
		m["id"] = e.ID
		m["name"] = e.Name
		m["input"] = json.RawMessage(in)
		m["risk"] = e.Risk
	case EventToolUpdate:
		m["id"] = e.ID
		m["name"] = e.Name
		if e.Text != "" {
			m["text"] = e.Text
		}
		if e.Status != nil {
			m["status"] = *e.Status
		}
		if e.Progress != nil {
			m["progress"] = *e.Progress
		}
	case EventApprovalRequest:
		in := e.Input
		if len(in) == 0 {
			in = json.RawMessage(`{}`)
		}
		m["id"] = e.ID
		m["name"] = e.Name
		m["input"] = json.RawMessage(in)
		m["risk"] = e.Risk
		if len(e.Capabilities) > 0 {
			m["capabilities"] = e.Capabilities
		}
		if e.Reason != "" {
			m["reason"] = e.Reason
		}
		if e.ScopeKey != "" {
			m["scopeKey"] = e.ScopeKey
		}
	case EventApprovalResolved:
		m["id"] = e.ID
		m["allow"] = e.Allow
	case EventToolResult:
		m["id"] = e.ID
		m["name"] = e.Name
		m["content"] = e.Content
		m["isError"] = e.IsError
	case EventQueueChanged:
		steer := e.Steer
		if steer == nil {
			steer = []types.QueuedInput{}
		}
		follow := e.FollowUp
		if follow == nil {
			follow = []types.QueuedInput{}
		}
		m["steer"] = steer
		m["followUp"] = follow
	case EventTaskStart, EventTaskEnd:
		m["task"] = e.Task
	case EventTaskUpdate:
		m["id"] = e.ID
		if e.TaskProgressStr != nil {
			m["progress"] = *e.TaskProgressStr
		}
		if e.Text != "" {
			m["text"] = e.Text
		}
	case EventHistoryReset:
		m["reason"] = e.ResetReason
		m["snapshot"] = e.Snapshot
	case EventProviderChanged:
		m["provider"] = e.Provider
		m["model"] = e.Model
	case EventStatus:
		m["state"] = e.State
		if e.CanRetry != nil {
			m["canRetry"] = *e.CanRetry
		}
	default:
		panic(fmt.Sprintf("unknown KernelEventType %q", e.Type))
	}
	return m
}

// LoggedEvent wraps KernelEvent with a monotonically increasing sequence number.
type LoggedEvent struct {
	KernelEvent
	Seq int64
}

// MarshalJSON flattens seq alongside the KernelEvent fields.
func (l LoggedEvent) MarshalJSON() ([]byte, error) {
	m := l.KernelEvent.toWireMap()
	m["seq"] = l.Seq
	return marshalEventNoEscape(m)
}

// QueuesSnapshot represents steer and followUp queues in Snapshot.
type QueuesSnapshot struct {
	Steer    []types.QueuedInput `json:"steer"`
	FollowUp []types.QueuedInput `json:"followUp"`
}

// LiveDraft holds in-progress assistant streaming text and reasoning.
type LiveDraft struct {
	Text      string `json:"text"`
	Reasoning string `json:"reasoning"`
}

// liveBuffer accumulates the draft of the turn being streamed. Appending to a string would copy
// everything streamed so far on every delta (quadratic in the answer length); the builders grow
// amortized. draft never copies either: a Builder only appends past the bytes String returned,
// so a snapshot taken mid-stream keeps its content.
type liveBuffer struct {
	text      strings.Builder
	reasoning strings.Builder
}

func (b *liveBuffer) draft() *LiveDraft {
	return &LiveDraft{Text: b.text.String(), Reasoning: b.reasoning.String()}
}

// Snapshot is the state payload pushed on SSE attach and history resets.
type Snapshot struct {
	Log          []LoggedEvent               `json:"log"`
	Live         *LiveDraft                  `json:"live"`
	LiveTools    []types.LiveToolState       `json:"liveTools,omitempty"`
	Queues       *QueuesSnapshot             `json:"queues,omitempty"`
	Tasks        []types.BackgroundTaskState `json:"tasks,omitempty"`
	Status       string                      `json:"status"`
	Provider     string                      `json:"provider"`
	Model        string                      `json:"model"`
	Providers    []string                    `json:"providers"`
	Pending      []KernelEvent               `json:"pending"`
	Cwd          string                      `json:"cwd"`
	Instructions []types.InstructionInfo     `json:"instructions"`
	Skills       []types.SkillInfo           `json:"skills,omitempty"`
	CanRetry     bool                        `json:"canRetry"`
}
