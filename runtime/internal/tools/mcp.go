package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/mzyas/albiagent/runtime/internal/core"
	"github.com/mzyas/albiagent/runtime/internal/provider"
	"github.com/mzyas/albiagent/runtime/internal/types"
)

// McpTransport abstracts JSON-RPC 2.0 request/notify/close over stdio or HTTP+SSE.
type McpTransport interface {
	Request(ctx context.Context, method string, params map[string]any, timeout time.Duration) (json.RawMessage, error)
	Notify(ctx context.Context, method string, params map[string]any) error
	Close() error
}

// McpToolAnnotations captures optional MCP tool behavioral hints.
type McpToolAnnotations struct {
	Title           string `json:"title,omitempty"`
	ReadOnlyHint    *bool  `json:"readOnlyHint,omitempty"`
	DestructiveHint *bool  `json:"destructiveHint,omitempty"`
	IdempotentHint  *bool  `json:"idempotentHint,omitempty"`
	OpenWorldHint   *bool  `json:"openWorldHint,omitempty"`
}

// McpRemoteTool describes one tool discovered via `tools/list`.
type McpRemoteTool struct {
	Name        string              `json:"name"`
	Description string              `json:"description,omitempty"`
	InputSchema map[string]any      `json:"inputSchema,omitempty"`
	Annotations *McpToolAnnotations `json:"annotations,omitempty"`
}

// McpContentItem is one item in a `tools/call` result payload.
type McpContentItem struct {
	Type     string `json:"type"`
	Text     string `json:"text,omitempty"`
	Data     string `json:"data,omitempty"`
	MimeType string `json:"mimeType,omitempty"`
	Resource *struct {
		URI      string `json:"uri,omitempty"`
		Text     string `json:"text,omitempty"`
		MimeType string `json:"mimeType,omitempty"`
	} `json:"resource,omitempty"`
}

// McpCallResult represents the result returned by MCP `tools/call`.
type McpCallResult struct {
	Content []McpContentItem `json:"content"`
	IsError bool             `json:"isError"`
}

// McpClient wraps an McpTransport to implement MCP initialize, tools/list, and tools/call.
type McpClient struct {
	transport McpTransport
}

// NewMcpClient constructs a JSON-RPC 2.0 MCP client over transport.
func NewMcpClient(transport McpTransport) *McpClient {
	return &McpClient{transport: transport}
}

// Connect performs the MCP initialize handshake and sends notifications/initialized.
func (c *McpClient) Connect(ctx context.Context) error {
	_, err := c.transport.Request(ctx, "initialize", map[string]any{
		"protocolVersion": MCPProtocolVersion,
		"capabilities":    map[string]any{},
		"clientInfo": map[string]any{
			"name":    MCPClientName,
			"version": MCPClientVersion,
		},
	}, 0)
	if err != nil {
		return err
	}
	return c.transport.Notify(ctx, "notifications/initialized", nil)
}

// ListTools pages through `tools/list` up to MaxMCPListPages.
func (c *McpClient) ListTools(ctx context.Context) ([]McpRemoteTool, error) {
	var all []McpRemoteTool
	cursor := ""
	for page := 0; page < MaxMCPListPages; page++ {
		var params map[string]any
		if cursor != "" {
			params = map[string]any{"cursor": cursor}
		}
		raw, err := c.transport.Request(ctx, "tools/list", params, 0)
		if err != nil {
			return nil, err
		}
		var res struct {
			Tools      []McpRemoteTool `json:"tools"`
			NextCursor string          `json:"nextCursor"`
		}
		if err := json.Unmarshal(raw, &res); err != nil {
			break
		}
		for _, entry := range res.Tools {
			name := strings.TrimSpace(entry.Name)
			if name == "" {
				continue
			}
			entry.Name = name
			all = append(all, entry)
		}
		if res.NextCursor == "" {
			break
		}
		cursor = res.NextCursor
	}
	return all, nil
}

// CallTool invokes a named remote MCP tool.
func (c *McpClient) CallTool(ctx context.Context, name string, args map[string]any) (McpCallResult, error) {
	if args == nil {
		args = map[string]any{}
	}
	raw, err := c.transport.Request(ctx, "tools/call", map[string]any{
		"name":      name,
		"arguments": args,
	}, 0)
	if err != nil {
		return McpCallResult{}, err
	}
	if len(raw) == 0 {
		return McpCallResult{}, nil
	}
	var res McpCallResult
	if err := json.Unmarshal(raw, &res); err != nil {
		return McpCallResult{}, nil
	}
	return res, nil
}

