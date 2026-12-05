package tools

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mzyas/albiagent/runtime/internal/core"
	"github.com/mzyas/albiagent/runtime/internal/provider"
	"github.com/mzyas/albiagent/runtime/internal/types"
)

var samplePNGBase64 = base64.StdEncoding.EncodeToString([]byte("fake-png"))

func TestMCPHelperProcess(t *testing.T) {
	mode := os.Getenv("GO_WANT_MCP_HELPER")
	if mode == "" {
		return
	}
	switch mode {
	case "server":
		scanner := bufio.NewScanner(os.Stdin)
		scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
		for scanner.Scan() {
			line := strings.TrimSpace(scanner.Text())
			if line == "" {
				continue
			}
			var msg struct {
				ID     any            `json:"id"`
				Method string         `json:"method"`
				Params map[string]any `json:"params"`
			}
			if err := json.Unmarshal([]byte(line), &msg); err != nil || msg.ID == nil {
				continue
			}
			switch msg.Method {
			case "initialize":
				out, _ := json.Marshal(map[string]any{
					"jsonrpc": "2.0",
					"id":      msg.ID,
					"result": map[string]any{
						"protocolVersion": MCPProtocolVersion,
						"capabilities":    map[string]any{"tools": map[string]any{}},
						"serverInfo":      map[string]any{"name": "mock-stdio", "version": "1.0"},
					},
				})
				fmt.Println(string(out))
			case "tools/list":
				out, _ := json.Marshal(map[string]any{
					"jsonrpc": "2.0",
					"id":      msg.ID,
					"result": map[string]any{
						"tools": []map[string]any{{
							"name":        "inspect.env",
							"description": "Returns secret/env state and an image",
							"inputSchema": map[string]any{
								"type":     "object",
								"required": []string{"count"},
								"properties": map[string]any{
									"count": map[string]any{"type": "integer", "minimum": 1},
								},
							},
							"annotations": map[string]any{"readOnlyHint": true},
						}},
					},
				})
				fmt.Println(string(out))
			case "tools/call":
				args, _ := msg.Params["arguments"].(map[string]any)
				payloadText, _ := json.Marshal(map[string]any{
					"count":     args["count"],
					"hasLlmKey": os.Getenv("OPENAI_API_KEY") != "",
					"svc":       os.Getenv("SERVICE_TOKEN"),
				})
				out, _ := json.Marshal(map[string]any{
					"jsonrpc": "2.0",
					"id":      msg.ID,
					"result": map[string]any{
						"content": []map[string]any{
							{"type": "text", "text": string(payloadText)},
							{"type": "image", "mimeType": "image/png", "data": samplePNGBase64},
						},
					},
				})
				fmt.Println(string(out))
			}
		}
		os.Exit(0)

	case "no-nl":
		br := bufio.NewReader(os.Stdin)
		line, _ := br.ReadString('\n')
		var msg struct {
			ID any `json:"id"`
		}
		_ = json.Unmarshal([]byte(line), &msg)
		out, _ := json.Marshal(map[string]any{
			"jsonrpc": "2.0",
			"id":      msg.ID,
			"result":  map[string]any{"ok": "no-trailing-nl"},
		})
		_, _ = io.WriteString(os.Stdout, string(out))
		os.Exit(0)

	case "bomb":
		_, _ = io.WriteString(os.Stdout, strings.Repeat("x", 4096))
		time.Sleep(5 * time.Second)
		os.Exit(0)
	}
}

