package tools

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/mzyas/albiagent/runtime/internal/core"
)

const (
	MCPProtocolVersion = "2025-03-26"
	MCPClientName      = "albiagent"
	MCPClientVersion   = "0.0.1"
	MaxMCPMessageBytes = 16 * 1024 * 1024
	DefaultMCPTimeout  = 30 * time.Second
	MaxMCPListPages    = 20
)

var (
	mcpServerIDPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,31}$`)
	mcpSafePrefixPat   = regexp.MustCompile(`^[a-zA-Z0-9_-]{0,40}$`)
	mcpHeaderNamePat   = regexp.MustCompile(`^[!#$%&'*+\-.^_` + "`" + `|~0-9A-Za-z]+$`)
	mcpEnvNamePat      = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	mcpCredentialWords = regexp.MustCompile(`accesskey|apikey|authentication|authorization|bearer|cookie|credential|passw|privatekey|secret|signature`)
	mcpCredentialParts = map[string]struct{}{"auth": {}, "authn": {}, "authz": {}, "jwt": {}, "key": {}, "pwd": {}, "sig": {}}
)

// McpHttpSecretHeaderSpec specifies how an HTTP header resolves a secret from Vault.
type McpHttpSecretHeaderSpec struct {
	Secret string
	Prefix string
}

// McpServerConfig represents a validated stdio or Streamable HTTP MCP server entry.
type McpServerConfig struct {
	ID                  string
	Transport           string // "stdio" | "http"
	SecretScope         string
	ToolPrefix          *string
	DefaultRisk         core.Risk
	DefaultCapabilities []core.ToolCapability
	TrustAnnotations    bool
	TimeoutMs           int

	// stdio fields
	Command   string
	Args      []string
	Cwd       string
	Env       map[string]string
	SecretEnv map[string]string

	// http fields
	URL           string
	Headers       map[string]string
	SecretHeaders map[string]McpHttpSecretHeaderSpec
	HTTPClient    *http.Client
}

func hasControlChar(s string) bool {
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return true
		}
	}
	return false
}

func isCredentialLikeName(name string) bool {
	lower := strings.ToLower(name)
	compact := strings.NewReplacer("-", "", "_", "", ".", "").Replace(lower)
	if mcpCredentialWords.MatchString(compact) {
		return true
	}
	parts := strings.FieldsFunc(lower, func(r rune) bool {
		return r == '-' || r == '_' || r == '.'
	})
	for _, part := range parts {
		if _, ok := mcpCredentialParts[part]; ok || strings.HasSuffix(part, "token") {
			return true
		}
	}
	return false
}

func validateMcpString(v any, label string, maxRunes int) (string, error) {
	s, ok := v.(string)
	if !ok {
		return "", fmt.Errorf("%s must be a string.", label)
	}
	trimmed := strings.TrimSpace(s)
	if trimmed == "" || utf8.RuneCountInString(trimmed) > maxRunes || hasControlChar(trimmed) {
		return "", fmt.Errorf("%s is invalid or empty.", label)
	}
	return trimmed, nil
}

func isLoopbackHost(hostname string) bool {
	lower := strings.ToLower(hostname)
	return lower == "localhost" || lower == "127.0.0.1" || lower == "[::1]" || lower == "::1"
}

func parseMcpHTTPURL(raw any, label string, hasSecretHeaders bool) (string, error) {
	urlText, err := validateMcpString(raw, label, 2048)
	if err != nil {
		return "", err
	}
	if strings.ContainsRune(urlText, '#') {
		return "", fmt.Errorf("%s must not contain a # fragment.", label)
	}
	parsed, err := url.Parse(urlText)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return "", fmt.Errorf("%s is not a valid URL.", label)
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return "", fmt.Errorf("%s must use http:// or https://.", label)
	}
	if parsed.User != nil {
		return "", fmt.Errorf("%s must not embed credentials; use secretScope + secretHeaders.", label)
	}
	for paramName := range parsed.Query() {
		if isCredentialLikeName(paramName) {
			return "", fmt.Errorf(
				"%s must not contain credential-like query parameter %q; use secretScope + secretHeaders.",
				label, paramName,
			)
		}
	}
	if parsed.Scheme == "http" && hasSecretHeaders && !isLoopbackHost(parsed.Hostname()) {
		return "", fmt.Errorf("%s must use https:// when secretHeaders are configured on a non-loopback host.", label)
	}
	return urlText, nil
}

