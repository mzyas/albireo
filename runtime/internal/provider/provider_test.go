package provider

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/mzyas/albiagent/runtime/internal/types"
	"github.com/mzyas/albiagent/runtime/internal/vault"
)

func TestNormalizeHistoryCollisionsAndOrdering(t *testing.T) {
	id1 := "bad/id!part" + strings.Repeat("a", 50)
	id2 := "bad@id#part" + strings.Repeat("a", 50)
	msgs := []types.Message{
		{
			Role: "assistant",
			Content: []types.ContentPart{
				{Type: "text", Text: "   "},
				{Type: "tool_call", ID: id1, Name: "t1", Input: json.RawMessage(`{}`)},
				{Type: "tool_call", ID: id2, Name: "t2", Input: json.RawMessage(`{}`)},
			},
		},
		{
			Role: "user",
			Content: []types.ContentPart{
				{Type: "text", Text: "follow"},
				{Type: "tool_result", CallID: id2, Content: "r2"},
			},
		},
		{
			Role:    "user",
			Content: []types.ContentPart{{Type: "tool_result", CallID: "stray", Content: "drop-me"}},
		},
	}

	norm := NormalizeHistory(msgs, HistoryTarget{Provider: "openai", Model: "gpt-5", API: "openai-completions"}, 40)
	if len(norm) != 2 {
		t.Fatalf("expected 2 messages (orphan user dropped), got %d", len(norm))
	}
	c1 := norm[0].Content[0].ID
	c2 := norm[0].Content[1].ID
	if len(c1) != 40 || len(c2) != 40 || c1 == c2 || !strings.HasSuffix(c2, "_2") {
		t.Fatalf("unexpected sanitized collision IDs: c1=%q c2=%q", c1, c2)
	}
	// Results placed first in pending call order: c1 (synthesized missing), c2 (mapped r2), then text "follow"
	userParts := norm[1].Content
	if len(userParts) != 3 ||
		userParts[0].Type != "tool_result" || userParts[0].CallID != c1 || userParts[0].Content != MissingResultText ||
		userParts[1].Type != "tool_result" || userParts[1].CallID != c2 || userParts[1].Content != "r2" ||
		userParts[2].Type != "text" || userParts[2].Text != "follow" {
		t.Fatalf("unexpected normalized user parts: %+v", userParts)
	}
}

func TestValidateImagePartRules(t *testing.T) {
	if _, reason, ok := ValidateImagePart("image/svg+xml", "PHN2Zz4="); ok || !strings.Contains(reason, "unsupported MIME") {
		t.Fatalf("expected SVG rejection, got ok=%v reason=%q", ok, reason)
	}
	if _, reason, ok := ValidateImagePart("image/png", "https://evil.example/a.png"); ok || !strings.Contains(reason, "remote URLs") {
		t.Fatalf("expected URL rejection, got ok=%v reason=%q", ok, reason)
	}
	if _, reason, ok := ValidateImagePart("image/png", "data:image/png;base64,AAAA"); ok || !strings.Contains(reason, "data URIs") {
		t.Fatalf("expected data URI rejection, got ok=%v reason=%q", ok, reason)
	}
	huge := base64.StdEncoding.EncodeToString(make([]byte, MaxImageBytes+1))
	if _, reason, ok := ValidateImagePart("image/png", huge); ok || !strings.Contains(reason, "exceeds") {
		t.Fatalf("expected oversize rejection, got ok=%v reason=%q", ok, reason)
	}
	img, _, ok := ValidateImagePart("IMAGE/PNG", "iVBORw0KGgo=")
	if !ok || img.MimeType != "image/png" {
		t.Fatalf("expected valid png accepted, got ok=%v img=%+v", ok, img)
	}
}

