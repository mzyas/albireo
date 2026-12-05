// Package provider implements history normalization, media validation,
// SSE streaming parsers, four vendor wire adapters, ScriptedProvider, and vault-backed ProviderRegistry.
package provider

import (
	"bytes"
	"encoding/json"
	"regexp"
	"strconv"
	"strings"

	"github.com/mzyas/albiagent/runtime/internal/fsutil"
	"github.com/mzyas/albiagent/runtime/internal/types"
)

// MissingResultText is synthesized when an assistant tool_call lacks a recorded tool_result.
const MissingResultText = "No result was recorded for this tool call."

var sanitizeCallIDRe = regexp.MustCompile(`[^a-zA-Z0-9_-]`)

// HistoryTarget identifies the provider, model, and wire API a normalized history targets.
type HistoryTarget struct {
	Provider string
	Model    string
	API      string
}

// ReplaysNatively reports whether m carries a native payload produced by the exact target.
func ReplaysNatively(m types.Message, target HistoryTarget) bool {
	return m.Role == "assistant" &&
		m.Native != nil &&
		m.Native.Provider == target.Provider &&
		m.Native.Model == target.Model &&
		m.Native.API == target.API
}

func missingResult(callID string) types.ContentPart {
	isErr := true
	return types.ContentPart{
		Type:    "tool_result",
		CallID:  callID,
		Content: MissingResultText,
		IsError: &isErr,
	}
}

// NormalizeHistory produces a safe, provider-neutral message slice ready for wire conversion.
func NormalizeHistory(messages []types.Message, target HistoryTarget, maxIDLength int) []types.Message {
	if maxIDLength <= 0 {
		maxIDLength = 64
	}
	idMap := make(map[string]string)
	used := make(map[string]struct{})

	reserve := func(id string) {
		idMap[id] = id
		used[id] = struct{}{}
	}
	mapID := func(id string) string {
		if known, ok := idMap[id]; ok {
			return known
		}
		base := sanitizeCallIDRe.ReplaceAllString(id, "_")
		if len(base) > maxIDLength {
			base = base[:maxIDLength]
		}
		if base == "" {
			base = "call"
		}
		candidate := base
		n := 1
		for {
			if _, exists := used[candidate]; !exists {
				break
			}
			n++
			suffix := "_" + strconv.Itoa(n)
			prefixLen := maxIDLength - len(suffix)
			if prefixLen < 0 {
				prefixLen = 0
			}
			prefix := base
			if len(prefix) > prefixLen {
				prefix = prefix[:prefixLen]
			}
			candidate = prefix + suffix
		}
		used[candidate] = struct{}{}
		idMap[id] = candidate
		return candidate
	}

	out := make([]types.Message, 0, len(messages))
	var pending []string

	flushPending := func() {
		if len(pending) == 0 {
			pending = nil
			return
		}
		filled := make([]types.ContentPart, len(pending))
		for i, id := range pending {
			filled[i] = missingResult(id)
		}
		out = append(out, types.Message{Role: "user", Content: filled})
		pending = nil
	}

	for _, raw := range messages {
		parts := make([]types.ContentPart, 0, len(raw.Content))
		for _, p := range raw.Content {
			if p.Type == "text" && strings.TrimSpace(p.Text) == "" {
				continue
			}
			parts = append(parts, p)
		}
		m := raw
		m.Content = parts

		if m.Role == "assistant" {
			flushPending()
			if len(parts) == 0 {
				continue
			}
			native := ReplaysNatively(m, target)
			content := make([]types.ContentPart, len(parts))
			var ids []string
			for i, p := range parts {
				if p.Type != "tool_call" {
					content[i] = p
					continue
				}
				if native {
					reserve(p.ID)
					content[i] = p
					ids = append(ids, p.ID)
				} else {
					cp := p
					cp.ID = mapID(p.ID)
					content[i] = cp
					ids = append(ids, cp.ID)
				}
			}
			if len(ids) > 0 {
				pending = ids
			} else {
				pending = nil
			}
			m.Content = content
			out = append(out, m)
			continue
		}

		var results []types.ContentPart
		var rest []types.ContentPart
		for _, p := range parts {
			if p.Type == "tool_result" {
				results = append(results, p)
			} else {
				rest = append(rest, p)
			}
		}

		if len(pending) > 0 {
			wanted := make(map[string]struct{}, len(pending))
			for _, id := range pending {
				wanted[id] = struct{}{}
			}
			byID := make(map[string]types.ContentPart, len(results))
			for _, r := range results {
				id := r.CallID
				if mapped, ok := idMap[r.CallID]; ok {
					id = mapped
				}
				if _, isWanted := wanted[id]; isWanted {
					if _, already := byID[id]; !already {
						cp := r
						cp.CallID = id
						byID[id] = cp
					}
				}
			}
			combined := make([]types.ContentPart, 0, len(pending)+len(rest))
			for _, id := range pending {
				if res, ok := byID[id]; ok {
					combined = append(combined, res)
				} else {
					combined = append(combined, missingResult(id))
				}
			}
			combined = append(combined, rest...)
			pending = nil
			m.Content = combined
			out = append(out, m)
		} else if len(rest) > 0 {
			m.Content = rest
			out = append(out, m)
		}
	}

	flushPending()
	return out
}

// ParseToolArgs parses streamed JSON tool arguments; invalid JSON becomes an explicit marker
// object so downstream schema validation rejects it cleanly.
func ParseToolArgs(raw string) json.RawMessage {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return json.RawMessage(`{}`)
	}
	if json.Valid([]byte(trimmed)) {
		return json.RawMessage(trimmed)
	}
	b, err := fsutil.MarshalJSONNoEscape(map[string]string{"__invalid_json": raw})
	if err != nil {
		return json.RawMessage(`{"__invalid_json":"invalid json"}`)
	}
	return json.RawMessage(b)
}

func compactJSONString(raw json.RawMessage) string {
	if len(bytes.TrimSpace(raw)) == 0 {
		return "{}"
	}
	var buf bytes.Buffer
	if err := json.Compact(&buf, raw); err == nil {
		return buf.String()
	}
	return string(raw)
}