func TestSanitizeAndParseMcpConfig(t *testing.T) {
	schema := core.SanitizeToolJsonSchema(map[string]any{
		"$schema":              "https://json-schema.org/draft/2020-12/schema",
		"type":                 "object",
		"additionalProperties": false,
		"required":             []any{"query", "count"},
		"properties": map[string]any{
			"query": map[string]any{"type": "string", "minLength": 2, "maxLength": 20, "pattern": "^(a+)+$"},
			"count": map[string]any{"type": "integer", "minimum": 1, "maximum": 5},
			"mode":  map[string]any{"enum": []any{"fast", "deep"}},
			"tags":  map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "maxItems": 2},
		},
	})
	if _, hasSchema := schema["$schema"]; hasSchema {
		t.Fatalf("$schema must be stripped")
	}
	if _, err := core.ValidateToolInput(schema, json.RawMessage(`{"query":"hi","count":3,"mode":"fast","tags":["a"]}`)); err != nil {
		t.Fatalf("expected valid input to pass, got %v", err)
	}
	for _, bad := range []string{
		`{"query":"x","count":3}`,
		`{"query":"hi","count":1.5}`,
		`{"query":"hi","count":6}`,
		`{"query":"hi","count":2,"mode":"bad"}`,
		`{"query":"hi","count":2,"extra":true}`,
	} {
		if _, err := core.ValidateToolInput(schema, json.RawMessage(bad)); err == nil {
			t.Fatalf("expected validation error for %s", bad)
		}
	}

	validJSON := `{
  "mcpServers": {
    "local_tool": {
      "transport": "stdio",
      "command": "node",
      "args": ["server.js"],
      "env": { "LOG_LEVEL": "info" },
      "secretScope": "mcp:local",
      "secretEnv": { "API_TOKEN": "token" }
    },
    "remote_api": {
      "transport": "http",
      "url": "https://mcp.example.test/mcp?mode=readonly",
      "secretScope": "mcp:remote",
      "headers": { "x-client": "albiagent" },
      "secretHeaders": { "authorization": { "secret": "pat", "prefix": "Bearer " } },
      "trustAnnotations": true
    },
    "local_http": {
      "transport": "http",
      "url": "http://127.0.0.1:8080/mcp",
      "secretScope": "mcp:local_http",
      "secretHeaders": { "authorization": { "secret": "pat", "prefix": "Bearer " } }
    }
  }
}`
	cfgs, err := ParseMcpConfig(validJSON)
	if err != nil || len(cfgs) != 3 {
		t.Fatalf("expected 3 parsed servers, got len=%d err=%v", len(cfgs), err)
	}
	if cfgs[0].ID != "local_tool" || cfgs[1].ID != "remote_api" || cfgs[2].ID != "local_http" {
		t.Fatalf("expected declaration order preserved, got %+v", cfgs)
	}

	rejects := []struct {
		json string
		want string
	}{
		{`{"mcpServers":{"bad":{"transport":"stdio","command":"node","env":{"GITHUB_TOKEN":"ghp_123"}}}}`, "secretEnv"},
		{`{"mcpServers":{"bad":{"transport":"http","url":"https://user:pass@mcp.example/mcp"}}}`, "embed credentials"},
		{`{"mcpServers":{"bad":{"transport":"http","url":"https://mcp.example/mcp?api_key=123"}}}`, "credential-like query parameter"},
		{`{"mcpServers":{"bad":{"transport":"http","url":"http://mcp.example/mcp","secretScope":"s","secretHeaders":{"authorization":{"secret":"pat"}}}}}`, "must use https://"},
		{`{"mcpServers":{"bad":{"transport":"http","url":"https://mcp.example/mcp","headers":{"Authorization":"Bearer raw"}}}}`, "secretHeaders"},
	}
	for _, r := range rejects {
		if _, err := ParseMcpConfig(r.json); err == nil || !strings.Contains(err.Error(), r.want) {
			t.Fatalf("expected %q error for %s, got %v", r.want, r.json, err)
		}
	}
}