func TestParseSSEHugeLineAndCancel(t *testing.T) {
	bigText := strings.Repeat("a", 150*1024)
	stream := fmt.Sprintf(": keepalive\n\ndata: {\"text\":%q}\n\ndata: [DONE]\n\n", bigText)
	var events []string
	err := ParseSSEData(context.Background(), strings.NewReader(stream), DefaultMaxSSEEventBytes, func(_ string, data string) error {
		events = append(events, data)
		return nil
	})
	if err != nil || len(events) != 2 || !strings.Contains(events[0], bigText) {
		t.Fatalf("expected large SSE line parsed cleanly, err=%v len=%d", err, len(events))
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := ParseSSEData(ctx, strings.NewReader(stream), DefaultMaxSSEEventBytes, func(string, string) error { return nil }); err == nil {
		t.Fatalf("expected canceled context error")
	}
}

func TestAnthropicProviderStreamingAndAuthHeaders(t *testing.T) {
	var seenHeaders http.Header
	var seenPath string
	var seenBody map[string]any

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenPath = r.URL.Path
		seenHeaders = r.Header.Clone()
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &seenBody)

		w.Header().Set("content-type", "text/event-stream")
		flusher := w.(http.Flusher)
		chunks := []string{
			`event: message_start` + "\n" + `data: {"type":"message_start","message":{"usage":{"input_tokens":10,"cache_read_input_tokens":4}}}` + "\n\n",
			`event: content_block_start` + "\n" + `data: {"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}` + "\n\n",
			`event: content_block_delta` + "\n" + `data: {"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"ponder"}}` + "\n\n",
			`event: content_block_delta` + "\n" + `data: {"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"sig_123"}}` + "\n\n",
			`event: content_block_start` + "\n" + `data: {"type":"content_block_start","index":1,"content_block":{"type":"text","text":""}}` + "\n\n",
			`event: content_block_delta` + "\n" + `data: {"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"Hello"}}` + "\n\n",
			`event: content_block_start` + "\n" + `data: {"type":"content_block_start","index":2,"content_block":{"type":"tool_use","id":"tu_1","name":"read"}}` + "\n\n",
			`event: content_block_delta` + "\n" + `data: {"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":"{\"p\":\"a\"}"}}` + "\n\n",
			`event: message_delta` + "\n" + `data: {"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":7}}` + "\n\n",
			`event: message_stop` + "\n" + `data: {"type":"message_stop"}` + "\n\n",
		}
		for _, c := range chunks {
			_, _ = io.WriteString(w, c)
			flusher.Flush()
		}
	}))
	defer srv.Close()

	custom := "yes"
	p := NewAnthropicProvider(AnthropicOptions{
		APIKey:  "sk-ant-secret",
		BaseURL: srv.URL,
		Headers: types.ProviderHeaders{"x-custom": &custom, "anthropic-beta": nil},
	})
	var deltas []types.StreamEvent
	res, err := p.RunTurn(context.Background(), types.TurnRequest{
		Model:    "claude-opus-5-5",
		System:   "sys",
		Messages: []types.Message{{Role: "user", Content: []types.ContentPart{{Type: "text", Text: "hi"}}}},
	}, func(ev types.StreamEvent) { deltas = append(deltas, ev) })
	if err != nil {
		t.Fatal(err)
	}
	if seenPath != "/v1/messages" {
		t.Fatalf("unexpected path %q", seenPath)
	}
	if seenHeaders.Get("x-api-key") != "sk-ant-secret" || seenHeaders.Get("x-custom") != "yes" || seenHeaders.Get("anthropic-beta") != "" {
		t.Fatalf("unexpected headers: %+v", seenHeaders)
	}
	if _, hasBetasInBody := seenBody["betas"]; hasBetasInBody {
		t.Fatalf("betas should not be in body")
	}
	if res.StopReason != types.StopReasonToolUse || res.Usage.InputTokens != 10 || res.Usage.OutputTokens != 7 || *res.Usage.CacheReadTokens != 4 {
		t.Fatalf("unexpected TurnResult: %+v", res)
	}
	if len(deltas) != 2 || deltas[0].Type != types.StreamReasoningDelta || deltas[1].Type != types.StreamTextDelta {
		t.Fatalf("unexpected stream deltas: %+v", deltas)
	}
	if res.Message.Native == nil || !strings.Contains(string(res.Message.Native.Payload), "sig_123") {
		t.Fatalf("expected thinking signature preserved in native payload: %+v", res.Message.Native)
	}
}

