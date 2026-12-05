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

const (
	anthropicMaxToolID          = 64
	anthropicVersionHeader      = "2023-06-01"
	anthropicServerFallbackBeta = "server-side-fallback-2026-07-01"
	anthropicDefaultMaxTokens   = 64000
)

// AnthropicOptions configures AnthropicProvider.
type AnthropicOptions struct {
	ID             string
	APIKey         string
	AuthToken      string
	Auth           types.ProviderAuthMode
	BaseURL        string
	Model          string
	Headers        types.ProviderHeaders
	Compat         AnthropicCompat
	ModelOverrides map[string]AnthropicModelOverride
	Fallbacks      *bool
	Effort         string
	HTTPClient     *http.Client
}

// AnthropicCompat configures Anthropic Messages wire behavior.
type AnthropicCompat struct {
	SupportsEagerToolInputStreaming *bool
	SupportsFallbacks               *bool
	ThinkingMode                    string // "adaptive" (default) | "none"
}

// AnthropicModelOverride configures per-model overrides for AnthropicProvider.
type AnthropicModelOverride struct {
	MaxTokens *int
	Headers   types.ProviderHeaders
	Compat    AnthropicCompat
}

// AnthropicProvider implements the anthropic-messages SSE protocol using stdlib net/http.
type AnthropicProvider struct {
	id             string
	defaultModel   string
	baseURL        string
	apiKey         string
	authToken      string
	auth           types.ProviderAuthMode
	headers        types.ProviderHeaders
	compat         AnthropicCompat
	modelOverrides map[string]AnthropicModelOverride
	fallbacks      bool
	effort         string
	client         *http.Client
}

// NewAnthropicProvider constructs an AnthropicProvider.
func NewAnthropicProvider(opts AnthropicOptions) *AnthropicProvider {
	id := opts.ID
	if id == "" {
		id = "anthropic"
	}
	model := opts.Model
	if model == "" {
		model = types.AnthropicDefaultModel
	}
	baseURL := opts.BaseURL
	if baseURL == "" {
		baseURL = types.AnthropicDefaultBaseURL
	}
	auth := opts.Auth
	if auth == "" {
		if opts.AuthToken != "" {
			auth = types.AuthModeBearer
		} else {
			auth = types.AuthModeAPIKey
		}
	}
	fallbacks := true
	if opts.Fallbacks != nil {
		fallbacks = *opts.Fallbacks
	}
	effort := opts.Effort
	if effort == "" {
		effort = "high"
	}
	return &AnthropicProvider{
		id:             id,
		defaultModel:   model,
		baseURL:        baseURL,
		apiKey:         opts.APIKey,
		authToken:      opts.AuthToken,
		auth:           auth,
		headers:        types.CloneHeaders(opts.Headers),
		compat:         opts.Compat,
		modelOverrides: opts.ModelOverrides,
		fallbacks:      fallbacks,
		effort:         effort,
		client:         httpClientOrDefault(opts.HTTPClient),
	}
}

func (p *AnthropicProvider) ID() string           { return p.id }
func (p *AnthropicProvider) DefaultModel() string { return p.defaultModel }

func (p *AnthropicProvider) effectiveCompat(model string) (AnthropicCompat, *AnthropicModelOverride) {
	var ov *AnthropicModelOverride
	compat := p.compat
	if p.modelOverrides != nil {
		if m, ok := p.modelOverrides[model]; ok {
			ov = &m
			if m.Compat.SupportsEagerToolInputStreaming != nil {
				compat.SupportsEagerToolInputStreaming = m.Compat.SupportsEagerToolInputStreaming
			}
			if m.Compat.SupportsFallbacks != nil {
				compat.SupportsFallbacks = m.Compat.SupportsFallbacks
			}
			if m.Compat.ThinkingMode != "" {
				compat.ThinkingMode = m.Compat.ThinkingMode
			}
		}
	}
	return compat, ov
}