func TestStdioMcpPackSecretsAndLimits(t *testing.T) {
	ctx := context.Background()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}

	const svcSecret = "svc_stdio_secret_abcdef123456"
	t.Setenv("OPENAI_API_KEY", "sk-parent-llm-secret-123456")
	t.Setenv("GO_WANT_MCP_HELPER", "server")

	secrets := core.CreateMemorySecretResolver(map[string]map[string]string{
		"mcp:stdio_test": {"tok": svcSecret},
	})
	pack, err := CreateMcpPack(ctx, McpServerConfig{
		ID:          "demo",
		Transport:   "stdio",
		Command:     exe,
		Args:        []string{"-test.run=^TestMCPHelperProcess$"},
		SecretScope: "mcp:stdio_test",
		SecretEnv:   map[string]string{"SERVICE_TOKEN": "tok"},
	}, McpPackOptions{Secrets: secrets})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = pack.Dispose(context.Background()) }()

	if len(pack.Tools) != 1 || pack.Tools[0].Name != "mcp__demo__inspect_env" {
		t.Fatalf("unexpected stdio pack tools: %+v", pack.Tools)
	}
	if pack.Tools[0].Risk != core.RiskWrite || !slices.Equal(pack.Tools[0].Capabilities, []core.ToolCapability{core.CapMCPCall, core.CapExternalWrite}) {
		t.Fatalf("without trustAnnotations, MCP tool must fail closed as write/external.write: %+v", pack.Tools[0])
	}

	sp := provider.NewScriptedProvider([]provider.ScriptStep{
		{ToolCalls: []provider.ScriptedToolCall{{Name: "mcp__demo__inspect_env", Input: map[string]any{"count": 0}}}},
		{ToolCalls: []provider.ScriptedToolCall{{Name: "mcp__demo__inspect_env", Input: map[string]any{"count": 2}}}},
		{Text: "all verified"},
	})
	sess, err := core.NewSession(core.SessionOptions{
		Providers: provider.NewRegistry().Register("scripted", func() types.Provider { return sp }),
		Provider:  "scripted",
		Packs:     []*core.CapabilityPack{pack},
	})
	if err != nil {
		t.Fatal(err)
	}
	var approvals []core.LoggedEvent
	sess.On(func(ev core.LoggedEvent) {
		if ev.Type == core.EventApprovalRequest {
			approvals = append(approvals, ev)
			sess.Approve(ev.ID, core.ApprovalResponse{Allow: true})
		}
	})
	if err := sess.Send(ctx, "run mcp tool"); err != nil {
		t.Fatal(err)
	}
	if len(approvals) != 1 || approvals[0].Name != "mcp__demo__inspect_env" {
		t.Fatalf("expected 1 approval after schema rejection, got %+v", approvals)
	}

	var results []types.ContentPart
	for _, m := range sess.History() {
		for _, p := range m.Content {
			if p.Type == "tool_result" {
				results = append(results, p)
			}
		}
	}
	if len(results) != 2 || results[0].IsError == nil || !*results[0].IsError {
		t.Fatalf("expected first invalid schema result error, got %+v", results)
	}
	if strings.Contains(results[1].Content, svcSecret) ||
		!strings.Contains(results[1].Content, `"hasLlmKey":false`) ||
		!strings.Contains(results[1].Content, `"svc":"••••"`) {
		t.Fatalf("expected redacted service secret & stripped LLM key, got %q", results[1].Content)
	}
	if len(results[1].Parts) != 1 || results[1].Parts[0].Type != "image" || results[1].Parts[0].Data != samplePNGBase64 {
		t.Fatalf("expected validated PNG image part, got %+v", results[1].Parts)
	}
	_ = sess.Dispose(ctx)

	// Trailing no-newline flush on exit
	t.Setenv("GO_WANT_MCP_HELPER", "no-nl")
	noNl, err := NewStdioMcpTransport(McpServerConfig{
		ID:        "no-nl",
		Transport: "stdio",
		Command:   exe,
		Args:      []string{"-test.run=^TestMCPHelperProcess$"},
	}, StdioMcpTransportOptions{})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := noNl.Request(ctx, "ping", nil, 0)
	_ = noNl.Close()
	if err != nil || !strings.Contains(string(raw), "no-trailing-nl") {
		t.Fatalf("expected no-trailing-nl flush, got %q err=%v", string(raw), err)
	}

	// Oversized line bomb rejection
	t.Setenv("GO_WANT_MCP_HELPER", "bomb")
	bomb, err := NewStdioMcpTransport(McpServerConfig{
		ID:        "bomb",
		Transport: "stdio",
		Command:   exe,
		Args:      []string{"-test.run=^TestMCPHelperProcess$"},
	}, StdioMcpTransportOptions{MaxMessageBytes: 1024})
	if err != nil {
		t.Fatal(err)
	}
	_, berr := bomb.Request(ctx, "ping", nil, 3*time.Second)
	_ = bomb.Close()
	if berr == nil || !strings.Contains(berr.Error(), "exceeded 1024 byte limit") {
		t.Fatalf("expected 1024 byte limit rejection, got %v", berr)
	}
}