func parseExactInt(v any) (int, bool) {
	switch x := v.(type) {
	case int:
		return x, true
	case int64:
		return int(x), true
	case json.Number:
		if strings.ContainsAny(x.String(), ".eE") {
			return 0, false
		}
		i, err := x.Int64()
		if err != nil {
			return 0, false
		}
		return int(i), true
	case float64:
		if float64(int(x)) == x {
			return int(x), true
		}
		return 0, false
	default:
		return 0, false
	}
}

func validateMcpCommon(id string, obj map[string]any) (McpServerConfig, error) {
	out := McpServerConfig{ID: id}
	if v, ok := obj["secretScope"]; ok {
		s, err := validateMcpString(v, fmt.Sprintf("mcpServers.%s.secretScope", id), 64)
		if err != nil {
			return McpServerConfig{}, err
		}
		out.SecretScope = s
	}
	if v, ok := obj["toolPrefix"]; ok {
		s, isStr := v.(string)
		if !isStr || !mcpSafePrefixPat.MatchString(s) {
			return McpServerConfig{}, fmt.Errorf("mcpServers.%s.toolPrefix is invalid.", id)
		}
		out.ToolPrefix = &s
	}
	if v, ok := obj["defaultRisk"]; ok {
		s, _ := v.(string)
		switch core.Risk(s) {
		case core.RiskRead, core.RiskWrite, core.RiskExec:
			out.DefaultRisk = core.Risk(s)
		default:
			return McpServerConfig{}, fmt.Errorf("mcpServers.%s.defaultRisk must be read, write, or exec.", id)
		}
	}
	if v, ok := obj["defaultCapabilities"]; ok {
		arr, isArr := v.([]any)
		if !isArr {
			return McpServerConfig{}, fmt.Errorf("mcpServers.%s.defaultCapabilities must be an array of strings.", id)
		}
		caps := make([]core.ToolCapability, len(arr))
		for i, item := range arr {
			s, isStr := item.(string)
			if !isStr || s == "" {
				return McpServerConfig{}, fmt.Errorf("mcpServers.%s.defaultCapabilities must be an array of strings.", id)
			}
			caps[i] = core.ToolCapability(s)
		}
		out.DefaultCapabilities = caps
	}
	if v, ok := obj["trustAnnotations"]; ok {
		b, isBool := v.(bool)
		if !isBool {
			return McpServerConfig{}, fmt.Errorf("mcpServers.%s.trustAnnotations must be a boolean.", id)
		}
		out.TrustAnnotations = b
	}
	if v, ok := obj["timeoutMs"]; ok {
		ms, isInt := parseExactInt(v)
		if !isInt || ms <= 0 || ms > 600_000 {
			return McpServerConfig{}, fmt.Errorf("mcpServers.%s.timeoutMs must be an integer between 1 and 600000.", id)
		}
		out.TimeoutMs = ms
	}
	return out, nil
}

