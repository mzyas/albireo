package core

import (
	"context"
	"math"
	"regexp"
	"strings"

	"github.com/mzyas/albiagent/runtime/internal/types"
)

var multiWSRe = regexp.MustCompile(`\s+`)

// ContextTransformContext provides metadata to pre-LLM context transformations.
type ContextTransformContext struct {
	Provider          string
	Model             string
	Step              int
	Cwd               string
	LastContextTokens int
}

// ContextTransform transforms history messages for one model step without mutating Session.history.
type ContextTransform func(ctx context.Context, messages []types.Message, tctx ContextTransformContext) ([]types.Message, error)

// ConvertToLlm converts internal Message entries (notices, compaction markers) to LLM-ready messages.
type ConvertToLlm func(messages []types.Message) ([]types.Message, error)

// CompactionSummarizer summarizes dropped messages during compaction.
type CompactionSummarizer func(ctx context.Context, messages []types.Message, instructions string) (string, error)

// CompactOptions configures manual Session.Compact.
type CompactOptions struct {
	KeepRecent   *int
	Instructions string
	Summarizer   CompactionSummarizer
}

// CompactResult summarizes the outcome of compaction.
type CompactResult struct {
	Compacted    bool   `json:"compacted"`
	Summary      string `json:"summary"`
	DroppedCount int    `json:"droppedCount"`
	KeptCount    int    `json:"keptCount"`
	NodeID       string `json:"nodeId,omitempty"`
}

// AutoCompactOptions configures automatic compaction thresholds before model calls.
type AutoCompactOptions struct {
	MaxContextTokens   int
	KeepRecent         *int
	MinDroppedMessages *int
	MinDroppedTokens   *int
	Instructions       string
	Summarizer         CompactionSummarizer
}

// AutoCompactCheck holds the decision returned by ShouldAutoCompact.
type AutoCompactCheck struct {
	Trigger         bool
	Cut             int
	DroppedMessages int
	DroppedTokens   int
}

func ceilDiv4(n int) int {
	return int(math.Ceil(float64(n) / 4.0))
}

// EstimateTokens estimates rough token counts across messages (4 chars/token + overhead + 1000/image).
func EstimateTokens(messages []types.Message) int {
	total := 0
	for _, m := range messages {
		total += 4
		for _, p := range m.Content {
			switch p.Type {
			case "text":
				total += ceilDiv4(len([]rune(p.Text)))
			case "image":
				total += 1000
			case "tool_call":
				inputLen := len(p.Input)
				if inputLen == 0 {
					inputLen = 4 // "null"
				}
				total += ceilDiv4(len([]rune(p.Name))+inputLen) + 8
			case "tool_result":
				total += ceilDiv4(len([]rune(p.Content))) + 6
				for _, sub := range p.Parts {
					switch sub.Type {
					case "text":
						total += ceilDiv4(len([]rune(sub.Text)))
					case "image":
						total += 1000
					default:
						total += ceilDiv4(len([]rune(sub.ID))+len([]rune(sub.Summary))) + 8
					}
				}
			}
		}
	}
	return total
}

// DefaultConvertToLlm drops UI-only notices and normalizes compaction checkpoints to user messages.
func DefaultConvertToLlm(messages []types.Message) ([]types.Message, error) {
	out := make([]types.Message, 0, len(messages))
	for _, m := range messages {
		if m.Kind == "notice" {
			continue
		}
		if m.Kind == "compaction" {
			var parts []string
			for _, p := range m.Content {
				if p.Type == "text" {
					parts = append(parts, p.Text)
				}
			}
			joined := strings.Join(parts, "\n")
			if strings.TrimSpace(joined) != "" {
				out = append(out, types.Message{
					Role:    "user",
					Content: []types.ContentPart{{Type: "text", Text: joined}},
				})
			}
			continue
		}
		out = append(out, m)
	}
	return out, nil
}

func msgHasToolCall(m types.Message) bool {
	if m.Role != "assistant" {
		return false
	}
	for _, p := range m.Content {
		if p.Type == "tool_call" {
			return true
		}
	}
	return false
}