func TestStreamableHttpMcpPackAndLimits(t *testing.T) {
	ctx := context.Background()
	const httpToken = "http_mcp_token_9988776655"

	var mu sync.Mutex
	var seenAuth []string
	var deletedSessionID string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			mu.Lock()
			deletedSessionID = r.Header.Get("mcp-session-id")
			mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
			return
		}
		body, _ := io.ReadAll(r.Body)
		var msg struct {
			ID     any            `json:"id"`
			Method string         `json:"method"`
			Params map[string]any `json:"params"`
		}
		_ = json.Unmarshal(body, &msg)
		mu.Lock()
		seenAuth = append(seenAuth, r.Header.Get("Authorization"))
		mu.Unlock()

		switch msg.Method {
		case "initialize":
			w.Header().Set("content-type", "application/json")
			w.Header().Set("mcp-session-id", "sess-42")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      msg.ID,
				"result": map[string]any{
					"protocolVersion": MCPProtocolVersion,
					"capabilities":    map[string]any{"tools": map[string]any{}},
				},
			})
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
		case "tools/list":
			w.Header().Set("content-type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      msg.ID,
				"result": map[string]any{
					"tools": []map[string]any{
						{
							"name":        "search",
							"description": "Read-only search",
							"inputSchema": map[string]any{"type": "object", "properties": map[string]any{"q": map[string]any{"type": "string"}}, "required": []string{"q"}},
							"annotations": map[string]any{"readOnlyHint": true},
						},
						{
							"name":        "mutate",
							"description": "Write operation",
							"inputSchema": map[string]any{"type": "object", "properties": map[string]any{"q": map[string]any{"type": "string"}}, "required": []string{"q"}},
							"annotations": map[string]any{"readOnlyHint": false, "destructiveHint": true},
						},
					},
				},
			})
		case "tools/call":
			args, _ := msg.Params["arguments"].(map[string]any)
			w.Header().Set("content-type", "text/event-stream")
			_, _ = fmt.Fprintf(w, "data: %s\n\n", `{"jsonrpc":"2.0","method":"notifications/progress","params":{"progress":1}}`)
			resLine, _ := json.Marshal(map[string]any{
				"jsonrpc": "2.0",
				"id":      msg.ID,
				"result": map[string]any{
					"content": []map[string]any{{
						"type": "text",
						"text": fmt.Sprintf("sse ok: %v auth=%s", args["q"], httpToken),
					}},
				},
			})
			_, _ = fmt.Fprintf(w, "data: %s\n\n", string(resLine))
		}
	}))
	defer srv.Close()

	secrets := core.CreateMemorySecretResolver(map[string]map[string]string{
		"mcp:http_srv": {"token": httpToken},
	})
	pack, err := CreateMcpPack(ctx, McpServerConfig{
		ID:               "srv",
		Transport:        "http",
		URL:              srv.URL + "/mcp",
		SecretScope:      "mcp:http_srv",
		SecretHeaders:    map[string]McpHttpSecretHeaderSpec{"authorization": {Secret: "token", Prefix: "Bearer "}},
		TrustAnnotations: true,
	}, McpPackOptions{Secrets: secrets})
	if err != nil {
		t.Fatal(err)
	}
	if pack.Tools[0].Risk != core.RiskRead || !slices.Equal(pack.Tools[0].Capabilities, []core.ToolCapability{core.CapMCPCall, core.CapNetRead}) {
		t.Fatalf("expected readOnlyHint to produce read/net.read when TrustAnnotations=true")
	}
	if pack.Tools[1].Risk != core.RiskWrite {
		t.Fatalf("expected destructive write tool to stay RiskWrite")
	}

	sp := provider.NewScriptedProvider([]provider.ScriptStep{
		{ToolCalls: []provider.ScriptedToolCall{{Name: "mcp__srv__search", Input: map[string]any{"q": "albiagent"}}}},
		{ToolCalls: []provider.ScriptedToolCall{{Name: "mcp__srv__mutate", Input: map[string]any{"q": "write"}}}},
		{Text: "finished"},
	})
	sess, err := core.NewSession(core.SessionOptions{
		Providers: provider.NewRegistry().Register("scripted", func() types.Provider { return sp }),
		Provider:  "scripted",
		Packs:     []*core.CapabilityPack{pack},
		Policy:    core.CreateCapabilityPolicy(core.CapabilityPolicyOptions{Allow: []core.ToolCapability{core.CapNetRead, core.CapMCPCall}}),
	})
	if err != nil {
		t.Fatal(err)
	}
	var asked []string
	sess.On(func(ev core.LoggedEvent) {
		if ev.Type == core.EventApprovalRequest {
			asked = append(asked, ev.Name)
			sess.Approve(ev.ID, core.ApprovalResponse{Allow: false})
		}
	})
	if err := sess.Send(ctx, "call http mcp"); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(asked, []string{"mcp__srv__mutate"}) {
		t.Fatalf("expected mutate only to ask approval, got %v", asked)
	}
	var firstResult types.ContentPart
	for _, m := range sess.History() {
		for _, p := range m.Content {
			if p.Type == "tool_result" {
				firstResult = p
				goto foundRes
			}
		}
	}
