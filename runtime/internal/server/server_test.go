package server

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mzyas/albiagent/runtime/internal/core"
	"github.com/mzyas/albiagent/runtime/internal/provider"
	"github.com/mzyas/albiagent/runtime/internal/store"
	"github.com/mzyas/albiagent/runtime/internal/tools"
	"github.com/mzyas/albiagent/runtime/internal/types"
	"github.com/mzyas/albiagent/runtime/internal/vault"
)

func httpReq(t *testing.T, baseURL, method, pathAndQuery, token, hostOverride string, rawBody []byte) (int, http.Header, string) {
	t.Helper()
	u, err := url.Parse(baseURL)
	if err != nil {
		t.Fatal(err)
	}
	fullURL := baseURL + pathAndQuery
	var r io.Reader
	if rawBody != nil {
		r = bytes.NewReader(rawBody)
	}
	req, err := http.NewRequest(method, fullURL, r)
	if err != nil {
		t.Fatal(err)
	}
	if hostOverride != "" {
		req.Host = hostOverride
	} else {
		req.Host = u.Host
	}
	if token != "" {
		req.Header.Set("X-Albiagent-Token", token)
	}
	if rawBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	body, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatal(err)
	}
	return res.StatusCode, res.Header, string(body)
}

func httpJSON(t *testing.T, baseURL, method, pathAndQuery, token string, body any) (int, http.Header, string) {
	t.Helper()
	var raw []byte
	if body != nil {
		var err error
		raw, err = json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
	}
	return httpReq(t, baseURL, method, pathAndQuery, token, "", raw)
}

type testSSEStream struct {
	mu     sync.Mutex
	events []map[string]any
	resp   *http.Response
	cancel context.CancelFunc
	closed chan struct{}
}

func openTestSSE(t *testing.T, baseURL, token, sessionID string) *testSSEStream {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	u := baseURL + "/events?token=" + url.QueryEscape(token)
	if sessionID != "" {
		u += "&session=" + url.QueryEscape(sessionID)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	st := &testSSEStream{
		resp:   resp,
		cancel: cancel,
		closed: make(chan struct{}),
	}
	go func() {
		defer close(st.closed)
		defer resp.Body.Close()
		scanner := bufio.NewScanner(resp.Body)
		scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
		for scanner.Scan() {
			line := scanner.Text()
			if !strings.HasPrefix(line, "data: ") {
				continue
			}
			var m map[string]any
			if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &m); err == nil {
				st.mu.Lock()
				st.events = append(st.events, m)
				st.mu.Unlock()
			}
		}
	}()
	return st
}

func (s *testSSEStream) Close() {
	s.cancel()
	<-s.closed
}

func (s *testSSEStream) WaitFor(t *testing.T, desc string, pred func([]map[string]any) bool) []map[string]any {
	t.Helper()
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		s.mu.Lock()
		snap := append([]map[string]any(nil), s.events...)
		s.mu.Unlock()
		if pred(snap) {
			return snap
		}
		time.Sleep(10 * time.Millisecond)
	}
	s.mu.Lock()
	snap := append([]map[string]any(nil), s.events...)
	s.mu.Unlock()
	t.Fatalf("timed out waiting for %s (got %d events: %+v)", desc, len(snap), snap)
	return nil
}

