package vault

import (
	"fmt"
	"net/url"
	"regexp"
	"strings"

	"github.com/mzyas/albiagent/runtime/internal/types"
)

const maskToken = "••••"

var (
	allowedQueryRe   = regexp.MustCompile(`^(api-version|version)$`)
	safeQueryValueRe = regexp.MustCompile(`^[0-9A-Za-z._-]{1,32}$`)
	credentialWords  = regexp.MustCompile(`accesskey|apikey|authentication|authorization|bearer|cookie|credential|passw|privatekey|secret|signature`)
	credentialParts  = map[string]struct{}{
		"auth":  {},
		"authn": {},
		"authz": {},
		"jwt":   {},
		"key":   {},
		"pwd":   {},
		"sig":   {},
	}
)

// ParseBaseURL validates a provider base URL using the exact rules from @albiagent/vault.
func ParseBaseURL(raw string, label string, api ...types.WireAPI) (*url.URL, error) {
	if raw == "" || strings.ContainsAny(raw, "\x00\r\n\t ") {
		return nil, NewError(ErrInvalid, fmt.Sprintf("%s is not a valid URL.", label))
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" || u.Hostname() == "" {
		return nil, NewError(ErrInvalid, fmt.Sprintf("%s is not a valid URL.", label))
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return nil, NewError(ErrInvalid, fmt.Sprintf("%s must start with http:// or https://.", label))
	}
	if u.User != nil {
		return nil, NewError(ErrInvalid, fmt.Sprintf("%s must not embed credentials; put keys in the vault.", label))
	}
	if strings.Contains(raw, "#") {
		return nil, NewError(ErrInvalid, fmt.Sprintf("%s must not have a fragment (#…).", label))
	}
	var wireAPI types.WireAPI
	if len(api) > 0 {
		wireAPI = api[0]
	}
	if wireAPI == types.WireAPIAnthropicMessages && strings.Contains(raw, "?") {
		return nil, NewError(
			ErrInvalid,
			fmt.Sprintf("%s must not have a query string for an %s provider: the request path would end up inside it.", label, types.WireAPIAnthropicMessages),
		)
	}
	for _, pair := range parseQueryPairs(u.RawQuery) {
		if !isAllowedQueryParam(pair.name, pair.value) {
			return nil, NewError(
				ErrInvalid,
				fmt.Sprintf("%s may only contain a version query parameter (api-version or version); store credentials as the provider's API key in the vault.", label),
			)
		}
	}
	return u, nil
}

// BaseURLProblem returns a safe user-facing error message if baseURL is rejected for api, or "".
func BaseURLProblem(baseURL string, api types.WireAPI) string {
	_, err := ParseBaseURL(baseURL, "The base URL", api)
	if err != nil {
		return err.Error()
	}
	return ""
}

// IsCredentialHeader reports whether a header name looks like it carries a credential.
func IsCredentialHeader(name string) bool {
	lower := strings.ToLower(name)
	if credentialWords.MatchString(lower) {
		return true
	}
	for _, part := range strings.FieldsFunc(lower, func(r rune) bool {
		return r == '-' || r == '_' || r == '.'
	}) {
		if _, ok := credentialParts[part]; ok || strings.HasSuffix(part, "token") {
			return true
		}
	}
	return false
}

// MaskBaseURL masks non-version query parameters, embedded userinfo, and fragments for display.
func MaskBaseURL(value string) string {
	u, err := url.Parse(value)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return maskToken
	}
	pairs := parseQueryPairs(u.RawQuery)
	hasUserInfo := u.User != nil
	hasHash := strings.Contains(value, "#")
	allAllowed := true
	for _, p := range pairs {
		if !isAllowedQueryParam(p.name, p.value) {
			allAllowed = false
			break
		}
	}
	if allAllowed && !hasUserInfo && !hasHash {
		return value
	}
	maskedPairs := make([]string, 0, len(pairs))
	for _, p := range pairs {
		val := maskToken
		if isAllowedQueryParam(p.name, p.value) {
			val = url.QueryEscape(p.value)
		}
		maskedPairs = append(maskedPairs, url.QueryEscape(p.name)+"="+val)
	}
	userInfo := ""
	if hasUserInfo {
		userInfo = maskToken + "@"
	}
	queryStr := ""
	if len(maskedPairs) > 0 {
		queryStr = "?" + strings.Join(maskedPairs, "&")
	}
	hashStr := ""
	if hasHash {
		hashStr = "#" + maskToken
	}
	return fmt.Sprintf("%s://%s%s%s%s%s", strings.ToLower(u.Scheme), userInfo, u.Host, u.EscapedPath(), queryStr, hashStr)
}

// MaskAPIKey returns a masked hint for display (first 3 and last 4 runes when >= 16 runes), or nil when empty.
func MaskAPIKey(key string) *string {
	if key == "" {
		return nil
	}
	runes := []rune(key)
	var hint string
	if len(runes) < 16 {
		hint = maskToken
	} else {
		hint = string(runes[:3]) + maskToken + string(runes[len(runes)-4:])
	}
	return &hint
}

// RedactError scrubs occurrences of secret (when length >= 8) from an error's message.
func RedactError(err error, secret string) error {
	if err == nil || len([]rune(secret)) < 8 {
		return err
	}
	msg := err.Error()
	if !strings.Contains(msg, secret) {
		return err
	}
	hint := MaskAPIKey(secret)
	replacement := maskToken
	if hint != nil {
		replacement = *hint
	}
	return fmt.Errorf("%s", strings.ReplaceAll(msg, secret, replacement))
}

type queryPair struct {
	name  string
	value string
}

func parseQueryPairs(rawQuery string) []queryPair {
	if rawQuery == "" {
		return nil
	}
	parts := strings.Split(rawQuery, "&")
	out := make([]queryPair, 0, len(parts))
	for _, part := range parts {
		if part == "" {
			continue
		}
		nameRaw, valRaw, hasEq := strings.Cut(part, "=")
		name, err1 := url.QueryUnescape(nameRaw)
		if err1 != nil {
			name = nameRaw
		}
		val := ""
		if hasEq {
			var err2 error
			val, err2 = url.QueryUnescape(valRaw)
			if err2 != nil {
				val = valRaw
			}
		}
		out = append(out, queryPair{name: name, value: val})
	}
	return out
}

func isAllowedQueryParam(name, value string) bool {
	return allowedQueryRe.MatchString(strings.ToLower(name)) && safeQueryValueRe.MatchString(value)
}
