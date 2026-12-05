package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"github.com/mzyas/albiagent/runtime/internal/fsutil"
	"github.com/mzyas/albiagent/runtime/internal/types"
	"github.com/mzyas/albiagent/runtime/internal/vault"
)

const openAIMaxToolID = 40

// OpenAICompletionsCompat configures OpenAI Chat Completions wire behavior.
type OpenAICompletionsCompat struct {
	MaxTokensField                  string // "max_completion_tokens" (default) | "max_tokens"
	SupportsUsageInStreaming        *bool
	SupportsDeveloperRole           *bool
	RequiresNonNullAssistantContent *bool
}

// OpenAIModelOverride configures per-model overrides for OpenAIProvider.
type OpenAIModelOverride struct {
	MaxTokens *int
	Headers   types.ProviderHeaders
	Compat    OpenAICompletionsCompat
}

// OpenAIOptions configures OpenAIProvider.
type OpenAIOptions struct {
	ID             string
	APIKey         string
	Auth           types.ProviderAuthMode
	BaseURL        string
	Model          string
	Headers        types.ProviderHeaders
	Compat         OpenAICompletionsCompat
	ModelOverrides map[string]OpenAIModelOverride
	HTTPClient     *http.Client
}

// OpenAIProvider implements the openai-completions SSE protocol using stdlib net/http.
type OpenAIProvider struct {
	id             string
	defaultModel   string
	baseURL        string
	apiKey         string
	auth           types.ProviderAuthMode
	headers        types.ProviderHeaders
	compat         OpenAICompletionsCompat
	modelOverrides map[string]OpenAIModelOverride
	client         *http.Client
}

// NewOpenAIProvider constructs an OpenAIProvider.
func NewOpenAIProvider(opts OpenAIOptions) *OpenAIProvider {
	id := opts.ID
	if id == "" {
		id = "openai"
	}
	model := opts.Model
	if model == "" {
		model = types.OpenAIDefaultModel
	}
	baseURL := opts.BaseURL
	if baseURL == "" {
		baseURL = types.OpenAIDefaultBaseURL
	}
	auth := opts.Auth
	if auth == "" {
		auth = types.AuthModeAPIKey
	}
	return &OpenAIProvider{
		id:             id,
		defaultModel:   model,
		baseURL:        baseURL,
		apiKey:         opts.APIKey,
		auth:           auth,
		headers:        types.CloneHeaders(opts.Headers),
		compat:         opts.Compat,
		modelOverrides: opts.ModelOverrides,
		client:         httpClientOrDefault(opts.HTTPClient),
	}
}

func (p *OpenAIProvider) ID() string           { return p.id }
func (p *OpenAIProvider) DefaultModel() string { return p.defaultModel }

func (p *OpenAIProvider) effectiveCompat(model string) (OpenAICompletionsCompat, *OpenAIModelOverride) {
	var ov *OpenAIModelOverride
	compat := p.compat
	if p.modelOverrides != nil {
		if m, ok := p.modelOverrides[model]; ok {
			ov = &m
			if m.Compat.MaxTokensField != "" {
				compat.MaxTokensField = m.Compat.MaxTokensField
			}
			if m.Compat.SupportsUsageInStreaming != nil {
				compat.SupportsUsageInStreaming = m.Compat.SupportsUsageInStreaming
			}
			if m.Compat.SupportsDeveloperRole != nil {
				compat.SupportsDeveloperRole = m.Compat.SupportsDeveloperRole
			}
			if m.Compat.RequiresNonNullAssistantContent != nil {
				compat.RequiresNonNullAssistantContent = m.Compat.RequiresNonNullAssistantContent
			}
		}
	}
	return compat, ov
}