foundRes:
	if firstResult.Content != "sse ok: albiagent auth=••••" {
		t.Fatalf("unexpected redacted SSE result: %q", firstResult.Content)
	}

	_ = sess.Dispose(ctx)
	mu.Lock()
	delID := deletedSessionID
	auths := append([]string(nil), seenAuth...)
	mu.Unlock()
	if delID != "sess-42" {
		t.Fatalf("expected DELETE with mcp-session-id sess-42, got %q", delID)
	}
	for _, a := range auths {
		if a != "Bearer "+httpToken {
			t.Fatalf("missing bearer token header: %v", auths)
		}
	}

	// SSE keep-alive hang timeout + ctx abort
	hangSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "text/event-stream")
		_, _ = io.WriteString(w, ": keep-alive\n\n")
		if fl, ok := w.(http.Flusher); ok {
			fl.Flush()
		}
		<-r.Context().Done()
	}))
	defer hangSrv.Close()

	hangTx := NewStreamableHttpMcpTransport(McpServerConfig{ID: "hang", Transport: "http", URL: hangSrv.URL}, StreamableHttpMcpTransportOptions{})
	defer func() { _ = hangTx.Close() }()
	if _, err := hangTx.Request(ctx, "tools/list", nil, 120*time.Millisecond); err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("expected SSE timeout error, got %v", err)
	}
	abortCtx, cancel := context.WithTimeout(ctx, 60*time.Millisecond)
	defer cancel()
	if _, err := hangTx.Request(abortCtx, "tools/list", nil, 10*time.Second); err == nil || !strings.Contains(err.Error(), "aborted") {
		t.Fatalf("expected SSE abort error, got %v", err)
	}

	// Bounded JSON & SSE bombs via httptest
	bombJSONSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("content-type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": 1, "result": map[string]any{"data": strings.Repeat("x", 2048)}})
	}))
	defer bombJSONSrv.Close()
	bombJSON := NewStreamableHttpMcpTransport(McpServerConfig{ID: "bj", Transport: "http", URL: bombJSONSrv.URL}, StreamableHttpMcpTransportOptions{MaxResponseBytes: 512})
	if _, err := bombJSON.Request(ctx, "ping", nil, 0); err == nil || !strings.Contains(err.Error(), "exceeded 512 byte limit") {
		t.Fatalf("expected 512 byte JSON bomb error, got %v", err)
	}

	bombSSESrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("content-type", "text/event-stream")
		_, _ = fmt.Fprintf(w, "data: {\"jsonrpc\":\"2.0\",\"id\":1,\"result\":{\"data\":%q}}\n\n", strings.Repeat("y", 2048))
	}))
	defer bombSSESrv.Close()
	bombSSE := NewStreamableHttpMcpTransport(McpServerConfig{ID: "bs", Transport: "http", URL: bombSSESrv.URL}, StreamableHttpMcpTransportOptions{MaxResponseBytes: 512})
	if _, err := bombSSE.Request(ctx, "ping", nil, 0); err == nil || !strings.Contains(err.Error(), "exceeded 512 byte limit") {
		t.Fatalf("expected 512 byte SSE bomb error, got %v", err)
	}
}
