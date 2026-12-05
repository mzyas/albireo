package core

import (
	"encoding/json"
	"strings"

	"github.com/mzyas/albiagent/runtime/internal/types"
)

// UnfinishedToolText is synthesized on session reload if the process exited mid-tool.
const UnfinishedToolText = "The session ended before this tool call finished, so it has no result."

// EventsFromHistory rebuilds non-transient KernelEvents from persisted conversation history.
func EventsFromHistory(history []types.Message, riskOf func(tool string) Risk) []KernelEvent {
	var out []KernelEvent
	type openCall struct {
		id   string
		name string
	}
	var openOrder []openCall
	openNames := make(map[string]string)

	for _, m := range history {
		var textBuf strings.Builder
		for _, p := range m.Content {
			if p.Type == "text" {
				textBuf.WriteString(p.Text)
			}
		}
		text := textBuf.String()

		if m.Kind == "compaction" || m.Kind == "notice" {
			if text != "" {
				out = append(out, KernelEvent{Type: EventNotice, Text: text})
			}
			continue
		}

		if m.Role == "user" {
			if text != "" {
				out = append(out, KernelEvent{Type: EventUser, Text: text})
			} else {
				var imgSummaries []string
				for _, p := range m.Content {
					if p.Type == "image" {
						imgSummaries = append(imgSummaries, "[image: "+p.MimeType+"]")
					}
				}
				if len(imgSummaries) > 0 {
					out = append(out, KernelEvent{Type: EventUser, Text: strings.Join(imgSummaries, " ")})
				}
			}
			for _, p := range m.Content {
				if p.Type != "tool_result" {
					continue
				}
				name := openNames[p.CallID]
				delete(openNames, p.CallID)
				isErr := p.IsError != nil && *p.IsError
				out = append(out, KernelEvent{
					Type:    EventToolResult,
					ID:      p.CallID,
					Name:    name,
					Content: p.Content,
					IsError: isErr,
				})
			}
			continue
		}

		stop := types.StopReasonEndTurn
		var usage types.Usage
		var prov, model string
		if m.Meta != nil {
			if m.Meta.StopReason != "" {
				stop = m.Meta.StopReason
			}
			usage = m.Meta.Usage
			prov = m.Meta.Provider
			model = m.Meta.Model
		}
		if prov == "" && m.Native != nil {
			prov = m.Native.Provider
		}
		if model == "" && m.Native != nil {
			model = m.Native.Model
		}
		out = append(out, KernelEvent{
			Type:       EventAssistantEnd,
			Text:       text,
			StopReason: stop,
			Usage:      usage,
			Provider:   prov,
			Model:      model,
		})
		for _, p := range m.Content {
			if p.Type != "tool_call" {
				continue
			}
			openNames[p.ID] = p.Name
			openOrder = append(openOrder, openCall{id: p.ID, name: p.Name})
			r := RiskUnknown
			if riskOf != nil {
				r = riskOf(p.Name)
			}
			in := p.Input
			if len(in) == 0 {
				in = json.RawMessage(`{}`)
			}
			out = append(out, KernelEvent{
				Type:  EventToolCall,
				ID:    p.ID,
				Name:  p.Name,
				Input: in,
				Risk:  r,
			})
		}
	}

	for _, oc := range openOrder {
		if _, stillOpen := openNames[oc.id]; !stillOpen {
			continue
		}
		out = append(out, KernelEvent{
			Type:    EventToolResult,
			ID:      oc.id,
			Name:    oc.name,
			Content: UnfinishedToolText,
			IsError: true,
		})
	}
	return out
}