func (p *AnthropicProvider) RunTurn(ctx context.Context, req types.TurnRequest, onEvent func(types.StreamEvent)) (types.TurnResult, error) {
	compat, ov := p.effectiveCompat(req.Model)
	maxTokens := req.MaxTokens
	if maxTokens == nil && ov != nil {
		maxTokens = ov.MaxTokens
	}
	params := BuildAnthropicParams(req, BuildAnthropicParamsOptions{
		Provider:  p.id,
		Compat:    compat,
		Fallbacks: &p.fallbacks,
		Effort:    p.effort,
		MaxTokens: maxTokens,
	})
	params["stream"] = true

	bodyBytes, err := fsutil.MarshalJSONNoEscape(params)
	if err != nil {
		return types.TurnResult{}, err
	}
	endpoint, err := joinEndpointURL(p.baseURL, "/v1/messages")
	if err != nil {
		return types.TurnResult{}, err
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes))
	if err != nil {
		return types.TurnResult{}, err
	}
	httpReq.Header.Set("content-type", "application/json")
	httpReq.Header.Set("accept", "text/event-stream")
	httpReq.Header.Set("anthropic-version", anthropicVersionHeader)

	supportsFallbacks := p.fallbacks
	if compat.SupportsFallbacks != nil {
		supportsFallbacks = *compat.SupportsFallbacks
	}
	if supportsFallbacks {
		httpReq.Header.Set("anthropic-beta", anthropicServerFallbackBeta)
	}

	switch p.auth {
	case types.AuthModeNone:
		// Intentionally omit auth headers.
	case types.AuthModeBearer:
		tok := p.authToken
		if tok == "" {
			tok = p.apiKey
		}
		if tok != "" {
			httpReq.Header.Set("authorization", "Bearer "+tok)
		}
	default:
		if p.authToken != "" {
			httpReq.Header.Set("authorization", "Bearer "+p.authToken)
		} else if p.apiKey != "" {
			httpReq.Header.Set("x-api-key", p.apiKey)
		}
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
			return types.TurnResult{}, fmt.Errorf("Anthropic API error (%d): %s", resp.StatusCode, detail)
		}
		return types.TurnResult{}, fmt.Errorf("Anthropic API error (%d).", resp.StatusCode)
	}

	type accBlock struct {
		typ       string
		id        string
		name      string
		text      strings.Builder
		thinking  strings.Builder
		signature strings.Builder
		inputJSON strings.Builder
		rawStart  json.RawMessage
	}

	var blocks []*accBlock
	ensureBlock := func(idx int) *accBlock {
		for len(blocks) <= idx {
			blocks = append(blocks, &accBlock{})
		}
		return blocks[idx]
	}

	var stopReason string
	var inputTokens, outputTokens int
	var cacheRead *int
	stopped := false

	err = ParseSSEData(ctx, resp.Body, DefaultMaxSSEEventBytes, func(_ string, raw string) error {
		var env struct {
			Type         string          `json:"type"`
			Index        int             `json:"index"`
			ContentBlock json.RawMessage `json:"content_block"`
			Delta        struct {
				Type        string `json:"type"`
				Text        string `json:"text"`
				Thinking    string `json:"thinking"`
				Signature   string `json:"signature"`
				PartialJSON string `json:"partial_json"`
				StopReason  string `json:"stop_reason"`
			} `json:"delta"`
			Message *struct {
				StopReason string `json:"stop_reason"`
				Usage      struct {
					InputTokens          int  `json:"input_tokens"`
					OutputTokens         int  `json:"output_tokens"`
					CacheReadInputTokens *int `json:"cache_read_input_tokens"`
				} `json:"usage"`
			} `json:"message"`
			Usage *struct {
				InputTokens          *int `json:"input_tokens"`
				OutputTokens         int  `json:"output_tokens"`
				CacheReadInputTokens *int `json:"cache_read_input_tokens"`
			} `json:"usage"`
			Error *struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := json.Unmarshal([]byte(raw), &env); err != nil {
			return err
		}
		switch env.Type {
		case "error":
			msg := "Anthropic API stream error."
			if env.Error != nil && env.Error.Message != "" {
				msg = env.Error.Message
			}
			return fmt.Errorf("%s", msg)

		case "message_start":
			if env.Message != nil {
				inputTokens = env.Message.Usage.InputTokens
				if env.Message.Usage.OutputTokens > 0 {
					outputTokens = env.Message.Usage.OutputTokens
				}
				if env.Message.Usage.CacheReadInputTokens != nil {
					v := *env.Message.Usage.CacheReadInputTokens
					cacheRead = &v
				}
				if env.Message.StopReason != "" {
					stopReason = env.Message.StopReason
				}
			}

		case "content_block_start":
			blk := ensureBlock(env.Index)
			blk.rawStart = env.ContentBlock
			var startMeta struct {
				Type     string `json:"type"`
				ID       string `json:"id"`
				Name     string `json:"name"`
				Text     string `json:"text"`
				Thinking string `json:"thinking"`
			}
			if err := json.Unmarshal(env.ContentBlock, &startMeta); err == nil {
				blk.typ = startMeta.Type
				blk.id = startMeta.ID
				blk.name = startMeta.Name
				if startMeta.Text != "" {
					blk.text.WriteString(startMeta.Text)
				}
				if startMeta.Thinking != "" {
					blk.thinking.WriteString(startMeta.Thinking)
				}
			}

		case "content_block_delta":
			blk := ensureBlock(env.Index)
			switch env.Delta.Type {
			case "text_delta":
				if env.Delta.Text != "" {
					blk.text.WriteString(env.Delta.Text)
					onEvent(types.StreamEvent{Type: types.StreamTextDelta, Text: env.Delta.Text})
				}
			case "thinking_delta":
				if env.Delta.Thinking != "" {
					blk.thinking.WriteString(env.Delta.Thinking)
					onEvent(types.StreamEvent{Type: types.StreamReasoningDelta, Text: env.Delta.Thinking})
				}
			case "signature_delta":
				blk.signature.WriteString(env.Delta.Signature)
			case "input_json_delta":
				blk.inputJSON.WriteString(env.Delta.PartialJSON)
			}

		case "message_delta":
			if env.Delta.StopReason != "" {
				stopReason = env.Delta.StopReason
			}
			if env.Usage != nil {
				outputTokens = env.Usage.OutputTokens
				if env.Usage.InputTokens != nil {
					inputTokens = *env.Usage.InputTokens
				}
				if env.Usage.CacheReadInputTokens != nil {
					v := *env.Usage.CacheReadInputTokens
					cacheRead = &v
				}
			}

		case "message_stop":
			stopped = true
		}
		return nil
	})
	if err != nil {
		return types.TurnResult{}, err
	}
	if !stopped {
		return types.TurnResult{}, truncatedStreamError(ctx, "Anthropic", "message_stop")
	}

	content := make([]types.ContentPart, 0, len(blocks))
	nativeBlocks := make([]json.RawMessage, 0, len(blocks))

	for _, blk := range blocks {
		switch blk.typ {
		case "text":
			txt := blk.text.String()
			content = append(content, types.ContentPart{Type: "text", Text: txt})
			b, _ := fsutil.MarshalJSONNoEscape(map[string]any{
				"type": "text",
				"text": txt,
			})
			nativeBlocks = append(nativeBlocks, b)

		case "thinking":
			th := map[string]any{
				"type":     "thinking",
				"thinking": blk.thinking.String(),
			}
			if sig := blk.signature.String(); sig != "" {
				th["signature"] = sig
			}
			b, _ := fsutil.MarshalJSONNoEscape(th)
			nativeBlocks = append(nativeBlocks, b)

		case "tool_use":
			inRaw := ParseToolArgs(blk.inputJSON.String())
			content = append(content, types.ContentPart{
				Type:  "tool_call",
				ID:    blk.id,
				Name:  blk.name,
				Input: inRaw,
			})
			b, _ := fsutil.MarshalJSONNoEscape(map[string]any{
				"type":  "tool_use",
				"id":    blk.id,
				"name":  blk.name,
				"input": json.RawMessage(inRaw),
			})
			nativeBlocks = append(nativeBlocks, b)

		default:
			if len(blk.rawStart) > 0 {
				nativeBlocks = append(nativeBlocks, blk.rawStart)
			}
		}
	}

	nativeJSON, _ := fsutil.MarshalJSONNoEscape(nativeBlocks)
	return types.TurnResult{
		Message: types.Message{
			Role:    "assistant",
			Content: content,
			Native: &types.NativePayload{
				Provider: p.id,
				Model:    req.Model,
				API:      string(types.WireAPIAnthropicMessages),
				Payload:  nativeJSON,
			},
		},
		StopReason: mapAnthropicStop(stopReason),
		Usage: types.Usage{
			InputTokens:     inputTokens,
			OutputTokens:    outputTokens,
			CacheReadTokens: cacheRead,
		},
	}, nil
}

