package core

import (
	"context"

	"github.com/mzyas/albiagent/runtime/internal/types"
)

// BeforeModelCallContext carries the outbound view of a model request (never mutates Session.history).
type BeforeModelCallContext struct {
	Provider string
	Model    string
	Step     int
	System   string
	Messages []types.Message
	Tools    []types.ToolSpec
	Cwd      string
}

// BeforeModelCallResult optionally overrides system, messages, or tools for a single step.
type BeforeModelCallResult struct {
	System   *string
	Messages []types.Message
	Tools    []types.ToolSpec
}

// BeforeToolCallContext exposes a validated tool call prior to policy gating and execution.
type BeforeToolCallContext struct {
	CallID       string
	Name         string
	Input        map[string]any
	Risk         Risk
	Capabilities []ToolCapability
	Cwd          string
}

// BeforeToolCallResult blocks a call or rewrites its input (re-validated against schema).
type BeforeToolCallResult struct {
	Block  bool
	Reason string
	Input  map[string]any
}

// AfterToolCallContext exposes tool output prior to event emission and history commit.
type AfterToolCallContext struct {
	CallID       string
	Name         string
	Input        map[string]any
	Risk         Risk
	Capabilities []ToolCapability
	Output       types.ToolOutput
	IsError      bool
	Cwd          string
}

// AfterToolCallResult rewrites tool output, sets error/stopTurn flags, or emits a notice.
type AfterToolCallResult struct {
	Output   *types.ToolOutput
	IsError  *bool
	StopTurn bool
	Notice   *string
}

// SessionHooks holds optional lifecycle hooks around model requests and tool invocations.
type SessionHooks struct {
	BeforeModelCall func(ctx context.Context, hctx BeforeModelCallContext) (*BeforeModelCallResult, error)
	BeforeToolCall  func(ctx context.Context, hctx BeforeToolCallContext) (*BeforeToolCallResult, error)
	AfterToolCall   func(ctx context.Context, hctx AfterToolCallContext) (*AfterToolCallResult, error)
}
