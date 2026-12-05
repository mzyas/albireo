// Package types defines Albiagent's provider-neutral conversation, history tree,
// artifact, and secret resolver contracts shared across Go runtime packages.
package types

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
)

func marshalNoEscape(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

// WireAPI identifies one of the supported LLM wire protocols.
type WireAPI string

const (
	WireAPIAnthropicMessages  WireAPI = "anthropic-messages"
	WireAPIOpenAICompletions  WireAPI = "openai-completions"
	WireAPIOpenAIResponses    WireAPI = "openai-responses"
	WireAPIGoogleGenerativeAI WireAPI = "google-generative-ai"
)

// Built-in provider defaults matching @albiagent/core.
const (
	AnthropicDefaultModel         = "claude-opus-5-5"
	AnthropicDefaultBaseURL       = "https://api.anthropic.com"
	OpenAIDefaultModel            = "gpt-5"
	OpenAIDefaultBaseURL          = "https://api.openai.com/v1"
	OpenAIResponsesDefaultModel   = "gpt-5"
	OpenAIResponsesDefaultBaseURL = "https://api.openai.com/v1"
	GoogleDefaultModel            = "gemini-2.5-pro"
	GoogleDefaultBaseURL          = "https://generativelanguage.googleapis.com/v1beta"
)

// ProviderAuthMode specifies how a provider endpoint authenticates HTTP requests.
type ProviderAuthMode string

const (
	AuthModeAPIKey ProviderAuthMode = "api-key"
	AuthModeBearer ProviderAuthMode = "bearer"
	AuthModeNone   ProviderAuthMode = "none"
)

// ProviderHeaders carries custom request headers. A nil pointer value represents JSON null,
// which explicitly suppresses a default header.
type ProviderHeaders map[string]*string

// CloneHeaders returns a deep copy of h, preserving nil suppression entries.
func CloneHeaders(h ProviderHeaders) ProviderHeaders {
	if h == nil {
		return nil
	}
	out := make(ProviderHeaders, len(h))
	for k, v := range h {
		if v == nil {
			out[k] = nil
		} else {
			cp := *v
			out[k] = &cp
		}
	}
	return out
}

// ToolResultPart represents a rich segment attached to a tool_result.
type ToolResultPart struct {
	Type     string `json:"type"`
	Text     string `json:"text,omitempty"`
	MimeType string `json:"mimeType,omitempty"`
	Data     string `json:"data,omitempty"`
	ID       string `json:"id,omitempty"`
	Summary  string `json:"summary,omitempty"`
	Bytes    *int64 `json:"bytes,omitempty"`
}

// MarshalJSON ensures required fields (such as empty text strings) are always emitted.
func (p ToolResultPart) MarshalJSON() ([]byte, error) {
	switch p.Type {
	case "text":
		return marshalNoEscape(struct {
			Type string `json:"type"`
			Text string `json:"text"`
		}{Type: p.Type, Text: p.Text})
	case "image":
		return marshalNoEscape(struct {
			Type     string `json:"type"`
			MimeType string `json:"mimeType"`
			Data     string `json:"data"`
		}{Type: p.Type, MimeType: p.MimeType, Data: p.Data})
	case "artifact_ref":
		return marshalNoEscape(struct {
			Type     string `json:"type"`
			ID       string `json:"id"`
			MimeType string `json:"mimeType"`
			Summary  string `json:"summary"`
			Bytes    *int64 `json:"bytes,omitempty"`
		}{Type: p.Type, ID: p.ID, MimeType: p.MimeType, Summary: p.Summary, Bytes: p.Bytes})
	default:
		return nil, fmt.Errorf("unknown tool_result part type %q", p.Type)
	}
}

// ContentPart represents a single segment inside Message.Content.
type ContentPart struct {
	Type     string           `json:"type"`
	Text     string           `json:"text,omitempty"`
	MimeType string           `json:"mimeType,omitempty"`
	Data     string           `json:"data,omitempty"`
	ID       string           `json:"id,omitempty"`
	Name     string           `json:"name,omitempty"`
	Input    json.RawMessage  `json:"input,omitempty"`
	CallID   string           `json:"callId,omitempty"`
	Content  string           `json:"content,omitempty"`
	IsError  *bool            `json:"isError,omitempty"`
	Parts    []ToolResultPart `json:"parts,omitempty"`
}

// MarshalJSON ensures variant-specific required fields (including empty text/content) are preserved.
func (p ContentPart) MarshalJSON() ([]byte, error) {
	switch p.Type {
	case "text":
		return marshalNoEscape(struct {
			Type string `json:"type"`
			Text string `json:"text"`
		}{Type: p.Type, Text: p.Text})
	case "image":
		return marshalNoEscape(struct {
			Type     string `json:"type"`
			MimeType string `json:"mimeType"`
			Data     string `json:"data"`
		}{Type: p.Type, MimeType: p.MimeType, Data: p.Data})
	case "tool_call":
		return marshalNoEscape(struct {
			Type  string          `json:"type"`
			ID    string          `json:"id"`
			Name  string          `json:"name"`
			Input json.RawMessage `json:"input,omitempty"`
		}{Type: p.Type, ID: p.ID, Name: p.Name, Input: p.Input})
	case "tool_result":
		return marshalNoEscape(struct {
			Type    string           `json:"type"`
			CallID  string           `json:"callId"`
			Content string           `json:"content"`
			IsError *bool            `json:"isError,omitempty"`
			Parts   []ToolResultPart `json:"parts,omitempty"`
		}{Type: p.Type, CallID: p.CallID, Content: p.Content, IsError: p.IsError, Parts: p.Parts})
	default:
		return nil, fmt.Errorf("unknown content part type %q", p.Type)
	}
}

// NativePayload preserves opaque provider-native blocks (e.g. Anthropic thinking signatures)
// as raw JSON without eagerly allocating intermediate maps.
type NativePayload struct {
	Provider string          `json:"provider"`
	Model    string          `json:"model"`
	API      string          `json:"api,omitempty"`
	Payload  json.RawMessage `json:"payload,omitempty"`
}

// Usage records token consumption for an assistant turn.
type Usage struct {
	InputTokens     int  `json:"inputTokens"`
	OutputTokens    int  `json:"outputTokens"`
	CacheReadTokens *int `json:"cacheReadTokens,omitempty"`
}

// StopReason describes why a model turn ended.
type StopReason string

const (
	StopReasonEndTurn   StopReason = "end_turn"
	StopReasonToolUse   StopReason = "tool_use"
	StopReasonMaxTokens StopReason = "max_tokens"
	StopReasonRefusal   StopReason = "refusal"
	StopReasonOther     StopReason = "other"
)

// MessageMeta describes who produced an assistant message and how the turn ended.
type MessageMeta struct {
	Provider   string     `json:"provider"`
	Model      string     `json:"model"`
	StopReason StopReason `json:"stopReason"`
	Usage      Usage      `json:"usage"`
	At         int64      `json:"at"`
}

// Message is the provider-neutral conversation unit.
type Message struct {
	ID      string         `json:"id,omitempty"`
	Role    string         `json:"role"`
	Kind    string         `json:"kind,omitempty"`
	Content []ContentPart  `json:"content"`
	Native  *NativePayload `json:"native,omitempty"`
	Meta    *MessageMeta   `json:"meta,omitempty"`
}

// MarshalJSON guarantees Content never serializes as JSON null.
func (m Message) MarshalJSON() ([]byte, error) {
	content := m.Content
	if content == nil {
		content = []ContentPart{}
	}
	type alias struct {
		ID      string         `json:"id,omitempty"`
		Role    string         `json:"role"`
		Kind    string         `json:"kind,omitempty"`
		Content []ContentPart  `json:"content"`
		Native  *NativePayload `json:"native,omitempty"`
		Meta    *MessageMeta   `json:"meta,omitempty"`
	}
	return marshalNoEscape(alias{
		ID:      m.ID,
		Role:    m.Role,
		Kind:    m.Kind,
		Content: content,
		Native:  m.Native,
		Meta:    m.Meta,
	})
}

// HistoryNode is a node in the append-only conversation history tree.
type HistoryNode struct {
	ID          string  `json:"id"`
	ParentID    *string `json:"parentId"`
	At          int64   `json:"at"`
	Message     Message `json:"message"`
	ResetBranch bool    `json:"resetBranch,omitempty"`
}

// SessionTreeState captures the full conversation tree and active branch head.
type SessionTreeState struct {
	HeadID *string       `json:"headId"`
	Nodes  []HistoryNode `json:"nodes"`
}

// HistoryEventType classifies append-only history events emitted by a Session.
type HistoryEventType string

const (
	HistoryEventMessage    HistoryEventType = "message"
	HistoryEventCompaction HistoryEventType = "compaction"
	HistoryEventClear      HistoryEventType = "clear"
	HistoryEventBranch     HistoryEventType = "branch"
)

// HistoryEvent represents one append-only state transition in Session history.
type HistoryEvent struct {
	Type     HistoryEventType
	Node     *HistoryNode
	Summary  string
	Kept     []HistoryNode
	ID       string
	ParentID *string
	TargetID *string
	At       int64
}

// ArtifactMeta describes a stored offloaded artifact.
type ArtifactMeta struct {
	ID        string `json:"id"`
	MimeType  string `json:"mimeType"`
	Bytes     int64  `json:"bytes"`
	Summary   string `json:"summary"`
	CreatedAt int64  `json:"createdAt"`
}

// ArtifactPutInput holds payload data to persist into an ArtifactStore.
type ArtifactPutInput struct {
	Data     []byte
	MimeType string
	Summary  string
}

// ArtifactReadOptions configures paginated UTF-8 text reads from an ArtifactStore.
type ArtifactReadOptions struct {
	Offset *int
	Limit  *int
}

// ArtifactReadResult holds a text slice and metadata for an artifact.
type ArtifactReadResult struct {
	Meta       ArtifactMeta `json:"meta"`
	Text       string       `json:"text"`
	TotalChars int          `json:"totalChars"`
	Offset     int          `json:"offset"`
	Truncated  bool         `json:"truncated"`
}

// ArtifactStore stores large offloaded tool outputs outside session JSONL files.
type ArtifactStore interface {
	Put(ctx context.Context, input ArtifactPutInput) (ArtifactMeta, error)
	Get(ctx context.Context, id string) (ArtifactMeta, []byte, bool, error)
	ReadText(ctx context.Context, id string, opts ArtifactReadOptions) (ArtifactReadResult, bool, error)
	Delete(ctx context.Context, id string) error
}

// ScopedSecretResolver reads secrets bound to a single service/capability scope.
type ScopedSecretResolver interface {
	Scope() string
	Get(ctx context.Context, name string) (string, bool, error)
	Require(ctx context.Context, name string) (string, error)
	Keys(ctx context.Context) ([]string, error)
}

// SecretResolver provides scoped views into non-LLM service secrets.
type SecretResolver interface {
	ForScope(scope string) (ScopedSecretResolver, error)
	Get(ctx context.Context, scope, name string) (string, bool, error)
	Keys(ctx context.Context, scope string) ([]string, error)
}

// ToolOutput is the structured output returned by executing a tool.
type ToolOutput struct {
	Text    string           `json:"text"`
	Parts   []ToolResultPart `json:"parts,omitempty"`
	Details any              `json:"details,omitempty"`
}

// ToolUpdate carries streaming progress emitted by a running tool.
type ToolUpdate struct {
	Text     *string  `json:"text,omitempty"`
	Status   *string  `json:"status,omitempty"`
	Progress *float64 `json:"progress,omitempty"`
}

// QueueKind distinguishes steering vs follow-up user turn queues.
type QueueKind string

const (
	QueueSteer    QueueKind = "steer"
	QueueFollowUp QueueKind = "follow_up"
)

// QueuedInput is a user prompt queued while a turn is active.
type QueuedInput struct {
	ID   string    `json:"id"`
	Kind QueueKind `json:"kind"`
	Text string    `json:"text"`
	At   int64     `json:"at"`
}

// LiveToolState tracks streaming progress of an active tool execution.
type LiveToolState struct {
	ID       string   `json:"id"`
	Name     string   `json:"name"`
	Text     string   `json:"text"`
	Status   string   `json:"status,omitempty"`
	Progress *float64 `json:"progress,omitempty"`
}

// BackgroundTaskKind identifies the kind of async task tracked by Session.
type BackgroundTaskKind string

const (
	TaskKindSubagent   BackgroundTaskKind = "subagent"
	TaskKindBackground BackgroundTaskKind = "background"
)

// BackgroundTaskStatus tracks the lifecycle of an async background task.
type BackgroundTaskStatus string

const (
	TaskStatusRunning   BackgroundTaskStatus = "running"
	TaskStatusCompleted BackgroundTaskStatus = "completed"
	TaskStatusFailed    BackgroundTaskStatus = "failed"
	TaskStatusCancelled BackgroundTaskStatus = "cancelled"
)

// TaskDeliveryMode controls how completed async task outputs are injected into parent turns.
type TaskDeliveryMode string

const (
	TaskDeliverFollowUp TaskDeliveryMode = "follow_up"
	TaskDeliverSteer    TaskDeliveryMode = "steer"
	TaskDeliverNone     TaskDeliveryMode = "none"
)

// BackgroundTaskState is the public snapshot of a background task or subagent.
type BackgroundTaskState struct {
	ID        string               `json:"id"`
	Kind      BackgroundTaskKind   `json:"kind"`
	Label     string               `json:"label"`
	Status    BackgroundTaskStatus `json:"status"`
	StartedAt int64                `json:"startedAt"`
	EndedAt   *int64               `json:"endedAt,omitempty"`
	Progress  string               `json:"progress,omitempty"`
	Output    string               `json:"output,omitempty"`
	Error     string               `json:"error,omitempty"`
	Provider  string               `json:"provider,omitempty"`
	Model     string               `json:"model,omitempty"`
}

// CheckpointInfo summarizes a node in the session's history tree.
type CheckpointInfo struct {
	ID       string  `json:"id"`
	ParentID *string `json:"parentId"`
	At       int64   `json:"at"`
	Role     string  `json:"role"`
	Kind     string  `json:"kind"`
	Preview  string  `json:"preview"`
	Active   bool    `json:"active"`
}

// InstructionInfo exposes metadata (not full content) about a loaded AGENTS.md instruction file.
type InstructionInfo struct {
	Path      string `json:"path"`
	Bytes     int64  `json:"bytes"`
	Truncated bool   `json:"truncated"`
}

// SkillInfo exposes L0 progressive-disclosure metadata about a discovered skill.
type SkillInfo struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Source      string `json:"source"`
	Bytes       int64  `json:"bytes"`
}

