package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/mzyas/albiagent/runtime/internal/provider"
	"github.com/mzyas/albiagent/runtime/internal/types"
)

// StreamableHttpMcpTransportOptions configures NewStreamableHttpMcpTransport.
type StreamableHttpMcpTransportOptions struct {
	ScopedSecrets    types.ScopedSecretResolver
	KnownSecrets     *secretBag
	MaxResponseBytes int
}

// StreamableHttpMcpTransport communicates with a Streamable HTTP JSON-RPC 2.0 MCP server (JSON + SSE).
type StreamableHttpMcpTransport struct {
	config           McpServerConfig
	client           *http.Client
	scopedSecrets    types.ScopedSecretResolver
	knownSecrets     *secretBag
	defaultTimeout   time.Duration
	maxResponseBytes int

	nextID    atomic.Int64
	mu        sync.Mutex
	sessionID string
	closed    bool
}

// NewStreamableHttpMcpTransport constructs an HTTP+SSE MCP transport bound to config.
func NewStreamableHttpMcpTransport(cfg McpServerConfig, opts StreamableHttpMcpTransportOptions) *StreamableHttpMcpTransport {
	client := cfg.HTTPClient
	if client == nil {
		client = http.DefaultClient
	}
	secrets := opts.KnownSecrets
	if secrets == nil {
		secrets = newSecretBag()
	}
	timeout := DefaultMCPTimeout
	if cfg.TimeoutMs > 0 {
		timeout = time.Duration(cfg.TimeoutMs) * time.Millisecond
	}
	maxResp := opts.MaxResponseBytes
	if maxResp <= 0 {
		maxResp = MaxMCPMessageBytes
	}
	return &StreamableHttpMcpTransport{
		config:           cfg,
		client:           client,
		scopedSecrets:    opts.ScopedSecrets,
		knownSecrets:     secrets,
		defaultTimeout:   timeout,
		maxResponseBytes: maxResp,
	}
}

func (t *StreamableHttpMcpTransport) Request(ctx context.Context, method string, params map[string]any, timeoutOverride time.Duration) (json.RawMessage, error) {
	t.mu.Lock()
	closed := t.closed
	t.mu.Unlock()
	if closed {
		return nil, errors.New("MCP HTTP transport is closed.")
	}
	if ctx != nil && ctx.Err() != nil {
		return nil, errors.New("MCP request aborted.")
	}

	id := t.nextID.Add(1)
	reqBodyObj := map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"method":  method,
	}
	if params != nil {
		reqBodyObj["params"] = params
	}
	bodyBytes, err := json.Marshal(reqBodyObj)
	if err != nil {
		return nil, err
	}

	timeout := t.defaultTimeout
	if timeoutOverride > 0 {
		timeout = timeoutOverride
	}
	baseCtx := ctx
	if baseCtx == nil {
		baseCtx = context.Background()
	}
	reqCtx, cancel := context.WithTimeout(baseCtx, timeout)
	defer cancel()

	res, err := t.sendPost(reqCtx, bodyBytes, timeout)
	if err != nil {
		return nil, t.mapContextErr(ctx, reqCtx, timeout, err)
	}
	defer res.Body.Close()

	ct := strings.ToLower(res.Header.Get("content-type"))
	if strings.Contains(ct, "text/event-stream") {
		rawRes, sseErr := t.readSSEResponse(reqCtx, res.Body, id)
		if sseErr != nil {
			return nil, t.mapContextErr(ctx, reqCtx, timeout, sseErr)
		}
		return rawRes, nil
	}

	rawRes, jsonErr := t.readBoundedJSON(res, id)
	if jsonErr != nil {
		return nil, t.mapContextErr(ctx, reqCtx, timeout, jsonErr)
	}
	return rawRes, nil
}