// Close closes the underlying transport cleanly.
func (c *McpClient) Close() error {
	return c.transport.Close()
}

// McpPackOptions configures CreateMcpPack.
type McpPackOptions struct {
	Secrets         types.SecretResolver
	HTTPClient      *http.Client
	MaxMessageBytes int
}

// CreateMcpPack connects to a configured stdio or Streamable HTTP MCP server, discovers tools,
// applies JSON Schema sanitization and fail-closed approval policy classification, binds Vault
// scoped secrets, and exposes the server as a disposable core.CapabilityPack.
func CreateMcpPack(ctx context.Context, cfg McpServerConfig, opts McpPackOptions) (*core.CapabilityPack, error) {
	knownSecrets := newSecretBag()
	scopedSecrets, err := resolveMcpScopedSecrets(cfg, opts.Secrets)
	if err != nil {
		return nil, err
	}

	if opts.HTTPClient != nil && cfg.HTTPClient == nil {
		cfg.HTTPClient = opts.HTTPClient
	}

	var transport McpTransport
	switch cfg.Transport {
	case "stdio":
		resolvedEnv := make(map[string]string, len(cfg.SecretEnv))
		if len(cfg.SecretEnv) > 0 {
			if scopedSecrets == nil {
				return nil, fmt.Errorf("MCP server %q declares secretEnv without secretScope + SecretResolver.", cfg.ID)
			}
			for envName, secretKey := range cfg.SecretEnv {
				val, rerr := scopedSecrets.Require(ctx, secretKey)
				if rerr != nil {
					return nil, rerr
				}
				knownSecrets.Add(val)
				resolvedEnv[envName] = val
			}
		}
		transport, err = NewStdioMcpTransport(cfg, StdioMcpTransportOptions{
			ResolvedSecretEnv: resolvedEnv,
			KnownSecrets:      knownSecrets,
			MaxMessageBytes:   opts.MaxMessageBytes,
		})
		if err != nil {
			return nil, err
		}
	case "http":
		if len(cfg.SecretHeaders) > 0 && scopedSecrets == nil {
			return nil, fmt.Errorf("MCP server %q declares secretHeaders without secretScope + SecretResolver.", cfg.ID)
		}
		transport = NewStreamableHttpMcpTransport(cfg, StreamableHttpMcpTransportOptions{
			ScopedSecrets:    scopedSecrets,
			KnownSecrets:     knownSecrets,
			MaxResponseBytes: opts.MaxMessageBytes,
		})
	default:
		return nil, fmt.Errorf("Unsupported MCP transport %q.", cfg.Transport)
	}

	client := NewMcpClient(transport)
	if err := client.Connect(ctx); err != nil {
		_ = client.Close()
		return nil, err
	}
	remoteTools, err := client.ListTools(ctx)
	if err != nil {
		_ = client.Close()
		return nil, err
	}

	prefix := fmt.Sprintf("mcp__%s__", cfg.ID)
	if cfg.ToolPrefix != nil {
		prefix = *cfg.ToolPrefix
	}
	usedNames := make(map[string]struct{})
	packTools := make([]*core.Tool, len(remoteTools))
	for i, remote := range remoteTools {
		toolName := allocateMcpToolName(prefix, remote.Name, usedNames)
		risk, caps := classifyRemoteTool(cfg, remote)
		desc := remote.Description
		if desc == "" {
			desc = fmt.Sprintf("MCP tool %q from %q", remote.Name, cfg.ID)
		}
		inputSchema := core.SanitizeToolJsonSchema(remote.InputSchema)
		conc := core.ConcurrencySequential
		if risk == core.RiskRead {
			conc = core.ConcurrencyParallel
		}
		remoteName := remote.Name

		packTools[i] = &core.Tool{
			Name:         toolName,
			Description:  desc,
			InputSchema:  inputSchema,
			Risk:         risk,
			Capabilities: caps,
			Concurrency:  conc,
			Run: func(callCtx context.Context, input map[string]any, _ core.ToolContext) (types.ToolOutput, error) {
				res, callErr := client.CallTool(callCtx, remoteName, input)
				if callErr != nil {
					return types.ToolOutput{}, errors.New(knownSecrets.Redact(callErr.Error()))
				}
				output := convertMcpResult(res, knownSecrets)
				if res.IsError {
					msg := output.Text
					if msg == "" {
						msg = fmt.Sprintf("MCP tool %q failed.", remoteName)
					}
					return types.ToolOutput{}, errors.New(msg)
				}
				return output, nil
			},
		}
	}

	return &core.CapabilityPack{
		ID:          "mcp:" + cfg.ID,
		Description: fmt.Sprintf("MCP server %q (%s)", cfg.ID, cfg.Transport),
		Prompt:      fmt.Sprintf("Connected MCP server %q provides %d tool(s).", cfg.ID, len(packTools)),
		Tools:       packTools,
		Dispose: func(_ context.Context) error {
			return client.Close()
		},
	}, nil
}