// ValidateMcpServerConfig validates one MCP server entry ("stdio" or "http"), rejecting hardcoded credentials.
func ValidateMcpServerConfig(id string, raw map[string]any) (McpServerConfig, error) {
	if !mcpServerIDPattern.MatchString(id) {
		return McpServerConfig{}, fmt.Errorf("Invalid MCP server id %q.", id)
	}
	if raw == nil {
		return McpServerConfig{}, fmt.Errorf("mcpServers.%s must be an object.", id)
	}
	common, err := validateMcpCommon(id, raw)
	if err != nil {
		return McpServerConfig{}, err
	}

	transport, _ := raw["transport"].(string)
	switch transport {
	case "stdio":
		command, err := validateMcpString(raw["command"], fmt.Sprintf("mcpServers.%s.command", id), 1024)
		if err != nil {
			return McpServerConfig{}, err
		}
		var args []string
		if rawArgs, ok := raw["args"]; ok {
			arr, isArr := rawArgs.([]any)
			if !isArr {
				return McpServerConfig{}, fmt.Errorf("mcpServers.%s.args must be an array of strings.", id)
			}
			args = make([]string, len(arr))
			for i, a := range arr {
				s, isStr := a.(string)
				if !isStr {
					return McpServerConfig{}, fmt.Errorf("mcpServers.%s.args must be an array of strings.", id)
				}
				args[i] = s
			}
		}
		var cwd string
		if rawCwd, ok := raw["cwd"]; ok {
			cwd, err = validateMcpString(rawCwd, fmt.Sprintf("mcpServers.%s.cwd", id), 1024)
			if err != nil {
				return McpServerConfig{}, err
			}
		}
		var env map[string]string
		if rawEnv, ok := raw["env"]; ok {
			envObj, isObj := rawEnv.(map[string]any)
			if !isObj || envObj == nil {
				return McpServerConfig{}, fmt.Errorf("mcpServers.%s.env must be an object.", id)
			}
			env = make(map[string]string, len(envObj))
			for key, val := range envObj {
				if !mcpEnvNamePat.MatchString(key) {
					return McpServerConfig{}, fmt.Errorf("Invalid env var name %q in mcpServers.%s.env.", key, id)
				}
				if isCredentialLikeName(key) {
					return McpServerConfig{}, fmt.Errorf(
						"Static env %q in mcpServers.%s.env looks like a credential; store it in the Vault and reference it via secretEnv.",
						key, id,
					)
				}
				valStr, isStr := val.(string)
				if !isStr || hasControlChar(valStr) {
					return McpServerConfig{}, fmt.Errorf("Invalid env value for %q in mcpServers.%s.env.", key, id)
				}
				env[key] = valStr
			}
		}
		var secretEnv map[string]string
		if rawSecEnv, ok := raw["secretEnv"]; ok {
			secObj, isObj := rawSecEnv.(map[string]any)
			if !isObj || secObj == nil {
				return McpServerConfig{}, fmt.Errorf("mcpServers.%s.secretEnv must be an object.", id)
			}
			secretEnv = make(map[string]string, len(secObj))
			for envName, secKey := range secObj {
				if !mcpEnvNamePat.MatchString(envName) {
					return McpServerConfig{}, fmt.Errorf("Invalid env var name %q in mcpServers.%s.secretEnv.", envName, id)
				}
				keyStr, verr := validateMcpString(secKey, fmt.Sprintf("mcpServers.%s.secretEnv.%s", id, envName), 64)
				if verr != nil {
					return McpServerConfig{}, verr
				}
				secretEnv[envName] = keyStr
			}
		}
		common.Transport = "stdio"
		common.Command = command
		common.Args = args
		common.Cwd = cwd
		common.Env = env
		common.SecretEnv = secretEnv
		return common, nil

	case "http":
		secMap, _ := raw["secretHeaders"].(map[string]any)
		hasSecHeaders := len(secMap) > 0
		urlStr, err := parseMcpHTTPURL(raw["url"], fmt.Sprintf("mcpServers.%s.url", id), hasSecHeaders)
		if err != nil {
			return McpServerConfig{}, err
		}
		var headers map[string]string
		if rawHdrs, ok := raw["headers"]; ok {
			hdrObj, isObj := rawHdrs.(map[string]any)
			if !isObj || hdrObj == nil {
				return McpServerConfig{}, fmt.Errorf("mcpServers.%s.headers must be an object.", id)
			}
			headers = make(map[string]string, len(hdrObj))
			for name, val := range hdrObj {
				if !mcpHeaderNamePat.MatchString(name) {
					return McpServerConfig{}, fmt.Errorf("Invalid header name %q in mcpServers.%s.headers.", name, id)
				}
				if isCredentialLikeName(name) {
					return McpServerConfig{}, fmt.Errorf(
						"Static header %q in mcpServers.%s.headers looks like a credential; store it in the Vault and reference it via secretHeaders.",
						name, id,
					)
				}
				valStr, isStr := val.(string)
				if !isStr || hasControlChar(valStr) {
					return McpServerConfig{}, fmt.Errorf("Invalid value for header %q in mcpServers.%s.headers.", name, id)
				}
				headers[name] = valStr
			}
		}
		var secretHeaders map[string]McpHttpSecretHeaderSpec
		if rawSecHdrs, ok := raw["secretHeaders"]; ok {
			secObj, isObj := rawSecHdrs.(map[string]any)
			if !isObj || secObj == nil {
				return McpServerConfig{}, fmt.Errorf("mcpServers.%s.secretHeaders must be an object.", id)
			}
			secretHeaders = make(map[string]McpHttpSecretHeaderSpec, len(secObj))
			for name, rawSpec := range secObj {
				if !mcpHeaderNamePat.MatchString(name) {
					return McpServerConfig{}, fmt.Errorf("Invalid header name %q in mcpServers.%s.secretHeaders.", name, id)
				}
				specObj, isSpec := rawSpec.(map[string]any)
				if !isSpec || specObj == nil {
					return McpServerConfig{}, fmt.Errorf("mcpServers.%s.secretHeaders.%s must be an object.", id, name)
				}
				secretName, verr := validateMcpString(specObj["secret"], fmt.Sprintf("mcpServers.%s.secretHeaders.%s.secret", id, name), 64)
				if verr != nil {
					return McpServerConfig{}, verr
				}
				var prefix string
				if rawPrefix, hasPrefix := specObj["prefix"]; hasPrefix {
					pStr, isStr := rawPrefix.(string)
					if !isStr || hasControlChar(pStr) || utf8.RuneCountInString(pStr) > 64 {
						return McpServerConfig{}, fmt.Errorf("Invalid prefix in mcpServers.%s.secretHeaders.%s.prefix.", id, name)
					}
					prefix = pStr
				}
				secretHeaders[name] = McpHttpSecretHeaderSpec{Secret: secretName, Prefix: prefix}
			}
		}
		common.Transport = "http"
		common.URL = urlStr
		common.Headers = headers
		common.SecretHeaders = secretHeaders
		return common, nil

	default:
		return McpServerConfig{}, fmt.Errorf(`mcpServers.%s.transport must be "stdio" or "http".`, id)
	}
}