// BuildAnthropicParamsOptions configures BuildAnthropicParams.
type BuildAnthropicParamsOptions struct {
	Provider  string
	Compat    AnthropicCompat
	Fallbacks *bool
	Effort    string
	MaxTokens *int
}

// BuildAnthropicParams builds the pure request payload for anthropic-messages.
func BuildAnthropicParams(req types.TurnRequest, opts BuildAnthropicParamsOptions) map[string]any {
	supportsEager := true
	if opts.Compat.SupportsEagerToolInputStreaming != nil {
		supportsEager = *opts.Compat.SupportsEagerToolInputStreaming
	}
	supportsFallbacks := true
	if opts.Fallbacks != nil {
		supportsFallbacks = *opts.Fallbacks
	}
	if opts.Compat.SupportsFallbacks != nil {
		supportsFallbacks = *opts.Compat.SupportsFallbacks
	}
	thinkingMode := opts.Compat.ThinkingMode
	if thinkingMode == "" {
		thinkingMode = "adaptive"
	}
	effort := opts.Effort
	if effort == "" {
		effort = "high"
	}
	maxTokens := anthropicDefaultMaxTokens
	if opts.MaxTokens != nil {
		maxTokens = *opts.MaxTokens
	} else if req.MaxTokens != nil {
		maxTokens = *req.MaxTokens
	}

	tools := make([]map[string]any, len(req.Tools))
	for i, t := range req.Tools {
		spec := map[string]any{
			"name":         t.Name,
			"description":  t.Description,
			"input_schema": t.InputSchema,
		}
		if supportsEager {
			spec["eager_input_streaming"] = true
		}
		tools[i] = spec
	}

	providerID := opts.Provider
	if providerID == "" {
		providerID = "anthropic"
	}
	params := map[string]any{
		"model":      req.Model,
		"max_tokens": maxTokens,
		"system":     req.System,
		"messages":   ToAnthropicMessages(req.Messages, req.Model, providerID),
		"tools":      tools,
	}
	if thinkingMode == "adaptive" {
		params["thinking"] = map[string]any{"type": "adaptive", "display": "summarized"}
		params["output_config"] = map[string]any{"effort": effort}
	}
	if supportsFallbacks {
		params["fallbacks"] = "default"
	}
	return params
}

