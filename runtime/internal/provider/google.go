package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/mzyas/albiagent/runtime/internal/fsutil"
	"github.com/mzyas/albiagent/runtime/internal/types"
	"github.com/mzyas/albiagent/runtime/internal/vault"
)

const googleMaxToolID = 64

// GoogleCompat configures Google Generative AI (`streamGenerateContent`) wire behavior.
type GoogleCompat struct {
	SchemaField     string // "parametersJsonSchema" (default) | "parameters"
	IncludeThoughts *bool
	ThinkingBudget  *int
	ThinkingLevel   string
}

// GoogleModelOverride configures per-model overrides for GoogleProvider.
type GoogleModelOverride struct {
	MaxTokens *int
	Headers   types.ProviderHeaders
	Compat    GoogleCompat
}

// GoogleOptions configures GoogleProvider.
type GoogleOptions struct {
	ID             string
	APIKey         string
	Auth           types.ProviderAuthMode
	BaseURL        string
	Model          string
	Headers        types.ProviderHeaders
	Compat         GoogleCompat
	ModelOverrides map[string]GoogleModelOverride
	HTTPClient     *http.Client
}

// GoogleContent represents a single user/model turn in Gemini generateContent format.
type GoogleContent struct {
	Role  string           `json:"role"`
	Parts []map[string]any `json:"parts"`
}

// GoogleProvider implements the google-generative-ai SSE protocol using stdlib net/http.
type GoogleProvider struct {
	id             string
	defaultModel   string
	baseURL        string
	apiKey         string
	auth           types.ProviderAuthMode
	headers        types.ProviderHeaders
	compat         GoogleCompat
	modelOverrides map[string]GoogleModelOverride
	client         *http.Client
}