func (t *StreamableHttpMcpTransport) Notify(ctx context.Context, method string, params map[string]any) error {
	t.mu.Lock()
	closed := t.closed
	t.mu.Unlock()
	if closed {
		return errors.New("MCP HTTP transport is closed.")
	}
	msg := map[string]any{
		"jsonrpc": "2.0",
		"method":  method,
	}
	if params != nil {
		msg["params"] = params
	}
	bodyBytes, err := json.Marshal(msg)
	if err != nil {
		return err
	}

	baseCtx := ctx
	if baseCtx == nil {
		baseCtx = context.Background()
	}
	reqCtx, cancel := context.WithTimeout(baseCtx, t.defaultTimeout)
	defer cancel()

	res, err := t.sendPost(reqCtx, bodyBytes, t.defaultTimeout)
	if err != nil {
		return t.mapContextErr(ctx, reqCtx, t.defaultTimeout, err)
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, 4096))
	_ = res.Body.Close()
	return nil
}

func (t *StreamableHttpMcpTransport) Close() error {
	t.mu.Lock()
	if t.closed {
		t.mu.Unlock()
		return nil
	}
	t.closed = true
	sid := t.sessionID
	t.sessionID = ""
	t.mu.Unlock()

	if sid == "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	hdrs, err := t.buildHeaders(ctx)
	if err != nil {
		return nil
	}
	hdrs.Set("Mcp-Session-Id", sid)
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, t.config.URL, nil)
	if err != nil {
		return nil
	}
	req.Header = hdrs
	if res, derr := t.client.Do(req); derr == nil {
		_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, 4096))
		_ = res.Body.Close()
	}
	return nil
}

func (t *StreamableHttpMcpTransport) sendPost(ctx context.Context, body []byte, _ time.Duration) (*http.Response, error) {
	hdrs, err := t.buildHeaders(ctx)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, t.config.URL, bytes.NewReader(body))
	if err != nil {
		return nil, errors.New(t.knownSecrets.Redact(fmt.Sprintf("MCP HTTP request failed: %s", err.Error())))
	}
	req.Header = hdrs

	res, err := t.client.Do(req)
	if err != nil {
		return nil, errors.New(t.knownSecrets.Redact(fmt.Sprintf("MCP HTTP request failed: %s", err.Error())))
	}

	if sid := res.Header.Get("mcp-session-id"); sid != "" {
		t.mu.Lock()
		t.sessionID = sid
		t.mu.Unlock()
	}

	if res.StatusCode < 200 || res.StatusCode >= 300 {
		snippetBytes, _ := io.ReadAll(io.LimitReader(res.Body, 4096))
		_ = res.Body.Close()
		snippet := strings.TrimSpace(string(snippetBytes))
		if r := []rune(snippet); len(r) > 600 {
			snippet = string(r[:600])
		}
		safe := t.knownSecrets.Redact(snippet)
		if safe != "" {
			return nil, fmt.Errorf("MCP HTTP error (%d): %s", res.StatusCode, safe)
		}
		return nil, fmt.Errorf("MCP HTTP error (%d).", res.StatusCode)
	}

	return res, nil
}

func (t *StreamableHttpMcpTransport) buildHeaders(ctx context.Context) (http.Header, error) {
	hdrs := make(http.Header)
	hdrs.Set("Content-Type", "application/json")
	hdrs.Set("Accept", "application/json, text/event-stream")
	hdrs.Set("Mcp-Protocol-Version", MCPProtocolVersion)

	t.mu.Lock()
	sid := t.sessionID
	t.mu.Unlock()
	if sid != "" {
		hdrs.Set("Mcp-Session-Id", sid)
	}
	for k, v := range t.config.Headers {
		hdrs.Set(k, v)
	}
	if len(t.config.SecretHeaders) > 0 {
		if t.scopedSecrets == nil {
			return nil, fmt.Errorf("MCP server %q requires secretScope + Vault SecretResolver.", t.config.ID)
		}
		for hdrName, spec := range t.config.SecretHeaders {
			val, err := t.scopedSecrets.Require(ctx, spec.Secret)
			if err != nil {
				return nil, err
			}
			t.knownSecrets.Add(val)
			hdrs.Set(hdrName, spec.Prefix+val)
		}
	}
	return hdrs, nil
}

