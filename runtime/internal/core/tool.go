package core

import (
	"context"
	"fmt"
	"maps"

	"github.com/mzyas/albiagent/runtime/internal/types"
)

// ToolConcurrency declares whether adjacent tool calls can execute concurrently.
type ToolConcurrency string

const (
	ConcurrencyParallel   ToolConcurrency = "parallel"
	ConcurrencySequential ToolConcurrency = "sequential"
)

// ToolContext provides execution context, streaming callbacks, and scoped secrets to a tool.
type ToolContext struct {
	Cwd       string
	OnUpdate  func(types.ToolUpdate)
	Resources map[string]any
	Secrets   types.ScopedSecretResolver
	Tasks     TaskHost
}

// Tool is an agent-callable capability validated by JSON Schema and gated by ApprovalPolicy.
type Tool struct {
	Name         string
	Description  string
	InputSchema  map[string]any
	Risk         Risk
	Capabilities []ToolCapability
	Concurrency  ToolConcurrency
	SecretScope  string
	Run          func(ctx context.Context, input map[string]any, tctx ToolContext) (types.ToolOutput, error)
}

// ToolCapabilities returns explicit capabilities or derives defaults from Risk.
func ToolCapabilities(t *Tool) []ToolCapability {
	if len(t.Capabilities) > 0 {
		out := make([]ToolCapability, len(t.Capabilities))
		copy(out, t.Capabilities)
		return out
	}
	return DefaultCapabilitiesForRisk(t.Risk)
}

// ToolConcurrencyOf returns the effective concurrency mode (default sequential).
func ToolConcurrencyOf(t *Tool) ToolConcurrency {
	if t.Concurrency == ConcurrencyParallel {
		return ConcurrencyParallel
	}
	return ConcurrencySequential
}

// ToSpec builds the model-facing ToolSpec (stripping any $schema field).
func ToSpec(t *Tool) types.ToolSpec {
	schema := maps.Clone(t.InputSchema)
	if schema == nil {
		schema = map[string]any{"type": "object", "properties": map[string]any{}}
	} else {
		delete(schema, "$schema")
	}
	return types.ToolSpec{
		Name:        t.Name,
		Description: t.Description,
		InputSchema: schema,
	}
}

// InputString extracts a string field from validated tool input.
func InputString(input map[string]any, key string) string {
	s, _ := input[key].(string)
	return s
}

// InputInt extracts an integer field from validated tool input.
func InputInt(input map[string]any, key string, fallback int) int {
	switch v := input[key].(type) {
	case int:
		return v
	case int64:
		return int(v)
	case float64:
		return int(v)
	default:
		return fallback
	}
}

// InputBool extracts a boolean field from validated tool input.
func InputBool(input map[string]any, key string, fallback bool) bool {
	b, ok := input[key].(bool)
	if !ok {
		return fallback
	}
	return b
}

// CreateArtifactTools constructs the `read_artifact` tool backed by store.
func CreateArtifactTools(store types.ArtifactStore) []*Tool {
	readArtifact := &Tool{
		Name:         "read_artifact",
		Description:  "Read a text slice of a stored artifact by ID (use offset and limit to page through large outputs).",
		Risk:         RiskRead,
		Capabilities: []ToolCapability{CapFSRead},
		Concurrency:  ConcurrencyParallel,
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"id": map[string]any{
					"type":        "string",
					"minLength":   1,
					"description": "Artifact ID from an artifact reference",
				},
				"offset": map[string]any{
					"type":        "integer",
					"minimum":     0,
					"default":     0,
					"description": "Character offset to start reading from",
				},
				"limit": map[string]any{
					"type":        "integer",
					"minimum":     1,
					"maximum":     30000,
					"default":     8000,
					"description": "Maximum characters to return",
				},
			},
			"required":             []string{"id"},
			"additionalProperties": false,
		},
		Run: func(ctx context.Context, input map[string]any, _ ToolContext) (types.ToolOutput, error) {
			id := InputString(input, "id")
			offset := InputInt(input, "offset", 0)
			limit := InputInt(input, "limit", 8000)
			res, found, err := store.ReadText(ctx, id, types.ArtifactReadOptions{
				Offset: &offset,
				Limit:  &limit,
			})
			if err != nil {
				return types.ToolOutput{}, err
			}
			if !found {
				return types.ToolOutput{}, fmt.Errorf("Artifact not found: %s", id)
			}
			end := res.Offset + len([]rune(res.Text))
			header := fmt.Sprintf(
				"[artifact %s (%s, %d bytes) chars %d-%d of %d]",
				res.Meta.ID, res.Meta.MimeType, res.Meta.Bytes, res.Offset, end, res.TotalChars,
			)
			footer := ""
			if res.Truncated {
				footer = fmt.Sprintf("\n…[more available: call read_artifact with offset=%d]", end)
			}
			return types.ToolOutput{Text: header + "\n" + res.Text + footer}, nil
		},
	}
	return []*Tool{readArtifact}
}

// CreateArtifactPack wraps CreateArtifactTools in a mountable CapabilityPack.
func CreateArtifactPack(store types.ArtifactStore) *CapabilityPack {
	return &CapabilityPack{
		ID:          "artifacts",
		Description: "On-demand inspection of offloaded tool output artifacts.",
		Tools:       CreateArtifactTools(store),
		Resources:   map[string]any{"artifacts": store},
	}
}