func TestOpenAICompletionsStreamingAndNullContent(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" || r.URL.Query().Get("api-version") != "2026-01" {
			t.Fatalf("unexpected URL: %s", r.URL.String())
		}
		if r.Header.Get("authorization") != "" {
			t.Fatalf("expected no authorization for auth=none")
		}
		w.Header().Set("content-type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"reasoning_content\":\"think\",\"content\":\"ok\"}}]}\n\n")
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"c1\",\"function\":{\"name\":\"ls\",\"arguments\":\"{\\\"d\\\":\"}}]}}]}\n\n")
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"function\":{\"arguments\":\"\\\".\\\"}\"}}]},\"finish_reason\":\"tool_calls\"}],\"usage\":{\"prompt_tokens\":5,\"completion_tokens\":3,\"prompt_tokens_details\":{\"cached_tokens\":2}}}\n\n")
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	p := NewOpenAIProvider(OpenAIOptions{
		Auth:    types.AuthModeNone,
		BaseURL: srv.URL + "/v1?api-version=2026-01",
	})
	var deltas []types.StreamEvent
	res, err := p.RunTurn(context.Background(), types.TurnRequest{
		Model:    "gpt-5",
		System:   "sys",
		Messages: []types.Message{{Role: "user", Content: []types.ContentPart{{Type: "text", Text: "go"}}}},
	}, func(ev types.StreamEvent) { deltas = append(deltas, ev) })
	if err != nil {
		t.Fatal(err)
	}
	if len(deltas) != 2 || res.StopReason != types.StopReasonToolUse || len(res.Message.Content) != 2 {
		t.Fatalf("unexpected OpenAI result: deltas=%+v res=%+v", deltas, res)
	}
	if string(res.Message.Content[1].Input) != `{"d":"."}` {
		t.Fatalf("unexpected tool input: %s", res.Message.Content[1].Input)
	}

	// Verify content: null emitted for tool-call-only assistant message
	wire := ToOpenAIMessages("sys", []types.Message{
		{Role: "assistant", Content: []types.ContentPart{{Type: "tool_call", ID: "c1", Name: "ls", Input: json.RawMessage(`{}`)}}},
		{Role: "user", Content: []types.ContentPart{{Type: "tool_result", CallID: "c1", Content: "ok"}}},
	}, "gpt-5", ToOpenAIMessagesOptions{})
	raw, _ := json.Marshal(wire[1])
	if !strings.Contains(string(raw), `"content":null`) {
		t.Fatalf("expected explicit content:null in %s", raw)
	}
}