// NewGoogleProvider constructs a GoogleProvider.
func NewGoogleProvider(opts GoogleOptions) *GoogleProvider {
	id := opts.ID
	if id == "" {
		id = "google"
	}
	model := opts.Model
	if model == "" {
		model = types.GoogleDefaultModel
	}
	baseURL := opts.BaseURL
	if baseURL == "" {
		baseURL = types.GoogleDefaultBaseURL
	}
	auth := opts.Auth
	if auth == "" {
		auth = types.AuthModeAPIKey
	}
	return &GoogleProvider{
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

func (p *GoogleProvider) ID() string           { return p.id }
func (p *GoogleProvider) DefaultModel() string { return p.defaultModel }

func (p *GoogleProvider) effectiveCompat(model string) (GoogleCompat, *GoogleModelOverride) {
	var ov *GoogleModelOverride
	compat := p.compat
	if p.modelOverrides != nil {
		if m, ok := p.modelOverrides[model]; ok {
			ov = &m
			if m.Compat.SchemaField != "" {
				compat.SchemaField = m.Compat.SchemaField
			}
			if m.Compat.IncludeThoughts != nil {
				compat.IncludeThoughts = m.Compat.IncludeThoughts
			}
			if m.Compat.ThinkingBudget != nil {
				compat.ThinkingBudget = m.Compat.ThinkingBudget
			}
			if m.Compat.ThinkingLevel != "" {
				compat.ThinkingLevel = m.Compat.ThinkingLevel
			}
		}
	}
	return compat, ov
}

func (p *GoogleProvider) RunTurn(ctx context.Context, req types.TurnRequest, onEvent func(types.StreamEvent)) (types.TurnResult, error) {
	compat, ov := p.effectiveCompat(req.Model)
	maxTokens := req.MaxTokens
	if maxTokens == nil && ov != nil {
		maxTokens = ov.MaxTokens
	}
	body := BuildGoogleParams(req, BuildGoogleParamsOptions{
		Provider:  p.id,
		Compat:    compat,
		MaxTokens: maxTokens,
	})
	bodyBytes, err := fsutil.MarshalJSONNoEscape(body)
	if err != nil {
		return types.TurnResult{}, err
	}
	endpoint, err := BuildGoogleStreamURL(p.baseURL, req.Model)
	if err != nil {
		return types.TurnResult{}, err
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes))
	if err != nil {
		return types.TurnResult{}, err
	}
	httpReq.Header.Set("content-type", "application/json")
	httpReq.Header.Set("accept", "text/event-stream")
	switch p.auth {
	case types.AuthModeNone:
		// No auth header
	case types.AuthModeBearer:
		if p.apiKey != "" {
			httpReq.Header.Set("authorization", "Bearer "+p.apiKey)
		}
	default:
		if p.apiKey != "" {
			httpReq.Header.Set("x-goog-api-key", p.apiKey)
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
			return types.TurnResult{}, fmt.Errorf("Google API error (%d): %s", resp.StatusCode, detail)
		}
		return types.TurnResult{}, fmt.Errorf("Google API error (%d).", resp.StatusCode)
	}

	var textBuf strings.Builder
	var finishReason string
	var inputTokens, outputTokens int
	var cacheRead *int
	callSeq := 0
	var calls []types.ContentPart
	var nativeParts googleNativeParts
	sawCandidate := false
	promptBlocked := false

	err = ParseSSEData(ctx, resp.Body, DefaultMaxSSEEventBytes, func(_ string, raw string) error {
		if raw == "[DONE]" {
			return nil
		}
		var chunk struct {
			Error *struct {
				Message string `json:"message"`
			} `json:"error"`
			UsageMetadata *struct {
				PromptTokenCount        *int `json:"promptTokenCount"`
				CandidatesTokenCount    *int `json:"candidatesTokenCount"`
				ThoughtsTokenCount      *int `json:"thoughtsTokenCount"`
				CachedContentTokenCount *int `json:"cachedContentTokenCount"`
			} `json:"usageMetadata"`
			PromptFeedback *struct {
				BlockReason string `json:"blockReason"`
			} `json:"promptFeedback"`
			Candidates []struct {
				FinishReason string `json:"finishReason"`
				Content      *struct {
					Parts []map[string]any `json:"parts"`
				} `json:"content"`
			} `json:"candidates"`
		}
		if err := json.Unmarshal([]byte(raw), &chunk); err != nil {
			return err
		}
		if chunk.Error != nil && chunk.Error.Message != "" {
			return fmt.Errorf("%s", chunk.Error.Message)
		}
		if chunk.UsageMetadata != nil {
			if chunk.UsageMetadata.PromptTokenCount != nil {
				inputTokens = *chunk.UsageMetadata.PromptTokenCount
			}
			cand := 0
			if chunk.UsageMetadata.CandidatesTokenCount != nil {
				cand = *chunk.UsageMetadata.CandidatesTokenCount
			}
			thoughts := 0
			if chunk.UsageMetadata.ThoughtsTokenCount != nil {
				thoughts = *chunk.UsageMetadata.ThoughtsTokenCount
			}
			if cand+thoughts > 0 {
				outputTokens = cand + thoughts
			}
			if chunk.UsageMetadata.CachedContentTokenCount != nil {
				v := *chunk.UsageMetadata.CachedContentTokenCount
				cacheRead = &v
			}
		}
		if chunk.PromptFeedback != nil && chunk.PromptFeedback.BlockReason != "" {
			promptBlocked = true
		}
		if len(chunk.Candidates) == 0 {
			return nil
		}
		sawCandidate = true
		cand := chunk.Candidates[0]
		if cand.FinishReason != "" {
			finishReason = cand.FinishReason
		}
		if cand.Content == nil {
			return nil
		}
		for _, rawPart := range cand.Content.Parts {
			nativeParts.add(cloneMap(rawPart))
			if txt, ok := rawPart["text"].(string); ok && txt != "" {
				if thought, _ := rawPart["thought"].(bool); thought {
					onEvent(types.StreamEvent{Type: types.StreamReasoningDelta, Text: txt})
				} else {
					textBuf.WriteString(txt)
					onEvent(types.StreamEvent{Type: types.StreamTextDelta, Text: txt})
				}
			}
			if fc, ok := rawPart["functionCall"].(map[string]any); ok && fc != nil {
				if name, ok := fc["name"].(string); ok && name != "" {
					id, _ := fc["id"].(string)
					if id == "" {
						callSeq++
						id = fmt.Sprintf("gemini_call_%d", callSeq)
					}
					argsAny := fc["args"]
					if argsAny == nil {
						argsAny = map[string]any{}
					}
					argsBytes, _ := fsutil.MarshalJSONNoEscape(argsAny)
					calls = append(calls, types.ContentPart{
						Type:  "tool_call",
						ID:    id,
						Name:  name,
						Input: argsBytes,
					})
				}
			}
		}
		return nil
	})
	if err != nil {
		return types.TurnResult{}, err
	}
	// A blocked prompt is answered with the block reason alone: there is no candidate to finish.
	if finishReason == "" && !(promptBlocked && !sawCandidate) {
		return types.TurnResult{}, truncatedStreamError(ctx, "Google", "a finishReason")
	}

	content := make([]types.ContentPart, 0, 1+len(calls))
	if text := textBuf.String(); text != "" {
		content = append(content, types.ContentPart{Type: "text", Text: text})
	}
	content = append(content, calls...)

	var native *types.NativePayload
	if len(nativeParts.parts) > 0 {
		payloadBytes, _ := fsutil.MarshalJSONNoEscape(nativeParts.parts)
		native = &types.NativePayload{
			Provider: p.id,
			Model:    req.Model,
			API:      string(types.WireAPIGoogleGenerativeAI),
			Payload:  payloadBytes,
		}
	}

	return types.TurnResult{
		Message: types.Message{
			Role:    "assistant",
			Content: content,
			Native:  native,
		},
		StopReason: mapGoogleFinishReason(finishReason, len(calls) > 0),
		Usage: types.Usage{
			InputTokens:     inputTokens,
			OutputTokens:    outputTokens,
			CacheReadTokens: cacheRead,
		},
	}, nil
}

// BuildGoogleStreamURL constructs the Gemini SSE streaming endpoint URL while preserving query params.
func BuildGoogleStreamURL(baseURL, model string) (string, error) {
	u, err := url.Parse(baseURL)
	if err != nil {
		return "", err
	}
	cleanModel := strings.TrimPrefix(model, "models/")
	basePath := strings.TrimRight(u.Path, "/")
	u.Path = basePath + "/models/" + url.PathEscape(cleanModel) + ":streamGenerateContent"
	q := u.Query()
	q.Set("alt", "sse")
	u.RawQuery = q.Encode()
	return u.String(), nil
}

// BuildGoogleParamsOptions configures BuildGoogleParams.
type BuildGoogleParamsOptions struct {
	Provider  string
	Compat    GoogleCompat
	MaxTokens *int
}

// BuildGoogleParams builds the pure request payload for google-generative-ai.
func BuildGoogleParams(req types.TurnRequest, opts BuildGoogleParamsOptions) map[string]any {
	schemaField := opts.Compat.SchemaField
	if schemaField == "" {
		schemaField = "parametersJsonSchema"
	}
	thinkingConfig := map[string]any{}
	if opts.Compat.IncludeThoughts != nil {
		thinkingConfig["includeThoughts"] = *opts.Compat.IncludeThoughts
	}
	if opts.Compat.ThinkingBudget != nil {
		thinkingConfig["thinkingBudget"] = *opts.Compat.ThinkingBudget
	}
	if opts.Compat.ThinkingLevel != "" {
		thinkingConfig["thinkingLevel"] = strings.ToUpper(opts.Compat.ThinkingLevel)
	}

	generationConfig := map[string]any{}
	maxTokens := opts.MaxTokens
	if maxTokens == nil {
		maxTokens = req.MaxTokens
	}
	if maxTokens != nil {
		generationConfig["maxOutputTokens"] = *maxTokens
	}
	if len(thinkingConfig) > 0 {
		generationConfig["thinkingConfig"] = thinkingConfig
	}

	providerID := opts.Provider
	if providerID == "" {
		providerID = "google"
	}
	params := map[string]any{
		"contents": ToGoogleContents(req.Messages, req.Model, providerID),
	}
	if req.System != "" {
		params["systemInstruction"] = map[string]any{
			"parts": []map[string]any{{"text": req.System}},
		}
	}
	if len(req.Tools) > 0 {
		decls := make([]map[string]any, len(req.Tools))
		for i, t := range req.Tools {
			decls[i] = map[string]any{
				"name":        t.Name,
				"description": t.Description,
				schemaField:   t.InputSchema,
			}
		}
		params["tools"] = []map[string]any{
			{"functionDeclarations": decls},
		}
	}
	if len(generationConfig) > 0 {
		params["generationConfig"] = generationConfig
	}
	return params
}

// ToGoogleContents converts neutral history into Gemini Content items.
func ToGoogleContents(messages []types.Message, model, providerID string) []GoogleContent {
	if providerID == "" {
		providerID = "google"
	}
	target := HistoryTarget{
		Provider: providerID,
		Model:    model,
		API:      string(types.WireAPIGoogleGenerativeAI),
	}
	history := NormalizeHistory(messages, target, googleMaxToolID)
	callNames := make(map[string]string)
	callHasWireID := make(map[string]bool)
	out := make([]GoogleContent, 0, len(history))

	for _, m := range history {
		if m.Role == "assistant" {
			var toolCalls []types.ContentPart
			for _, p := range m.Content {
				if p.Type == "tool_call" {
					toolCalls = append(toolCalls, p)
				}
			}
			if m.Native != nil && ReplaysNatively(m, target) && len(m.Native.Payload) > 0 {
				var nativeParts []map[string]any
				if err := json.Unmarshal(m.Native.Payload, &nativeParts); err == nil && len(nativeParts) > 0 {
					var nativeCalls []map[string]any
					for _, np := range nativeParts {
						if fc, ok := np["functionCall"].(map[string]any); ok && fc != nil {
							nativeCalls = append(nativeCalls, fc)
						}
					}
					for i, call := range toolCalls {
						callNames[call.ID] = call.Name
						hasID := false
						if i < len(nativeCalls) {
							if s, ok := nativeCalls[i]["id"].(string); ok && s != "" {
								hasID = true
							}
						}
						callHasWireID[call.ID] = hasID
					}
					out = append(out, GoogleContent{Role: "model", Parts: nativeParts})
					continue
				}
			}

			var parts []map[string]any
			for _, p := range m.Content {
				switch p.Type {
				case "text":
					if p.Text != "" {
						parts = append(parts, map[string]any{"text": p.Text})
					}
				case "tool_call":
					callNames[p.ID] = p.Name
					callHasWireID[p.ID] = true
					args := decodeGoogleArgs(p.Input)
					parts = append(parts, map[string]any{
						"functionCall": map[string]any{
							"id":   p.ID,
							"name": p.Name,
							"args": args,
						},
					})
				}
			}
			if len(parts) > 0 {
				out = append(out, GoogleContent{Role: "model", Parts: parts})
			}
			continue
		}

		var parts []map[string]any
		for _, p := range m.Content {
			switch p.Type {
			case "tool_result":
				images, rejected := ExtractToolResultImages(p.Parts)
				var textSegments []string
				if p.Content != "" {
					textSegments = append(textSegments, p.Content)
				}
				textSegments = append(textSegments, rejected...)
				textBody := strings.Join(textSegments, "\n")

				fnName := callNames[p.CallID]
				if fnName == "" {
					fnName = "tool"
				}
				respPayload := map[string]any{"output": textBody}
				if p.IsError != nil && *p.IsError {
					respPayload = map[string]any{"error": textBody}
				}
				fnResp := map[string]any{
					"name":     fnName,
					"response": respPayload,
				}
				if callHasWireID[p.CallID] {
					fnResp["id"] = p.CallID
				}
				parts = append(parts, map[string]any{"functionResponse": fnResp})
				for _, img := range images {
					parts = append(parts, map[string]any{
						"inlineData": map[string]any{
							"mimeType": img.MimeType,
							"data":     img.Data,
						},
					})
				}
			case "text":
				if p.Text != "" {
					parts = append(parts, map[string]any{"text": p.Text})
				}
			case "image":
				img, reason, ok := ValidateImagePart(p.MimeType, p.Data)
				if ok {
					parts = append(parts, map[string]any{
						"inlineData": map[string]any{
							"mimeType": img.MimeType,
							"data":     img.Data,
						},
					})
				} else {
					parts = append(parts, map[string]any{"text": fmt.Sprintf("[omitted image: %s]", reason)})
				}
			}
		}
		if len(parts) == 0 {
			continue
		}
		if len(out) > 0 && out[len(out)-1].Role == "user" {
			out[len(out)-1].Parts = append(out[len(out)-1].Parts, parts...)
		} else {
			out = append(out, GoogleContent{Role: "user", Parts: parts})
		}
	}
	return out
}

func decodeGoogleArgs(raw json.RawMessage) map[string]any {
	if len(raw) == 0 {
		return map[string]any{}
	}
	var val any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&val); err != nil {
		return map[string]any{}
	}
	if obj, ok := val.(map[string]any); ok && obj != nil {
		return obj
	}
	if val == nil {
		return map[string]any{"value": map[string]any{}}
	}
	return map[string]any{"value": val}
}