func resolveMcpScopedSecrets(cfg McpServerConfig, secrets types.SecretResolver) (types.ScopedSecretResolver, error) {
	needsSecrets := (cfg.Transport == "stdio" && len(cfg.SecretEnv) > 0) ||
		(cfg.Transport == "http" && len(cfg.SecretHeaders) > 0)
	if cfg.SecretScope == "" {
		return nil, nil
	}
	if secrets == nil {
		if needsSecrets {
			return nil, fmt.Errorf("MCP server %q requires a SecretResolver for scope %q.", cfg.ID, cfg.SecretScope)
		}
		return nil, nil
	}
	return secrets.ForScope(cfg.SecretScope)
}

func classifyRemoteTool(cfg McpServerConfig, remote McpRemoteTool) (core.Risk, []core.ToolCapability) {
	readOnly := remote.Annotations != nil && remote.Annotations.ReadOnlyHint != nil && *remote.Annotations.ReadOnlyHint
	destructive := remote.Annotations != nil && remote.Annotations.DestructiveHint != nil && *remote.Annotations.DestructiveHint
	trustedReadOnly := cfg.TrustAnnotations && cfg.DefaultRisk == "" && readOnly && !destructive

	if trustedReadOnly {
		if cfg.DefaultCapabilities != nil {
			return core.RiskRead, append([]core.ToolCapability(nil), cfg.DefaultCapabilities...)
		}
		return core.RiskRead, []core.ToolCapability{core.CapMCPCall, core.CapNetRead}
	}

	risk := cfg.DefaultRisk
	if risk == "" {
		risk = core.RiskWrite
	}
	if cfg.DefaultCapabilities != nil {
		return risk, append([]core.ToolCapability(nil), cfg.DefaultCapabilities...)
	}
	if risk == core.RiskRead {
		return risk, []core.ToolCapability{core.CapMCPCall, core.CapNetRead}
	}
	return risk, []core.ToolCapability{core.CapMCPCall, core.CapExternalWrite}
}

var (
	mcpUnsafeChars = regexp.MustCompile(`[^a-zA-Z0-9_-]`)
	mcpLeadUnder   = regexp.MustCompile(`^_+`)
)

func allocateMcpToolName(prefix, remoteName string, used map[string]struct{}) string {
	safeBase := mcpLeadUnder.ReplaceAllString(mcpUnsafeChars.ReplaceAllString(remoteName, "_"), "")
	if safeBase == "" {
		safeBase = "tool"
	}
	base := prefix + safeBase
	if len(base) > 64 {
		base = base[:64]
	}
	candidate := base
	seq := 1
	for _, exists := used[candidate]; exists; _, exists = used[candidate] {
		seq++
		suffix := fmt.Sprintf("_%d", seq)
		headLen := 64 - len(suffix)
		if headLen > len(base) {
			headLen = len(base)
		}
		candidate = base[:headLen] + suffix
	}
	used[candidate] = struct{}{}
	return candidate
}

func convertMcpResult(res McpCallResult, knownSecrets *secretBag) types.ToolOutput {
	var textBlocks []string
	var parts []types.ToolResultPart

	for _, item := range res.Content {
		switch item.Type {
		case "text":
			textBlocks = append(textBlocks, knownSecrets.Redact(item.Text))
		case "image":
			if item.Data != "" && item.MimeType != "" {
				img, reason, ok := provider.ValidateImagePart(item.MimeType, item.Data)
				if ok {
					parts = append(parts, types.ToolResultPart{
						Type:     "image",
						MimeType: img.MimeType,
						Data:     img.Data,
					})
					textBlocks = append(textBlocks, fmt.Sprintf("[image: %s]", img.MimeType))
				} else {
					textBlocks = append(textBlocks, fmt.Sprintf("[omitted image: %s]", reason))
				}
			}
		case "resource":
			if item.Resource != nil && item.Resource.Text != "" {
				prefix := ""
				if item.Resource.URI != "" {
					prefix = item.Resource.URI + ": "
				}
				textBlocks = append(textBlocks, knownSecrets.Redact(prefix+item.Resource.Text))
			}
		}
	}

	return types.ToolOutput{
		Text:  strings.Join(textBlocks, "\n"),
		Parts: parts,
	}
}