func (p *OpenAIProvider) RunTurn(ctx context.Context, req types.TurnRequest, onEvent func(types.StreamEvent)) (types.TurnResult, error) {
	compat, ov := p.effectiveCompat(req.Model)
	maxTokens := req.MaxTokens
	if maxTokens == nil && ov != nil {
		maxTokens = ov.MaxTokens
	}
	params := BuildOpenAIParams(req, BuildOpenAIParamsOptions{
		Provider:  p.id,
		Compat:    compat,
		MaxTokens: maxTokens,
	})

	bodyBytes, err := fsutil.MarshalJSONNoEscape(params)
	if err != nil {
		return types.TurnResult{}, err
	}
	endpoint, err := joinEndpointURL(p.baseURL, "/chat/completions")
	if err != nil {
		return types.TurnResult{}, err
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes))
	if err != nil {
		return types.TurnResult{}, err
	}
	httpReq.Header.Set("content-type", "application/json")
	httpReq.Header.Set("accept", "text/event-stream")
	if p.auth != types.AuthModeNone && p.apiKey != "" {
		httpReq.Header.Set("authorization", "Bearer "+p.apiKey)
	}
	var ovHeaders types.ProviderHeaders
	if ov != nil {
		ovHeaders = ov.Headers
	}
	applyHeaders(httpReq.Header, p.headers, ovHeaders)

	resp, err := p.client.Do(httpReq)
	if err != nil {
		return types.TurnResult{}, err
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		detail := readErrorSnippet(resp.Body, 600)
		if detail != "" {
			return types.TurnResult{}, fmt.Errorf("OpenAI API error (%d): %s", resp.StatusCode, detail)
		}
		return types.TurnResult{}, fmt.Errorf("OpenAI API error (%d).", resp.StatusCode)
	}

	type accCall struct {
		seen bool
		id   string
		name strings.Builder
		args strings.Builder
	}

	var textBuf strings.Builder
	var finishReason string
	var inputTokens, outputTokens int
	var cacheRead *int
	var calls []accCall

	err = ParseSSEData(ctx, resp.Body, DefaultMaxSSEEventBytes, func(_ string, raw string) error {
		if raw == "[DONE]" {
			return nil
		}
		var chunk struct {
			Error *struct {
				Message string `json:"message"`
			} `json:"error"`
			Usage *struct {
				PromptTokens        int `json:"prompt_tokens"`
				CompletionTokens    int `json:"completion_tokens"`
				PromptTokensDetails *struct {
					CachedTokens *int `json:"cached_tokens"`
				} `json:"prompt_tokens_details"`
			} `json:"usage"`
			Choices []struct {
				FinishReason string `json:"finish_reason"`
				Delta        struct {
					Content          string `json:"content"`
					ReasoningContent string `json:"reasoning_content"`
					ToolCalls        []struct {
						Index    int    `json:"index"`
						ID       string `json:"id"`
						Function *struct {
							Name      string `json:"name"`
							Arguments string `json:"arguments"`
						} `json:"function"`
					} `json:"tool_calls"`
				} `json:"delta"`
			} `json:"choices"`
		}
		if err := json.Unmarshal([]byte(raw), &chunk); err != nil {
			return err
		}
		if chunk.Error != nil && chunk.Error.Message != "" {
			return fmt.Errorf("%s", chunk.Error.Message)
		}
		if chunk.Usage != nil {
			inputTokens = chunk.Usage.PromptTokens
			outputTokens = chunk.Usage.CompletionTokens
			if chunk.Usage.PromptTokensDetails != nil && chunk.Usage.PromptTokensDetails.CachedTokens != nil {
				v := *chunk.Usage.PromptTokensDetails.CachedTokens
				cacheRead = &v
			}
		}
		if len(chunk.Choices) == 0 {
			return nil
		}
		ch := chunk.Choices[0]
		if ch.Delta.Content != "" {
			textBuf.WriteString(ch.Delta.Content)
			onEvent(types.StreamEvent{Type: types.StreamTextDelta, Text: ch.Delta.Content})
		}
		if ch.Delta.ReasoningContent != "" {
			onEvent(types.StreamEvent{Type: types.StreamReasoningDelta, Text: ch.Delta.ReasoningContent})
		}
		for _, tc := range ch.Delta.ToolCalls {
			for len(calls) <= tc.Index {
				calls = append(calls, accCall{})
			}
			slot := &calls[tc.Index]
			slot.seen = true
			if tc.ID != "" {
				slot.id = tc.ID
			}
			if tc.Function != nil {
				if tc.Function.Name != "" {
					slot.name.WriteString(tc.Function.Name)
				}
				if tc.Function.Arguments != "" {
					slot.args.WriteString(tc.Function.Arguments)
				}
			}
		}
		if ch.FinishReason != "" {
			finishReason = ch.FinishReason
		}
		return nil
	})
	if err != nil {
		return types.TurnResult{}, err
	}
	// `[DONE]` cannot stand in for this: the TS adapter's SDK consumes it, so neither runtime counts it.
	if finishReason == "" {
		return types.TurnResult{}, truncatedStreamError(ctx, "Chat Completions", "a finish_reason")
	}

	content := make([]types.ContentPart, 0, 1+len(calls))
	if text := textBuf.String(); text != "" {
		content = append(content, types.ContentPart{Type: "text", Text: text})
	}
	for _, c := range calls {
		if !c.seen {
			continue
		}
		content = append(content, types.ContentPart{
			Type:  "tool_call",
			ID:    c.id,
			Name:  c.name.String(),
			Input: ParseToolArgs(c.args.String()),
		})
	}

	return types.TurnResult{
		Message: types.Message{
			Role:    "assistant",
			Content: content,
		},
		StopReason: mapOpenAIFinish(finishReason),
		Usage: types.Usage{
			InputTokens:     inputTokens,
			OutputTokens:    outputTokens,
			CacheReadTokens: cacheRead,
		},
	}, nil
}