func msgHasToolResult(m types.Message) bool {
	if m.Role != "user" {
		return false
	}
	for _, p := range m.Content {
		if p.Type == "tool_result" {
			return true
		}
	}
	return false
}

// FindCompactionCut chooses a split index so messages[:cut] can be compacted without splitting
// an assistant tool_call message from its answering user tool_result message.
func FindCompactionCut(messages []types.Message, keepRecent int) int {
	if keepRecent < 0 {
		keepRecent = 0
	}
	if len(messages) < 2 || len(messages) <= keepRecent {
		return 0
	}
	cut := len(messages) - keepRecent
	// With keepRecent 0 the cut is past the last message, so there is no pair to keep together there.
	for cut > 0 && cut < len(messages) && msgHasToolResult(messages[cut]) && msgHasToolCall(messages[cut-1]) {
		cut--
	}
	if cut == 1 && messages[0].Kind == "compaction" {
		return 0
	}
	return cut
}

// ShouldAutoCompact checks context pressure and minimum droppable gains before triggering compaction.
func ShouldAutoCompact(messages []types.Message, lastContextTokens int, opts AutoCompactOptions) AutoCompactCheck {
	pressure := max(EstimateTokens(messages), lastContextTokens)
	if pressure < opts.MaxContextTokens {
		return AutoCompactCheck{}
	}
	keepRecent := 4
	if opts.KeepRecent != nil {
		keepRecent = *opts.KeepRecent
	}
	cut := FindCompactionCut(messages, keepRecent)
	if cut <= 0 {
		return AutoCompactCheck{}
	}
	dropped := messages[:cut]
	freshDropped := dropped
	if len(dropped) > 0 && dropped[0].Kind == "compaction" {
		freshDropped = dropped[1:]
	}
	droppedMessages := len(freshDropped)
	droppedTokens := EstimateTokens(freshDropped)

	minMsgs := 2
	if opts.MinDroppedMessages != nil {
		minMsgs = max(1, *opts.MinDroppedMessages)
	}
	minTokens := min(opts.MaxContextTokens, max(16, int(math.Floor(float64(opts.MaxContextTokens)*0.1))))
	if opts.MinDroppedTokens != nil {
		minTokens = max(0, *opts.MinDroppedTokens)
	}
	return AutoCompactCheck{
		Trigger:         droppedMessages >= minMsgs && droppedTokens >= minTokens,
		Cut:             cut,
		DroppedMessages: droppedMessages,
		DroppedTokens:   droppedTokens,
	}
}

// FormatCompactionSummary wraps summary text with the standard compaction header.
func FormatCompactionSummary(summary string) string {
	return "[Compacted conversation summary]\n" + strings.TrimSpace(summary)
}

// BuildExtractiveSummary creates a deterministic fallback summary when no model summarizer succeeds.
func BuildExtractiveSummary(messages []types.Message) string {
	var lines []string
	budget := 2000
	for _, m := range messages {
		if budget <= 0 {
			break
		}
		var parts []string
		for _, p := range m.Content {
			switch p.Type {
			case "text":
				if trimmed := strings.TrimSpace(p.Text); trimmed != "" {
					squeezed := multiWSRe.ReplaceAllString(trimmed, " ")
					parts = append(parts, sliceRunes(squeezed, 200))
				}
			case "image":
				parts = append(parts, "[image: "+p.MimeType+"]")
			case "tool_call":
				parts = append(parts, "called "+p.Name)
			case "tool_result":
				if p.IsError != nil && *p.IsError {
					parts = append(parts, "tool error: "+sliceRunes(p.Content, 120))
				} else {
					parts = append(parts, "tool ok")
				}
			}
		}
		if len(parts) == 0 {
			continue
		}
		line := "- " + m.Role + ": " + strings.Join(parts, "; ")
		lines = append(lines, line)
		budget -= len([]rune(line))
	}
	if len(lines) == 0 {
		return "Earlier conversation compacted."
	}
	return strings.Join(lines, "\n")
}

func sliceRunes(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max])
}