func TestPanelSecurityAndHTMLEmbedFallback(t *testing.T) {
	ctx := context.Background()
	wsDir := t.TempDir()
	pubDir := filepath.Join(t.TempDir(), "dist")
	_ = os.MkdirAll(pubDir, 0o755)
	_ = os.WriteFile(filepath.Join(pubDir, "index.html"), []byte("<!doctype html><title>built panel</title>"), 0o644)

	reg := makeServerScriptedRegistry(provider.NewScriptedProvider(nil))
	sess, err := core.NewSession(core.SessionOptions{Providers: reg, Provider: "scripted", Cwd: wsDir})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sess.Dispose(ctx) }()

	srv, err := StartSingleSessionServer(sess, PanelServerOptions{PublicDir: pubDir})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = srv.Close(ctx) }()

	base := "http://" + srv.Addr
	if code, _, _ := httpReq(t, base, http.MethodGet, "/", "", "", nil); code != 401 {
		t.Fatalf("missing token must return 401, got %d", code)
	}
	if code, _, _ := httpReq(t, base, http.MethodGet, "/?token=wrong", "", "", nil); code != 401 {
		t.Fatalf("wrong token must return 401, got %d", code)
	}
	if code, _, _ := httpReq(t, base, http.MethodGet, "/?token="+srv.Token, "", "evil.example", nil); code != 403 {
		t.Fatalf("evil Host header must return 403, got %d", code)
	}

	code, hdrs, body := httpReq(t, base, http.MethodGet, "/?token="+srv.Token, "", "", nil)
	if code != 200 || !strings.Contains(hdrs.Get("Content-Type"), "text/html") || hdrs.Get("Cache-Control") != "no-store" || !strings.Contains(body, "built panel") {
		t.Fatalf("unexpected panel response: code=%d hdrs=%v body=%s", code, hdrs, body)
	}

	// Unbuilt explicit PublicDir returns 503 without leaking filesystem path
	emptyDir := t.TempDir()
	srv503, err := StartSingleSessionServer(sess, PanelServerOptions{PublicDir: emptyDir})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = srv503.Close(ctx) }()
	code503, _, body503 := httpReq(t, "http://"+srv503.Addr, http.MethodGet, "/?token="+srv503.Token, "", "", nil)
	if code503 != 503 || !strings.Contains(body503, "pnpm build") || strings.Contains(body503, filepath.Base(emptyDir)) {
		t.Fatalf("unexpected 503 response: code=%d body=%s", code503, body503)
	}

	// Verify real monorepo panel dist fallback loads cleanly when present
	if html, found, err := loadPanelHTML("", nil); err != nil {
		t.Fatal(err)
	} else if !found || !strings.Contains(string(html), "<html") {
		t.Fatalf("expected monorepo panel fallback index.html to load, found=%v", found)
	}
}