// BuildOpenAIParamsOptions configures BuildOpenAIParams.
type BuildOpenAIParamsOptions struct {
	Provider  string
	Compat    OpenAICompletionsCompat
	MaxTokens *int
}

// BuildOpenAIParams builds the pure request payload for openai-completions.
func BuildOpenAIParams(req types.TurnRequest, opts BuildOpenAIParamsOptions) map[string]any {
	maxTokensField := opts.Compat.MaxTokensField
	if maxTokensField == "" {
		maxTokensField = "max_completion_tokens"
	}
	supportsUsage := true
	if opts.Compat.SupportsUsageInStreaming != nil {
		supportsUsage = *opts.Compat.SupportsUsageInStreaming
	}
	tools := make([]map[string]any, len(req.Tools))
	for i, t := range req.Tools {
		tools[i] = map[string]any{
			"type": "function",
			"function": map[string]any{
				"name":        t.Name,
				"description": t.Description,
				"parameters":  t.InputSchema,
			},
		}
	}
	params := map[string]any{
		"model":    req.Model,
		"messages": ToOpenAIMessages(req.System, req.Messages, req.Model, ToOpenAIMessagesOptions{Provider: opts.Provider, Compat: opts.Compat}),
		"tools":    tools,
		"stream":   true,
	}
	if supportsUsage {
		params["stream_options"] = map[string]any{"include_usage": true}
	}
	maxTokens := opts.MaxTokens
	if maxTokens == nil {
		maxTokens = req.MaxTokens
	}
	if maxTokens != nil {
		params[maxTokensField] = *maxTokens
	}
	return params
}

// ToOpenAIMessagesOptions configures ToOpenAIMessages.
type ToOpenAIMessagesOptions struct {
	Provider string
	Compat   OpenAICompletionsCompat
}

// OpenAIWireToolCall represents a tool_call in Chat Completions history.
type OpenAIWireToolCall struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

// OpenAIWireMessage represents one message in OpenAI Chat Completions format.
type OpenAIWireMessage struct {
	Role       string               `json:"role"`
	Content    any                  `json:"content"`
	ToolCalls  []OpenAIWireToolCall `json:"tool_calls,omitempty"`
	ToolCallID string               `json:"tool_call_id,omitempty"`
}