func (t *StreamableHttpMcpTransport) readBoundedJSON(res *http.Response, id int64) (json.RawMessage, error) {
	if cl := res.Header.Get("content-length"); cl != "" {
		if n, err := strconv.ParseInt(strings.TrimSpace(cl), 10, 64); err == nil && n > int64(t.maxResponseBytes) {
			return nil, fmt.Errorf("MCP HTTP response exceeded %d byte limit.", t.maxResponseBytes)
		}
	}
	raw, err := io.ReadAll(io.LimitReader(res.Body, int64(t.maxResponseBytes)+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > t.maxResponseBytes {
		return nil, fmt.Errorf("MCP HTTP response exceeded %d byte limit.", t.maxResponseBytes)
	}
	msg, ok := findJSONRPCMessage(raw, id)
	if !ok {
		return nil, fmt.Errorf("MCP HTTP response did not match request id %d.", id)
	}
	if msg.Error != nil {
		errMsg := msg.Error.Message
		if errMsg == "" {
			errMsg = "MCP JSON-RPC error"
		}
		return nil, errors.New(t.knownSecrets.Redact(errMsg))
	}
	return msg.Result, nil
}

func (t *StreamableHttpMcpTransport) readSSEResponse(ctx context.Context, body io.Reader, id int64) (json.RawMessage, error) {
	var foundResult json.RawMessage
	var foundErr error
	done := false
	errStop := errors.New("mcp_sse_found")

	err := provider.ParseSSEData(ctx, body, t.maxResponseBytes, func(_, data string) error {
		if data == "[DONE]" {
			return nil
		}
		msg, ok := findJSONRPCMessage([]byte(data), id)
		if !ok {
			return nil
		}
		done = true
		if msg.Error != nil {
			errMsg := msg.Error.Message
			if errMsg == "" {
				errMsg = "MCP JSON-RPC error"
			}
			foundErr = errors.New(t.knownSecrets.Redact(errMsg))
			return errStop
		}
		foundResult = msg.Result
		return errStop
	})

	if done {
		if foundErr != nil {
			return nil, foundErr
		}
		return foundResult, nil
	}
	if err != nil && !errors.Is(err, errStop) {
		return nil, errors.New(t.knownSecrets.Redact(err.Error()))
	}
	return nil, fmt.Errorf("MCP SSE stream ended before returning response id %d.", id)
}

func (t *StreamableHttpMcpTransport) mapContextErr(parentCtx, reqCtx context.Context, timeout time.Duration, orig error) error {
	if parentCtx != nil && parentCtx.Err() != nil {
		return errors.New("MCP request aborted.")
	}
	if errors.Is(reqCtx.Err(), context.DeadlineExceeded) {
		return fmt.Errorf("MCP HTTP request timed out after %dms.", timeout.Milliseconds())
	}
	return errors.New(t.knownSecrets.Redact(orig.Error()))
}

type rpcEnvelope struct {
	ID     any             `json:"id"`
	Result json.RawMessage `json:"result"`
	Error  *struct {
		Message string `json:"message"`
	} `json:"error"`
}

func findJSONRPCMessage(raw []byte, wantID int64) (rpcEnvelope, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return rpcEnvelope{}, false
	}
	if trimmed[0] == '[' {
		var items []rpcEnvelope
		if err := json.Unmarshal(trimmed, &items); err != nil {
			return rpcEnvelope{}, false
		}
		for _, item := range items {
			if id, ok := parseJSONRPCID(item.ID); ok && id == wantID {
				return item, true
			}
		}
		return rpcEnvelope{}, false
	}
	var one rpcEnvelope
	if err := json.Unmarshal(trimmed, &one); err != nil {
		return rpcEnvelope{}, false
	}
	if id, ok := parseJSONRPCID(one.ID); ok && id == wantID {
		return one, true
	}
	return rpcEnvelope{}, false
}