func TestSecretsAndProvidersHTTPRoutes(t *testing.T) {
	ctx := context.Background()
	const testKey = "sk-ant-server-test-0123456789abcdef"
	const serviceVal = "svc_secret_value_0123456789abcdef"

	tmp := t.TempDir()
	cfgDir := filepath.Join(tmp, "cfg")
	wsDir := filepath.Join(tmp, "ws")
	_ = os.MkdirAll(cfgDir, 0o700)
	_ = os.MkdirAll(wsDir, 0o755)

	vstore, err := vault.Open(ctx, vault.VaultStoreOptions{
		Dir:       cfgDir,
		Protector: vault.NewMemoryKeyProtector(true),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer vstore.Lock()
	cfg := vault.OpenProviderConfig(vault.ProviderConfigStoreOptions{Dir: cfgDir})

	var usedMu sync.Mutex
	var usedKeys []string
	factories := map[string]provider.ProviderFactory{
		"anthropic": func(rc provider.ResolvedProviderConfig) types.Provider {
			usedMu.Lock()
			usedKeys = append(usedKeys, rc.APIKey)
			usedMu.Unlock()
			return provider.NewScriptedProvider([]provider.ScriptStep{{Text: "hello"}}, "anthropic")
		},
		"ollama": func(_ provider.ResolvedProviderConfig) types.Provider {
			return provider.NewScriptedProvider([]provider.ScriptStep{{Text: "from-ollama"}}, "ollama")
		},
	}
	reg := provider.CreateVaultRegistry(vstore, factories, cfg)

	mgr := NewSessionManager(ManagerOptions{
		Registry: reg,
		Tools:    tools.BuiltinTools(),
		Provider: "anthropic",
		Cwd:      wsDir,
		Secrets:  nil,
	})
	defer func() { _ = mgr.Dispose(ctx) }()
	if _, err := mgr.Create(ctx, CreateSessionOptions{}); err != nil {
		t.Fatal(err)
	}

	sm := vault.NewSecretManager(vault.SecretManagerOptions{
		Vault:  vstore,
		Config: cfg,
		Hook:   NewSecretSyncHook(mgr, reg, factories),
	})
	defer sm.Dispose()
	untrack := TrackSecrets(mgr, sm)
	defer untrack()

	srv, err := StartPanelServer(mgr, PanelServerOptions{Secrets: sm})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = srv.Close(ctx) }()
	base := "http://" + srv.Addr

	// Unauthenticated POST blocked
	if code, _, _ := httpJSON(t, base, http.MethodPost, "/secrets/provider", "", map[string]any{"provider": "anthropic", "apiKey": testKey}); code != 401 {
		t.Fatalf("expected 401 without token, got %d", code)
	}

	stream := openTestSSE(t, base, srv.Token, "")
	defer stream.Close()
	stream.WaitFor(t, "snapshot", func(evs []map[string]any) bool {
		return len(evs) > 0 && evs[0]["type"] == "snapshot"
	})

	// Save key -> encrypted on disk, never echoed in HTTP response, session uses it
	code, hdrs, body := httpJSON(t, base, http.MethodPost, "/secrets/provider", srv.Token, map[string]any{
		"provider": "anthropic", "apiKey": testKey,
	})
	if code != 200 || hdrs.Get("Cache-Control") != "no-store" || strings.Contains(body, testKey) || !strings.Contains(body, `"keyHint":"sk-••••cdef"`) {
		t.Fatalf("unexpected set provider response: code=%d body=%s", code, body)
	}
	vaultDisk, _ := os.ReadFile(vstore.File())
	if strings.Contains(string(vaultDisk), testKey) {
		t.Fatalf("plaintext key leaked on disk")
	}

	stream.WaitFor(t, "secrets_changed", func(evs []map[string]any) bool {
		for _, e := range evs {
			if e["type"] == "secrets_changed" {
				return true
			}
		}
		return false
	})

	if err := mgr.Primary().Session.Send(ctx, "hi"); err != nil {
		t.Fatal(err)
	}
	usedMu.Lock()
	gotUsed := slices.Clone(usedKeys)
	usedMu.Unlock()
	if !slices.Equal(gotUsed, []string{testKey}) {
		t.Fatalf("expected session to use decrypted key, got %v", gotUsed)
	}

	// Malformed JSON must not leak key material
	badCode, _, badBody := httpReq(t, base, http.MethodPost, "/secrets/provider", srv.Token, "", []byte(`{"apiKey":"`+testKey))
	if badCode != 400 || strings.Contains(badBody, testKey) {
		t.Fatalf("malformed JSON leaked key or wrong status: code=%d body=%s", badCode, badBody)
	}

	// Service secrets set & encoded DELETE
	scCode, _, scBody := httpJSON(t, base, http.MethodPost, "/secrets/service", srv.Token, map[string]any{
		"scope": "mcp:github", "name": "pat", "value": serviceVal,
	})
	if scCode != 200 || strings.Contains(scBody, serviceVal) || !strings.Contains(scBody, "svc••••cdef") {
		t.Fatalf("unexpected service secret response: code=%d body=%s", scCode, scBody)
	}
	delCode, _, delBody := httpReq(t, base, http.MethodDelete, "/secrets/service/mcp%3Agithub/pat", srv.Token, "", nil)
	if delCode != 200 || strings.Contains(delBody, `"services"`) {
		t.Fatalf("expected service secret removed, code=%d body=%s", delCode, delBody)
	}

	// Custom provider creation, switching, active delete guard, external providers.json reload
	leakCode, _, leakBody := httpJSON(t, base, http.MethodPost, "/providers", srv.Token, map[string]any{
		"id": "deepseek", "api": "openai-completions", "baseURL": "https://api.deepseek.com/v1", "defaultModel": "dc", "apiKey": testKey,
	})
	if leakCode != 400 || strings.Contains(leakBody, testKey) {
		t.Fatalf("inline apiKey in /providers must be rejected cleanly: code=%d body=%s", leakCode, leakBody)
	}
	cCode, _, cBody := httpJSON(t, base, http.MethodPost, "/providers", srv.Token, map[string]any{
		"id": "ollama", "name": "Ollama", "api": "openai-completions", "baseURL": "http://127.0.0.1:11434/v1", "defaultModel": "qwen2.5", "auth": "none",
	})
	if cCode != 200 || !strings.Contains(cBody, `"ollama"`) {
		t.Fatalf("failed to create custom provider: code=%d body=%s", cCode, cBody)
	}
	swCode, _, _ := httpJSON(t, base, http.MethodPost, "/command", srv.Token, map[string]any{"type": "switch", "provider": "ollama"})
	if swCode != 202 {
		t.Fatalf("switch to ollama failed: %d", swCode)
	}
	if err := mgr.Primary().Session.Send(ctx, "ping"); err != nil {
		t.Fatal(err)
	}
	if dCode, _, _ := httpReq(t, base, http.MethodDelete, "/providers/ollama", srv.Token, "", nil); dCode != 400 {
		t.Fatalf("deleting active custom provider must return 400, got %d", dCode)
	}
	_, _, _ = httpJSON(t, base, http.MethodPost, "/command", srv.Token, map[string]any{"type": "switch", "provider": "anthropic"})
	if dCode, _, dBody := httpReq(t, base, http.MethodDelete, "/providers/ollama", srv.Token, "", nil); dCode != 200 || strings.Contains(dBody, `"ollama"`) {
		t.Fatalf("deleting inactive custom provider failed: code=%d body=%s", dCode, dBody)
	}

	// Disabled secrets route when Secrets=nil
	srvNoSec, err := StartPanelServer(mgr, PanelServerOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = srvNoSec.Close(ctx) }()
	if c, _, b := httpReq(t, "http://"+srvNoSec.Addr, http.MethodGet, "/secrets", srvNoSec.Token, "", nil); c != 200 || strings.TrimSpace(b) != `{"enabled":false}` {
		t.Fatalf("expected {enabled:false}, got %d %s", c, b)
	}
	if c, _, _ := httpJSON(t, "http://"+srvNoSec.Addr, http.MethodPost, "/secrets/unlock", srvNoSec.Token, map[string]any{}); c != 404 {
		t.Fatalf("expected 404 when secrets disabled, got %d", c)
	}
}

func TestSessionsCommandsCheckpointsTasksAndBindFailure(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	ws1 := filepath.Join(root, "ws1")
	ws2 := filepath.Join(root, "ws2")
	_ = os.MkdirAll(ws1, 0o755)
	_ = os.MkdirAll(ws2, 0o755)
	_ = os.WriteFile(filepath.Join(ws1, "hello.txt"), []byte("world\n"), 0o644)

	_ = os.MkdirAll(filepath.Join(ws1, ".albiagent", "skills", "audit"), 0o755)
	_ = os.WriteFile(filepath.Join(ws1, ".albiagent", "skills", "audit", "SKILL.md"), []byte("---\ndescription: Audit code\n---\n# Audit\n"), 0o644)

	// Concurrently test MCP config + broken HTTP failure isolation + order preservation
	mcpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var msg struct {
			ID     any    `json:"id"`
			Method string `json:"method"`
		}
		_ = json.Unmarshal(body, &msg)
		switch msg.Method {
		case "initialize":
			w.Header().Set("content-type", "application/json")
			_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%v,"result":{"protocolVersion":"2025-03-26","capabilities":{}}}`, msg.ID)
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
		case "tools/list":
			w.Header().Set("content-type", "application/json")
			_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%v,"result":{"tools":[{"name":"ping","description":"pong"}]}}`, msg.ID)
		}
	}))
	defer mcpSrv.Close()

	sessionsDir := filepath.Join(root, "sessions")
	artDir := filepath.Join(root, "artifacts")
	ss := store.NewSessionStore(sessionsDir)

	sp := provider.NewScriptedProvider([]provider.ScriptStep{
		{Text: "reply-1"},
		{Text: "reply-2"},
		{Text: "reply-3"},
	}, "mock")
	reg := makeServerScriptedRegistry(sp)

	var packErrors []string
	var packMu sync.Mutex
	mgr := NewSessionManager(ManagerOptions{
		Registry:  reg,
		Tools:     tools.BuiltinTools(),
		Store:     ss,
		Provider:  "mock",
		Cwd:       ws1,
		Artifacts: store.NewFileArtifactStore(artDir),
		McpServers: []tools.McpServerConfig{
			{ID: "first", Transport: "http", URL: mcpSrv.URL},
			{ID: "broken", Transport: "http", URL: "http://127.0.0.1:1/unreachable", TimeoutMs: 250},
		},
		OnPackError: func(id string, _ error) {
			packMu.Lock()
			packErrors = append(packErrors, id)
			packMu.Unlock()
		},
	})
	defer func() { _ = mgr.Dispose(ctx) }()

	// Verify port-in-use bind failure leaves zero listeners on SessionManager
	occupiedLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	occupiedPort := occupiedLn.Addr().(*net.TCPAddr).Port
	if _, err := StartPanelServer(mgr, PanelServerOptions{Port: occupiedPort}); err == nil {
		t.Fatalf("expected bind failure on occupied port %d", occupiedPort)
	}
	_ = occupiedLn.Close()
	if len(mgr.changeListeners) != 0 || len(mgr.removedListeners) != 0 {
		t.Fatalf("failed StartPanelServer leaked listeners on SessionManager")
	}

	srv, err := StartPanelServer(mgr, PanelServerOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = srv.Close(ctx) }()
	base := "http://" + srv.Addr

	// Invalid workspace must return 400 without echoing secret name
	invCode, _, invBody := httpJSON(t, base, http.MethodPost, "/sessions", srv.Token, map[string]any{
		"cwd": filepath.Join(root, "missing-secret-folder"),
	})
	if invCode != 400 || strings.Contains(invBody, "missing-secret-folder") {
		t.Fatalf("unexpected invalid cwd response: code=%d body=%s", invCode, invBody)
	}

	// Create session -> lazy save, mounts read_artifact, spawn_subagent, read_skill, mcp:first, and isolates mcp:broken
	cCode, _, cBody := httpJSON(t, base, http.MethodPost, "/sessions", srv.Token, map[string]any{})
	if cCode != 200 {
		t.Fatalf("POST /sessions failed: %d %s", cCode, cBody)
	}
	var cResp struct {
		Session SessionSummary `json:"session"`
	}
	_ = json.Unmarshal([]byte(cBody), &cResp)
	sid := cResp.Session.ID
	ms := mgr.Get(sid)
	if ms == nil {
		t.Fatalf("session not found in manager")
	}
	if !slices.Contains(ms.Session.Packs(), "mcp:first") || slices.Contains(ms.Session.Packs(), "mcp:broken") || len(ms.Session.Skills()) != 1 {
		t.Fatalf("unexpected packs/skills: packs=%v skills=%+v", ms.Session.Packs(), ms.Session.Skills())
	}
	packMu.Lock()
	if !slices.Equal(packErrors, []string{"mcp:broken"}) {
		t.Fatalf("expected mcp:broken isolation error, got %v", packErrors)
	}
	packMu.Unlock()

	stream := openTestSSE(t, base, srv.Token, sid)
	stream.WaitFor(t, "initial snapshot", func(evs []map[string]any) bool {
		return len(evs) > 0 && evs[0]["type"] == "snapshot"
	})

	// Test /workspace/files, /workspace/file, encoded path traversal, and non-GET 404
	if code, _, _ := httpReq(t, base, http.MethodPost, "/workspace/changes", srv.Token, "", []byte(`{}`)); code != 404 {
		t.Fatalf("non-GET /workspace/* must return 404, got %d", code)
	}
	if code, _, b := httpReq(t, base, http.MethodGet, "/workspace/file?path=hello.txt&session="+sid, srv.Token, "", nil); code != 200 || !strings.Contains(b, "world") {
		t.Fatalf("workspace/file failed: %d %s", code, b)
	}
	if code, _, b := httpReq(t, base, http.MethodGet, "/workspace/file?path=..%2Fsecret&session="+sid, srv.Token, "", nil); code != 400 || strings.Contains(b, "secret") {
		t.Fatalf("encoded path traversal failed check: %d %s", code, b)
	}

	// Send turns & verify checkpoints, compact, branch(targetId), clear, tasks, steer/follow_up/cancel_task
	if code, _, _ := httpJSON(t, base, http.MethodPost, "/command", srv.Token, map[string]any{
		"session": sid, "type": "send", "text": "first msg",
	}); code != 202 {
		t.Fatalf("send failed: %d", code)
	}
	stream.WaitFor(t, "first assistant_end", func(evs []map[string]any) bool {
		n := 0
		for _, e := range evs {
			if e["type"] == "assistant_end" {
				n++
			}
		}
		return n >= 1
	})

	cpCode, _, cpBody := httpReq(t, base, http.MethodGet, "/checkpoints?session="+sid, srv.Token, "", nil)
	if cpCode != 200 {
		t.Fatalf("GET /checkpoints failed: %d %s", cpCode, cpBody)
	}
	var cpResp CheckpointsResponse
	_ = json.Unmarshal([]byte(cpBody), &cpResp)
	if cpResp.HeadID == nil || len(cpResp.Checkpoints) != 2 {
		t.Fatalf("expected 2 checkpoints, got %+v", cpResp)
	}
	head1 := *cpResp.HeadID

	_, _, _ = httpJSON(t, base, http.MethodPost, "/command", srv.Token, map[string]any{"session": sid, "type": "send", "text": "second msg"})
	stream.WaitFor(t, "second assistant_end", func(evs []map[string]any) bool {
		n := 0
		for _, e := range evs {
			if e["type"] == "assistant_end" {
				n++
			}
		}
		return n >= 2
	})

	if code, _, cb := httpJSON(t, base, http.MethodPost, "/command", srv.Token, map[string]any{
		"session": sid, "type": "compact", "keepRecent": 2,
	}); code != 202 || !strings.Contains(cb, `"compacted":true`) {
		t.Fatalf("compact failed: %d %s", code, cb)
	}
	if code, _, _ := httpJSON(t, base, http.MethodPost, "/command", srv.Token, map[string]any{
		"session": sid, "type": "branch", "targetId": head1,
	}); code != 202 {
		t.Fatalf("branch failed: %d", code)
	}
	if code, _, _ := httpJSON(t, base, http.MethodPost, "/command", srv.Token, map[string]any{
		"session": sid, "type": "clear",
	}); code != 202 {
		t.Fatalf("clear failed: %d", code)
	}
	if code, _, _ := httpJSON(t, base, http.MethodPost, "/command", srv.Token, map[string]any{
		"session": sid, "type": "branch", "targetId": nil,
	}); code != 202 {
		t.Fatalf("branch(null) failed: %d", code)
	}
	// Invalid compact/command validation without body echo
	if code, _, _ := httpJSON(t, base, http.MethodPost, "/command", srv.Token, map[string]any{
		"session": sid, "type": "compact", "keepRecent": -1,
	}); code != 400 {
		t.Fatalf("keepRecent=-1 must return 400, got %d", code)
	}
	if code, _, b := httpReq(t, base, http.MethodPost, "/command", srv.Token, "", []byte(`{bad_secret_marker`)); code != 400 || strings.Contains(b, "bad_secret_marker") {
		t.Fatalf("bad json command must not echo body: %d %s", code, b)
	}

	// Background task GET /tasks & POST /command cancel_task
	bgTask, err := ms.Session.StartBackgroundTask(core.BackgroundTaskSpec{
		Label:   "bg-srv",
		Deliver: types.TaskDeliverNone,
		Run: func(tctx context.Context, _ core.BackgroundTaskRunContext) (string, error) {
			<-tctx.Done()
			return "", tctx.Err()
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if tc, _, tb := httpReq(t, base, http.MethodGet, "/tasks?session="+sid, srv.Token, "", nil); tc != 200 || !strings.Contains(tb, bgTask.ID) {
		t.Fatalf("GET /tasks missing task: %d %s", tc, tb)
	}
	if cc, _, cb := httpJSON(t, base, http.MethodPost, "/command", srv.Token, map[string]any{
		"session": sid, "type": "cancel_task", "id": bgTask.ID,
	}); cc != 202 || !strings.Contains(cb, `"cancelled":true`) {
		t.Fatalf("cancel_task failed: %d %s", cc, cb)
	}

	// Single-flight open after manager restart + DELETE removes session and closes SSE stream
	mgr.Flush()
	_ = mgr.Dispose(ctx)

	mgr2 := NewSessionManager(ManagerOptions{
		Registry: makeServerScriptedRegistry(provider.NewScriptedProvider([]provider.ScriptStep{{Text: "resumed"}}, "mock")),
		Tools:    tools.BuiltinTools(),
		Store:    ss,
		Provider: "mock",
		Cwd:      ws2,
	})
	defer func() { _ = mgr2.Dispose(ctx) }()

	var wg sync.WaitGroup
	var m1, m2 *ManagedSession
	var e1, e2 error
	wg.Add(2)
	go func() { defer wg.Done(); m1, e1 = mgr2.Open(ctx, sid, OpenOverrides{}) }()
	go func() { defer wg.Done(); m2, e2 = mgr2.Open(ctx, sid, OpenOverrides{}) }()
	wg.Wait()
	if e1 != nil || e2 != nil || m1 == nil || m1 != m2 {
		t.Fatalf("concurrent Open must deduplicate to same ManagedSession: m1=%v m2=%v e1=%v e2=%v", m1, m2, e1, e2)
	}
	if m1.Session.Cwd() != ws1 {
		t.Fatalf("resumed session must return to saved cwd %s, got %s", ws1, m1.Session.Cwd())
	}

	srv2, err := StartPanelServer(mgr2, PanelServerOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = srv2.Close(ctx) }()
	sse2 := openTestSSE(t, "http://"+srv2.Addr, srv2.Token, sid)
	sse2.WaitFor(t, "resumed snapshot", func(evs []map[string]any) bool {
		return len(evs) > 0 && evs[0]["type"] == "snapshot"
	})

	if dc, _, _ := httpReq(t, "http://"+srv2.Addr, http.MethodDelete, "/sessions/"+sid, srv2.Token, "", nil); dc != 200 {
		t.Fatalf("DELETE /sessions/:id failed: %d", dc)
	}
	select {
	case <-sse2.closed:
	case <-time.After(3 * time.Second):
		t.Fatalf("SSE stream must close when session is deleted")
	}

	// Single-session server rejects create/open/delete with 409 unsupported
	singleSess, err := core.NewSession(core.SessionOptions{
		Providers: makeServerScriptedRegistry(provider.NewScriptedProvider(nil)),
		Provider:  "scripted",
		Cwd:       ws1,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = singleSess.Dispose(ctx) }()
	singleSrv, err := StartSingleSessionServer(singleSess, PanelServerOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = singleSrv.Close(ctx) }()
	if c, _, _ := httpJSON(t, "http://"+singleSrv.Addr, http.MethodPost, "/sessions", singleSrv.Token, map[string]any{}); c != 409 {
		t.Fatalf("single session server POST /sessions must return 409, got %d", c)
	}
}