// ParseMcpConfig parses an `mcp.json` file `{ "mcpServers": { ... } }`, preserving server declaration order.
func ParseMcpConfig(text string) ([]McpServerConfig, error) {
	dec := json.NewDecoder(strings.NewReader(text))
	dec.UseNumber()
	var rootAny any
	if err := dec.Decode(&rootAny); err != nil {
		return nil, errors.New("mcp.json is not valid JSON.")
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return nil, errors.New("mcp.json is not valid JSON.")
	}
	rootObj, ok := rootAny.(map[string]any)
	if !ok || rootObj == nil {
		return nil, errors.New("mcp.json must contain a JSON object.")
	}
	for k := range rootObj {
		if k != "mcpServers" {
			return nil, fmt.Errorf("Unknown top-level field %q in mcp.json.", k)
		}
	}
	rawServers, exists := rootObj["mcpServers"]
	if !exists {
		return nil, nil
	}
	serversMap, ok := rawServers.(map[string]any)
	if !ok || serversMap == nil {
		return nil, errors.New(`"mcpServers" in mcp.json must be an object.`)
	}

	keys := orderedObjectFieldKeys(text, "mcpServers")
	if len(keys) != len(serversMap) {
		keys = make([]string, 0, len(serversMap))
		for k := range serversMap {
			keys = append(keys, k)
		}
	}

	configs := make([]McpServerConfig, 0, len(keys))
	for _, id := range keys {
		entry, _ := serversMap[id].(map[string]any)
		cfg, err := ValidateMcpServerConfig(id, entry)
		if err != nil {
			return nil, err
		}
		configs = append(configs, cfg)
	}
	return configs, nil
}

func orderedObjectFieldKeys(text, fieldName string) []string {
	var rawRoot map[string]json.RawMessage
	if err := json.Unmarshal([]byte(text), &rawRoot); err != nil {
		return nil
	}
	sub, ok := rawRoot[fieldName]
	if !ok || len(sub) == 0 {
		return nil
	}
	dec := json.NewDecoder(bytes.NewReader(sub))
	tok, err := dec.Token()
	if err != nil {
		return nil
	}
	if delim, ok := tok.(json.Delim); !ok || delim != '{' {
		return nil
	}
	var keys []string
	for dec.More() {
		kTok, err := dec.Token()
		if err != nil {
			return nil
		}
		key, ok := kTok.(string)
		if !ok {
			return nil
		}
		var discard json.RawMessage
		if err := dec.Decode(&discard); err != nil {
			return nil
		}
		keys = append(keys, key)
	}
	return keys
}

// LoadMcpConfig reads and validates a user-level mcp.json file; missing files return nil, nil.
func LoadMcpConfig(filePath string) ([]McpServerConfig, error) {
	data, err := os.ReadFile(filePath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("Cannot read %s.", filePath)
	}
	return ParseMcpConfig(string(data))
}