// ToolSpec describes a tool sent to an LLM provider.
type ToolSpec struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
}

// StreamEventType classifies streaming deltas from a model turn.
type StreamEventType string

const (
	StreamTextDelta      StreamEventType = "text_delta"
	StreamReasoningDelta StreamEventType = "reasoning_delta"
)

// StreamEvent carries a single text or reasoning token delta during RunTurn.
type StreamEvent struct {
	Type StreamEventType `json:"type"`
	Text string          `json:"text"`
}

// TurnRequest holds the provider-neutral inputs for a single model invocation.
type TurnRequest struct {
	Model     string
	System    string
	Messages  []Message
	Tools     []ToolSpec
	MaxTokens *int
}

// TurnResult holds the completed assistant message, stop reason, and usage for a turn.
type TurnResult struct {
	Message    Message
	StopReason StopReason
	Usage      Usage
}

// Provider streams a single model turn and converts to/from the neutral message model.
type Provider interface {
	ID() string
	DefaultModel() string
	RunTurn(ctx context.Context, req TurnRequest, onEvent func(StreamEvent)) (TurnResult, error)
}

// ProviderLookup provides provider instances by ID without coupling core to vault or concrete adapters.
type ProviderLookup interface {
	Get(id string) (Provider, error)
	Has(id string) bool
	IDs() []string
}