func TestOpenAIResponsesAndGoogleStreaming(t *testing.T) {
	// 1. OpenAI Responses
	respSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/responses" {
			t.Fatalf("unexpected path %s", r.URL.Path)
		}
		w.Header().Set("content-type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"type\":\"response.reasoning_summary_text.delta\",\"delta\":\"sum\"}\n\n")
		_, _ = io.WriteString(w, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"hi\"}\n\n")
		_, _ = io.WriteString(w, "data: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\",\"output\":[{\"type\":\"reasoning\",\"id\":\"r1\"},{\"type\":\"message\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"hi\"}]}],\"usage\":{\"input_tokens\":8,\"output_tokens\":2}}}\n\n")
	}))
	defer respSrv.Close()

	rp := NewOpenAIResponsesProvider(OpenAIResponsesOptions{APIKey: "k", BaseURL: respSrv.URL + "/v1"})
	resR, err := rp.RunTurn(context.Background(), types.TurnRequest{
		Model:    "gpt-5",
		System:   "sys",
		Messages: []types.Message{{Role: "user", Content: []types.ContentPart{{Type: "text", Text: "hi"}}}},
	}, func(types.StreamEvent) {})
	if err != nil || resR.StopReason != types.StopReasonEndTurn || resR.Message.Native == nil {
		t.Fatalf("unexpected responses result: res=%+v err=%v", resR, err)
	}

	// 2. Google Generative AI
	googSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("x-goog-api-key") != "gkey" {
			t.Fatalf("missing x-goog-api-key header")
		}
		if r.URL.Query().Get("alt") != "sse" || r.URL.Query().Get("version") != "v1" {
			t.Fatalf("unexpected google URL: %s", r.URL.String())
		}
		w.Header().Set("content-type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"candidates\":[{\"content\":{\"parts\":[{\"thought\":true,\"text\":\"hmm\"}]}}]}\n\n")
		_, _ = io.WriteString(w, "data: {\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"ans\",\"thoughtSignature\":\"sig\"},{\"functionCall\":{\"name\":\"ls\",\"args\":{\"p\":\".\"}}}]},\"finishReason\":\"STOP\"}],\"usageMetadata\":{\"promptTokenCount\":9,\"candidatesTokenCount\":3,\"thoughtsTokenCount\":2}}\n\n")
	}))
	defer googSrv.Close()

	gp := NewGoogleProvider(GoogleOptions{APIKey: "gkey", BaseURL: googSrv.URL + "/v1beta?version=v1"})
	var gDeltas []types.StreamEvent
	resG, err := gp.RunTurn(context.Background(), types.TurnRequest{
		Model:    "gemini-2.5-pro",
		System:   "sys",
		Messages: []types.Message{{Role: "user", Content: []types.ContentPart{{Type: "text", Text: "hi"}}}},
	}, func(ev types.StreamEvent) { gDeltas = append(gDeltas, ev) })
	if err != nil {
		t.Fatal(err)
	}
	if resG.StopReason != types.StopReasonToolUse || resG.Usage.OutputTokens != 5 || len(gDeltas) != 2 {
		t.Fatalf("unexpected google result: res=%+v deltas=%+v", resG, gDeltas)
	}
	// Follow-up google conversion replays native parts and omits functionResponse.id because wire functionCall had no id
	nextGoogle := ToGoogleContents([]types.Message{
		{Role: "user", Content: []types.ContentPart{{Type: "text", Text: "hi"}}},
		resG.Message,
		{Role: "user", Content: []types.ContentPart{{Type: "tool_result", CallID: "gemini_call_1", Content: "ok"}}},
	}, "gemini-2.5-pro", "google")
	fnResp := nextGoogle[2].Parts[0]["functionResponse"].(map[string]any)
	if _, hasID := fnResp["id"]; hasID {
		t.Fatalf("expected omitted functionResponse.id when wire call had no id, got %+v", fnResp)
	}
}

func TestVaultRegistryUnconfiguredAndRedacting(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	prot := vault.NewMemoryKeyProtector(true)
	vs, _ := vault.Open(ctx, vault.VaultStoreOptions{Dir: dir, Protector: prot})
	cfg := vault.OpenProviderConfig(vault.ProviderConfigStoreOptions{Dir: dir})

	reg := CreateVaultRegistry(vs, nil, cfg)
	anth, err := reg.Get("anthropic")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := anth.RunTurn(ctx, types.TurnRequest{}, func(types.StreamEvent) {}); err == nil || !strings.Contains(err.Error(), "not configured") {
		t.Fatalf("expected UnconfiguredProvider error, got %v", err)
	}

	_ = vs.Initialize(ctx, nil)
	secret := "sk-ant-super-secret-value-9999"
	_ = vs.UpdateProvider(ctx, "anthropic", vault.ProviderPatch{APIKey: &secret})

	reg2 := CreateVaultRegistry(vs, map[string]ProviderFactory{
		"anthropic": func(c ResolvedProviderConfig) types.Provider {
			return NewScriptedProvider([]ScriptStep{{Err: fmt.Errorf("failed using %s", c.APIKey)}}, c.ID)
		},
	}, cfg)
	anth2, _ := reg2.Get("anthropic")
	_, turnErr := anth2.RunTurn(ctx, types.TurnRequest{}, func(types.StreamEvent) {})
	if turnErr == nil || strings.Contains(turnErr.Error(), secret) {
		t.Fatalf("secret leaked in RedactingProvider error: %v", turnErr)
	}
}