// AnthropicWireMessage is one message in an Anthropic Messages API request.
type AnthropicWireMessage struct {
	Role    string            `json:"role"`
	Content []json.RawMessage `json:"content"`
}

// ToAnthropicMessages converts neutral messages into Anthropic Messages wire format,
// merging consecutive user messages and replaying matching native payloads unchanged.
func ToAnthropicMessages(messages []types.Message, model, providerID string) []AnthropicWireMessage {
	if providerID == "" {
		providerID = "anthropic"
	}
	target := HistoryTarget{
		Provider: providerID,
		Model:    model,
		API:      string(types.WireAPIAnthropicMessages),
	}
	normalized := NormalizeHistory(messages, target, anthropicMaxToolID)
	mapped := make([]AnthropicWireMessage, 0, len(normalized))

	for _, m := range normalized {
		if m.Native != nil && ReplaysNatively(m, target) && len(m.Native.Payload) > 0 {
			var rawBlocks []json.RawMessage
			if err := json.Unmarshal(m.Native.Payload, &rawBlocks); err == nil {
				mapped = append(mapped, AnthropicWireMessage{Role: "assistant", Content: rawBlocks})
				continue
			}
		}

		blocks := make([]json.RawMessage, 0, len(m.Content))
		for _, p := range m.Content {
			switch p.Type {
			case "text":
				if p.Text != "" {
					b, _ := fsutil.MarshalJSONNoEscape(map[string]any{"type": "text", "text": p.Text})
					blocks = append(blocks, b)
				}
			case "image":
				img, reason, ok := ValidateImagePart(p.MimeType, p.Data)
				if ok {
					b, _ := fsutil.MarshalJSONNoEscape(map[string]any{
						"type": "image",
						"source": map[string]any{
							"type":       "base64",
							"media_type": img.MimeType,
							"data":       img.Data,
						},
					})
					blocks = append(blocks, b)
				} else {
					b, _ := fsutil.MarshalJSONNoEscape(map[string]any{"type": "text", "text": fmt.Sprintf("[omitted image: %s]", reason)})
					blocks = append(blocks, b)
				}
			case "tool_call":
				input := p.Input
				if len(input) == 0 {
					input = json.RawMessage(`{}`)
				}
				b, _ := fsutil.MarshalJSONNoEscape(map[string]any{
					"type":  "tool_use",
					"id":    p.ID,
					"name":  p.Name,
					"input": json.RawMessage(input),
				})
				blocks = append(blocks, b)
			case "tool_result":
				images, rejected := ExtractToolResultImages(p.Parts)
				type wireToolResultString struct {
					Type      string `json:"type"`
					ToolUseID string `json:"tool_use_id"`
					Content   string `json:"content"`
					IsError   *bool  `json:"is_error,omitempty"`
				}
				type wireToolResultBlocks struct {
					Type      string           `json:"type"`
					ToolUseID string           `json:"tool_use_id"`
					Content   []map[string]any `json:"content"`
					IsError   *bool            `json:"is_error,omitempty"`
				}
				if len(images) == 0 && len(rejected) == 0 {
					b, _ := fsutil.MarshalJSONNoEscape(wireToolResultString{
						Type:      "tool_result",
						ToolUseID: p.CallID,
						Content:   p.Content,
						IsError:   p.IsError,
					})
					blocks = append(blocks, b)
				} else {
					subBlocks := make([]map[string]any, 0, 1+len(images))
					var parts []string
					if p.Content != "" {
						parts = append(parts, p.Content)
					}
					parts = append(parts, rejected...)
					textBody := strings.Join(parts, "\n")
					if textBody != "" {
						subBlocks = append(subBlocks, map[string]any{"type": "text", "text": textBody})
					}
					for _, img := range images {
						subBlocks = append(subBlocks, map[string]any{
							"type": "image",
							"source": map[string]any{
								"type":       "base64",
								"media_type": img.MimeType,
								"data":       img.Data,
							},
						})
					}
					b, _ := fsutil.MarshalJSONNoEscape(wireToolResultBlocks{
						Type:      "tool_result",
						ToolUseID: p.CallID,
						Content:   subBlocks,
						IsError:   p.IsError,
					})
					blocks = append(blocks, b)
				}
			}
		}
		mapped = append(mapped, AnthropicWireMessage{Role: m.Role, Content: blocks})
	}

	out := make([]AnthropicWireMessage, 0, len(mapped))
	for _, msg := range mapped {
		if len(out) > 0 && out[len(out)-1].Role == "user" && msg.Role == "user" {
			out[len(out)-1].Content = append(out[len(out)-1].Content, msg.Content...)
			continue
		}
		copied := make([]json.RawMessage, len(msg.Content))
		copy(copied, msg.Content)
		out = append(out, AnthropicWireMessage{Role: msg.Role, Content: copied})
	}
	return out
}

func mapAnthropicStop(reason string) types.StopReason {
	switch reason {
	case "end_turn":
		return types.StopReasonEndTurn
	case "tool_use":
		return types.StopReasonToolUse
	case "max_tokens":
		return types.StopReasonMaxTokens
	case "refusal":
		return types.StopReasonRefusal
	default:
		return types.StopReasonOther
	}
}

func anthropicCompatFromVault(c vault.ProviderCompat) AnthropicCompat {
	return AnthropicCompat{
		SupportsEagerToolInputStreaming: c.SupportsEagerToolInputStreaming,
		SupportsFallbacks:               c.SupportsFallbacks,
		ThinkingMode:                    c.ThinkingMode,
	}
}