// ToOpenAIMessages converts neutral history into Chat Completions messages.
func ToOpenAIMessages(system string, messages []types.Message, model string, opts ToOpenAIMessagesOptions) []OpenAIWireMessage {
	sysRole := "system"
	if opts.Compat.SupportsDeveloperRole != nil && *opts.Compat.SupportsDeveloperRole {
		sysRole = "developer"
	}
	requireNonNull := opts.Compat.RequiresNonNullAssistantContent != nil && *opts.Compat.RequiresNonNullAssistantContent
	providerID := opts.Provider
	if providerID == "" {
		providerID = "openai"
	}
	out := []OpenAIWireMessage{{Role: sysRole, Content: system}}
	history := NormalizeHistory(messages, HistoryTarget{
		Provider: providerID,
		Model:    model,
		API:      string(types.WireAPIOpenAICompletions),
	}, openAIMaxToolID)

	for _, m := range history {
		if m.Role == "assistant" {
			var textBuf strings.Builder
			var toolCalls []OpenAIWireToolCall
			for _, p := range m.Content {
				if p.Type == "text" {
					textBuf.WriteString(p.Text)
				} else if p.Type == "tool_call" {
					inStr := compactJSONString(p.Input)
					var tc OpenAIWireToolCall
					tc.ID = p.ID
					tc.Type = "function"
					tc.Function.Name = p.Name
					tc.Function.Arguments = inStr
					toolCalls = append(toolCalls, tc)
				}
			}
			var content any
			if t := textBuf.String(); t != "" {
				content = t
			} else if requireNonNull {
				content = ""
			} else {
				content = nil
			}
			out = append(out, OpenAIWireMessage{
				Role:      "assistant",
				Content:   content,
				ToolCalls: toolCalls,
			})
			continue
		}

		var textParts []string
		var images []ValidatedImage
		var userNotes []string
		for _, p := range m.Content {
			switch p.Type {
			case "tool_result":
				extracted, rejected := ExtractToolResultImages(p.Parts)
				content := p.Content
				if len(rejected) > 0 {
					var joined []string
					if content != "" {
						joined = append(joined, content)
					}
					joined = append(joined, rejected...)
					content = strings.Join(joined, "\n")
				}
				out = append(out, OpenAIWireMessage{
					Role:       "tool",
					ToolCallID: p.CallID,
					Content:    content,
				})
				images = append(images, extracted...)
			case "text":
				textParts = append(textParts, p.Text)
			case "image":
				img, reason, ok := ValidateImagePart(p.MimeType, p.Data)
				if ok {
					images = append(images, img)
				} else {
					userNotes = append(userNotes, fmt.Sprintf("[omitted image: %s]", reason))
				}
			}
		}
		var combinedParts []string
		if t := strings.Join(textParts, ""); t != "" {
			combinedParts = append(combinedParts, t)
		}
		combinedParts = append(combinedParts, userNotes...)
		combinedText := strings.Join(combinedParts, "\n")

		if len(images) > 0 {
			userContent := make([]map[string]any, 0, 1+len(images))
			if combinedText != "" {
				userContent = append(userContent, map[string]any{"type": "text", "text": combinedText})
			}
			for _, img := range images {
				userContent = append(userContent, map[string]any{
					"type":      "image_url",
					"image_url": map[string]any{"url": fmt.Sprintf("data:%s;base64,%s", img.MimeType, img.Data)},
				})
			}
			out = append(out, OpenAIWireMessage{Role: "user", Content: userContent})
		} else if combinedText != "" {
			out = append(out, OpenAIWireMessage{Role: "user", Content: combinedText})
		}
	}
	return out
}

func mapOpenAIFinish(reason string) types.StopReason {
	switch reason {
	case "stop":
		return types.StopReasonEndTurn
	case "tool_calls", "function_call":
		return types.StopReasonToolUse
	case "length":
		return types.StopReasonMaxTokens
	case "content_filter":
		return types.StopReasonRefusal
	default:
		return types.StopReasonOther
	}
}

func openAICompatFromVault(c vault.ProviderCompat) OpenAICompletionsCompat {
	return OpenAICompletionsCompat{
		MaxTokensField:                  c.MaxTokensField,
		SupportsUsageInStreaming:        c.SupportsUsageInStreaming,
		SupportsDeveloperRole:           c.SupportsDeveloperRole,
		RequiresNonNullAssistantContent: c.RequiresNonNullAssistantContent,
	}
}