func cloneMap(in map[string]any) map[string]any {
	b, err := fsutil.MarshalJSONNoEscape(in)
	if err != nil {
		return in
	}
	var out map[string]any
	if err := json.Unmarshal(b, &out); err != nil {
		return in
	}
	return out
}

func isSimpleGoogleTextPart(part map[string]any) bool {
	if _, ok := part["text"].(string); !ok {
		return false
	}
	for k, v := range part {
		if k == "text" {
			continue
		}
		if k == "thought" {
			if _, ok := v.(bool); ok {
				continue
			}
		}
		return false
	}
	return true
}

// googleNativeParts collects the model's parts as they stream in, merging adjacent plain text parts.
type googleNativeParts struct {
	parts []map[string]any
	// The text being merged into parts[merging-1]; rebuilding that string for every chunk would be
	// quadratic in the length of the answer.
	text    strings.Builder
	merging int
}

func (g *googleNativeParts) add(next map[string]any) {
	if n := len(g.parts); n > 0 {
		prev := g.parts[n-1]
		prevThought, _ := prev["thought"].(bool)
		nextThought, _ := next["thought"].(bool)
		if isSimpleGoogleTextPart(prev) && isSimpleGoogleTextPart(next) && prevThought == nextThought {
			if g.merging != n {
				g.text.Reset()
				g.text.WriteString(prev["text"].(string))
				g.merging = n
			}
			g.text.WriteString(next["text"].(string))
			prev["text"] = g.text.String()
			return
		}
	}
	g.parts = append(g.parts, next)
}

func mapGoogleFinishReason(reason string, hasToolCall bool) types.StopReason {
	if hasToolCall {
		return types.StopReasonToolUse
	}
	switch reason {
	case "STOP":
		return types.StopReasonEndTurn
	case "MAX_TOKENS":
		return types.StopReasonMaxTokens
	case "SAFETY", "RECITATION", "BLOCKLIST", "PROHIBITED_CONTENT", "SPII":
		return types.StopReasonRefusal
	default:
		return types.StopReasonOther
	}
}

func googleCompatFromVault(c vault.ProviderCompat) GoogleCompat {
	return GoogleCompat{
		SchemaField:     c.SchemaField,
		IncludeThoughts: c.IncludeThoughts,
		ThinkingBudget:  c.ThinkingBudget,
		ThinkingLevel:   c.ThinkingLevel,
	}
}
