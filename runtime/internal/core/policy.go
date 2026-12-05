// Package core implements Albiagent's provider-neutral headless Agent loop,
// unbypassable tool safety pipeline, capability registry, context management,
// tree checkpoints, and event bus.
package core

import (
	"context"
	"fmt"
	"strings"
)

// Risk classifies the side-effect level of a tool.
type Risk string

const (
	RiskRead    Risk = "read"
	RiskWrite   Risk = "write"
	RiskExec    Risk = "exec"
	RiskUnknown Risk = "unknown"
)

// ToolCapability identifies coarse capabilities gated by ApprovalPolicy.
type ToolCapability = string

const (
	CapFSRead        ToolCapability = "fs.read"
	CapFSWrite       ToolCapability = "fs.write"
	CapExec          ToolCapability = "exec"
	CapNetRead       ToolCapability = "net.read"
	CapNetWrite      ToolCapability = "net.write"
	CapSecretUse     ToolCapability = "secret.use"
	CapExternalWrite ToolCapability = "external.write"
	CapAgentSpawn    ToolCapability = "agent.spawn"
	CapMCPCall       ToolCapability = "mcp.call"
)

// PolicyRequest describes a pending tool invocation for approval policy evaluation.
type PolicyRequest struct {
	Tool         string
	Input        map[string]any
	Risk         Risk
	Capabilities []ToolCapability
	Cwd          string
}

// PolicyAction is the outcome of an ApprovalPolicy check.
type PolicyAction string

const (
	PolicyAllow PolicyAction = "allow"
	PolicyDeny  PolicyAction = "deny"
	PolicyAsk   PolicyAction = "ask"
)

// PolicyDecision holds the action and optional reason/scopeKey from an ApprovalPolicy.
type PolicyDecision struct {
	Action   PolicyAction
	Reason   string
	ScopeKey string
}

// ApprovalPolicy decides whether a tool invocation may proceed, ask the user, or be denied.
type ApprovalPolicy interface {
	Evaluate(ctx context.Context, req PolicyRequest) (PolicyDecision, error)
}

// ApprovalPolicyFunc adapts a function to ApprovalPolicy.
type ApprovalPolicyFunc func(ctx context.Context, req PolicyRequest) (PolicyDecision, error)

func (f ApprovalPolicyFunc) Evaluate(ctx context.Context, req PolicyRequest) (PolicyDecision, error) {
	return f(ctx, req)
}

// ApprovalResponse carries a user's answer to an approval_request.
type ApprovalResponse struct {
	Allow    bool
	Remember string // "" | "once" | "session"
	Reason   string
}

// DefaultCapabilitiesForRisk maps a legacy risk tier to default capabilities when none are declared.
func DefaultCapabilitiesForRisk(risk Risk) []ToolCapability {
	switch risk {
	case RiskRead:
		return []ToolCapability{CapFSRead}
	case RiskWrite:
		return []ToolCapability{CapFSWrite}
	case RiskExec:
		return []ToolCapability{CapExec}
	default:
		return []ToolCapability{CapFSRead}
	}
}

// CreateRiskPolicy creates an ApprovalPolicy backed by an auto-approved Risk allowlist.
func CreateRiskPolicy(autoApprove ...Risk) ApprovalPolicy {
	if len(autoApprove) == 0 {
		autoApprove = []Risk{RiskRead}
	}
	allowed := make(map[Risk]struct{}, len(autoApprove))
	for _, r := range autoApprove {
		allowed[r] = struct{}{}
	}
	return ApprovalPolicyFunc(func(_ context.Context, req PolicyRequest) (PolicyDecision, error) {
		if _, ok := allowed[req.Risk]; ok {
			return PolicyDecision{Action: PolicyAllow}, nil
		}
		return PolicyDecision{Action: PolicyAsk, ScopeKey: "tool:" + req.Tool}, nil
	})
}

// CapabilityPolicyOptions configures CreateCapabilityPolicy.
type CapabilityPolicyOptions struct {
	Allow    []ToolCapability
	Deny     []ToolCapability
	ScopeKey func(PolicyRequest) string
}

// CreateCapabilityPolicy enforces capability allow/deny rules, failing closed to ask.
func CreateCapabilityPolicy(opts CapabilityPolicyOptions) ApprovalPolicy {
	allow := make(map[string]struct{}, len(opts.Allow))
	for _, c := range opts.Allow {
		allow[c] = struct{}{}
	}
	deny := make(map[string]struct{}, len(opts.Deny))
	for _, c := range opts.Deny {
		deny[c] = struct{}{}
	}
	scopeFn := opts.ScopeKey
	if scopeFn == nil {
		scopeFn = func(req PolicyRequest) string { return "tool:" + req.Tool }
	}
	return ApprovalPolicyFunc(func(_ context.Context, req PolicyRequest) (PolicyDecision, error) {
		var denied []string
		for _, c := range req.Capabilities {
			if _, isDenied := deny[c]; isDenied {
				denied = append(denied, c)
			}
		}
		if len(denied) > 0 {
			return PolicyDecision{
				Action: PolicyDeny,
				Reason: "Capability denied by policy: " + strings.Join(denied, ", "),
			}, nil
		}
		allAllowed := len(req.Capabilities) > 0
		for _, c := range req.Capabilities {
			if _, ok := allow[c]; !ok {
				allAllowed = false
				break
			}
		}
		if allAllowed {
			return PolicyDecision{Action: PolicyAllow}, nil
		}
		return PolicyDecision{Action: PolicyAsk, ScopeKey: scopeFn(req)}, nil
	})
}

// ComposePolicies combines policies in strict fail-closed order: empty asks, deny wins immediately,
// first ask wins, and allow requires unanimous agreement.
func ComposePolicies(policies ...ApprovalPolicy) ApprovalPolicy {
	return ApprovalPolicyFunc(func(ctx context.Context, req PolicyRequest) (PolicyDecision, error) {
		if len(policies) == 0 {
			return PolicyDecision{Action: PolicyAsk, ScopeKey: "tool:" + req.Tool}, nil
		}
		var firstAsk *PolicyDecision
		for _, p := range policies {
			dec, err := p.Evaluate(ctx, req)
			if err != nil {
				return PolicyDecision{}, err
			}
			if dec.Action == PolicyDeny {
				return dec, nil
			}
			if dec.Action == PolicyAsk && firstAsk == nil {
				cp := dec
				firstAsk = &cp
			}
		}
		if firstAsk != nil {
			return *firstAsk, nil
		}
		return PolicyDecision{Action: PolicyAllow}, nil
	})
}

// CreateNonInteractiveChildPolicy downgrades any "ask" decision to "deny" for non-interactive child sessions.
func CreateNonInteractiveChildPolicy(parent ApprovalPolicy) ApprovalPolicy {
	return ApprovalPolicyFunc(func(ctx context.Context, req PolicyRequest) (PolicyDecision, error) {
		dec, err := parent.Evaluate(ctx, req)
		if err != nil {
			return PolicyDecision{
				Action: PolicyDeny,
				Reason: "Approval policy error: " + err.Error(),
			}, nil
		}
		if dec.Action == PolicyAsk {
			reason := dec.Reason
			if reason == "" {
				reason = fmt.Sprintf("Tool %q requires interactive approval and cannot run in a background subagent.", req.Tool)
			}
			return PolicyDecision{Action: PolicyDeny, Reason: reason}, nil
		}
		return dec, nil
	})
}
