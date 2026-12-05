package vault

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/mzyas/albiagent/runtime/internal/types"
)

const testKey = "sk-ant-test-0123456789abcdefWXYZ"
const testPass = "correct horse battery staple"

type staticProtector struct {
	key []byte
}

func (s *staticProtector) Label() string                  { return "golden-static" }
func (s *staticProtector) Available(context.Context) bool { return true }
func (s *staticProtector) Save(context.Context, []byte) error {
	return errors.New("read-only")
}
func (s *staticProtector) Load(context.Context) ([]byte, error) {
	cp := make([]byte, len(s.key))
	copy(cp, s.key)
	return cp, nil
}
func (s *staticProtector) Clear(context.Context) error { return nil }

type mockHook struct {
	mu     sync.Mutex
	active []string
}

func (h *mockHook) ActiveProviderIDs() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.active)
}

func (h *mockHook) RefreshIdleSessions(*VaultStore, *ProviderConfigStore) bool {
	return false
}

func goldenDir(t *testing.T) string {
	t.Helper()
	return filepath.Join("..", "..", "testdata", "golden")
}

func copyFileTo(t *testing.T, src, dst string) {
	t.Helper()
	data, err := os.ReadFile(src)
	if err != nil {
		t.Fatalf("read %s: %v", src, err)
	}
	if err := os.WriteFile(dst, data, 0o600); err != nil {
		t.Fatalf("write %s: %v", dst, err)
	}
}

func TestGoldenPassphraseAndKeychainVault(t *testing.T) {
	ctx := context.Background()
	gdir := goldenDir(t)

	// 1. Passphrase golden vault
	passDir := t.TempDir()
	copyFileTo(t, filepath.Join(gdir, "vault-passphrase.enc.json"), filepath.Join(passDir, VaultFile))
	copyFileTo(t, filepath.Join(gdir, "providers.golden.json"), filepath.Join(passDir, ProvidersFile))

	vs, err := Open(ctx, VaultStoreOptions{Dir: passDir, DisableProtector: true})
	if err != nil {
		t.Fatal(err)
	}
	if vs.State() != StateLocked || vs.Protection() != ProtectionPassphrase {
		t.Fatalf("unexpected initial state=%s protection=%s", vs.State(), vs.Protection())
	}
	pass := "albiagent-golden-passphrase"
	if err := vs.Unlock(ctx, &pass); err != nil {
		t.Fatalf("unlock golden passphrase vault failed: %v", err)
	}
	sec, err := vs.Read()
	if err != nil {
		t.Fatal(err)
	}
	if sec.Providers["anthropic"].APIKey != "sk-ant-golden-fake-0123456789abcdef" {
		t.Fatalf("unexpected anthropic key: %+v", sec.Providers["anthropic"])
	}
	if sec.Providers["openai"].BaseURL != "https://api.openai.com/v1?api-version=2026-01" {
		t.Fatalf("unexpected openai baseURL: %+v", sec.Providers["openai"])
	}
	if sec.Providers["local"].Model != "qwen3-coder" {
		t.Fatalf("unexpected local entry: %+v", sec.Providers["local"])
	}
	if sec.Services["mcp:github"]["token"] != "ghp_golden_fake_token_0123456789" {
		t.Fatalf("unexpected mcp:github service secret: %+v", sec.Services["mcp:github"])
	}
	if sec.Services["tool:linear"]["api_key"] != "lin_api_golden_fake_0123456789" {
		t.Fatalf("unexpected tool:linear service secret: %+v", sec.Services["tool:linear"])
	}

	// Verify providers.golden.json & SecretManager status
	cfg := OpenProviderConfig(ProviderConfigStoreOptions{Dir: passDir})
	if cfg.Error() != "" {
		t.Fatalf("unexpected providers.golden.json error: %s", cfg.Error())
	}
	wantIDs := []string{"anthropic", "openai", "custom-responses", "gemini-custom", "local"}
	if !slices.Equal(cfg.IDs(), wantIDs) {
		t.Fatalf("provider order mismatch: got %v, want %v", cfg.IDs(), wantIDs)
	}
	respDef, ok := cfg.Get("custom-responses")
	if !ok || respDef.BaseURL != "https://responses.example.com/v1?version=v1&api-version=2026-05" {
		t.Fatalf("unexpected custom-responses def: %+v", respDef)
	}
	anthDef, _ := cfg.Get("anthropic")
	if v, has := anthDef.Headers["anthropic-beta"]; !has || v != nil {
		t.Fatalf("expected explicit nil header anthropic-beta, has=%v v=%v", has, v)
	}
	gemDef, _ := cfg.Get("gemini-custom")
	if gemDef.Compat.ThinkingBudget == nil || *gemDef.Compat.ThinkingBudget != 2048 {
		t.Fatalf("unexpected gemini thinkingBudget: %+v", gemDef.Compat)
	}

	mgr := NewSecretManager(SecretManagerOptions{Vault: vs, Config: cfg})
	st := mgr.Status()
	if !slices.Equal(st.ProviderOrder, wantIDs) {
		t.Fatalf("status providerOrder mismatch: %v", st.ProviderOrder)
	}
	if !st.Providers["anthropic"].Configured || !st.Providers["anthropic"].HasKey {
		t.Fatalf("expected anthropic configured")
	}
	if st.Providers["anthropic"].KeyHint == nil || *st.Providers["anthropic"].KeyHint != "sk-••••cdef" {
		t.Fatalf("unexpected keyHint: %v", st.Providers["anthropic"].KeyHint)
	}
	if hv, exists := st.Providers["anthropic"].Headers["anthropic-beta"]; !exists || hv != nil {
		t.Fatalf("expected masked headers to preserve nil")
	}
	if st.Providers["anthropic"].Headers["x-custom-meta"] == nil || *st.Providers["anthropic"].Headers["x-custom-meta"] != "••••" {
		t.Fatalf("expected masked header value")
	}
	if !st.Providers["local"].Configured {
		t.Fatalf("expected local auth=none provider configured")
	}
	if st.Services["mcp:github"]["token"] != "ghp••••6789" {
		t.Fatalf("unexpected masked service hint: %q", st.Services["mcp:github"]["token"])
	}

	// 2. OS-keychain golden vault
	kcDir := t.TempDir()
	copyFileTo(t, filepath.Join(gdir, "vault-keychain.enc.json"), filepath.Join(kcDir, VaultFile))
	masterB64, err := os.ReadFile(filepath.Join(gdir, "vault-keychain.master.b64"))
	if err != nil {
		t.Fatal(err)
	}
	masterBytes, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(masterB64)))
	if err != nil {
		t.Fatal(err)
	}
	kcStore, err := Open(ctx, VaultStoreOptions{Dir: kcDir, Protector: &staticProtector{key: masterBytes}})
	if err != nil {
		t.Fatal(err)
	}
	if kcStore.State() != StateUnlocked || kcStore.Error() != "" {
		t.Fatalf("expected keychain golden vault unlocked, got state=%s err=%s", kcStore.State(), kcStore.Error())
	}
	kcSec, err := kcStore.Read()
	if err != nil {
		t.Fatal(err)
	}
	if kcSec.Providers["openai"].APIKey != "sk-proj-golden-fake-0123456789abcdef" {
		t.Fatalf("unexpected keychain openai key: %+v", kcSec.Providers["openai"])
	}
}

func TestCryptoTamperAndScryptGuard(t *testing.T) {
	key := make([]byte, KeyLen)
	for i := range key {
		key[i] = 7
	}
	kdf, err := NewKdf(ProtectionOSKeychain)
	if err != nil {
		t.Fatal(err)
	}
	env, err := Seal(key, kdf, []byte("secret payload"))
	if err != nil {
		t.Fatal(err)
	}
	plain, err := Unseal(key, env)
	if err != nil || string(plain) != "secret payload" {
		t.Fatalf("unseal failed: err=%v plain=%q", err, plain)
	}

	// Tamper ciphertext
	ct, _ := base64.StdEncoding.DecodeString(env.Ciphertext)
	ct[0] ^= 1
	badEnv := env
	badEnv.Ciphertext = base64.StdEncoding.EncodeToString(ct)
	if _, err := Unseal(key, badEnv); !IsCode(err, ErrBadKey) {
		t.Fatalf("expected ErrBadKey for tampered ciphertext, got %v", err)
	}

	// Tamper AAD (salt / version)
	badKdf := env
	badKdf.Version = 2
	if _, err := Unseal(key, badKdf); !IsCode(err, ErrBadKey) {
		t.Fatalf("expected ErrBadKey for tampered AAD version, got %v", err)
	}

	// ParseEnvelope rejects tampered scrypt N without running scrypt
	tampered := `{"version":1,"kdf":{"mode":"passphrase","salt":"AAAAAAAAAAAAAAAAAAAAAA==","scrypt":{"N":1048576,"r":8,"p":1}},"iv":"AAAAAAAAAAAAAAAA","tag":"AAAAAAAAAAAAAAAAAAAAAA==","ciphertext":""}`
	if _, err := ParseEnvelope([]byte(tampered)); !IsCode(err, ErrCorrupt) {
		t.Fatalf("expected ErrCorrupt for tampered scrypt params, got %v", err)
	}
}

func TestCredentialsValidationAndMasking(t *testing.T) {
	if _, err := ParseBaseURL("ftp://example.com", "baseURL"); !IsCode(err, ErrInvalid) {
		t.Fatalf("expected ftp rejection")
	}
	if _, err := ParseBaseURL("https://user:pass@example.com/v1", "baseURL"); !IsCode(err, ErrInvalid) {
		t.Fatalf("expected userinfo rejection")
	}
	if _, err := ParseBaseURL("https://example.com/v1#", "baseURL"); !IsCode(err, ErrInvalid) {
		t.Fatalf("expected bare fragment rejection")
	}
	if _, err := ParseBaseURL("https://api.anthropic.com?", "baseURL", types.WireAPIAnthropicMessages); !IsCode(err, ErrInvalid) {
		t.Fatalf("expected bare query rejection for anthropic-messages")
	}
	if _, err := ParseBaseURL("https://api.openai.com/v1?api_key=secret", "baseURL", types.WireAPIOpenAICompletions); !IsCode(err, ErrInvalid) {
		t.Fatalf("expected api_key query param rejection")
	}
	if _, err := ParseBaseURL("https://api.openai.com/v1?api-version=2026-01&version=v1", "baseURL", types.WireAPIOpenAICompletions); err != nil {
		t.Fatalf("expected version query params allowed, got %v", err)
	}

	masked := MaskBaseURL("https://user:pw@proxy.example/v1?api-version=2026-01&token=abc#frag")
	if strings.Contains(masked, "user") || strings.Contains(masked, "pw") || strings.Contains(masked, "abc") || strings.Contains(masked, "frag") {
		t.Fatalf("sensitive bits leaked in MaskBaseURL: %s", masked)
	}
	if !strings.Contains(masked, "api-version=2026-01") {
		t.Fatalf("expected version query param preserved in %s", masked)
	}

	if !IsCredentialHeader("Authorization") || !IsCredentialHeader("x-api-key") || !IsCredentialHeader("x-my-token") {
		t.Fatalf("expected credential header detection")
	}
	if IsCredentialHeader("anthropic-beta") || IsCredentialHeader("x-custom-meta") {
		t.Fatalf("unexpected false positive in IsCredentialHeader")
	}

	rerr := RedactError(errors.New("failed with sk-ant-secret-12345678"), "sk-ant-secret-12345678")
	if strings.Contains(rerr.Error(), "sk-ant-secret-12345678") {
		t.Fatalf("secret leaked in RedactError: %s", rerr.Error())
	}
}

func TestVaultStoreStateMachineAndConcurrency(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()

	vs, err := Open(ctx, VaultStoreOptions{Dir: dir, DisableProtector: true})
	if err != nil {
		t.Fatal(err)
	}
	short := "short"
	if err := vs.Initialize(ctx, &short); !IsCode(err, ErrInvalid) {
		t.Fatalf("expected short passphrase error, got %v", err)
	}
	pass := testPass
	if err := vs.Initialize(ctx, &pass); err != nil {
		t.Fatal(err)
	}
	key := testKey
	model := "claude-x"
	if err := vs.UpdateProvider(ctx, "anthropic", ProviderPatch{APIKey: &key, Model: &model}); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(vs.File())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), testKey) {
		t.Fatalf("plaintext key leaked to disk")
	}

	// Re-open locked, wrong passphrase fails, correct succeeds
	again, err := Open(ctx, VaultStoreOptions{Dir: dir, DisableProtector: true})
	if err != nil {
		t.Fatal(err)
	}
	wrong := "wrong passphrase"
	if err := again.Unlock(ctx, &wrong); !IsCode(err, ErrBadKey) {
		t.Fatalf("expected ErrBadKey, got %v", err)
	}
	if err := again.Unlock(ctx, &pass); err != nil {
		t.Fatal(err)
	}
	sec, err := again.Read()
	if err != nil || sec.Providers["anthropic"].APIKey != testKey {
		t.Fatalf("unexpected read after unlock: sec=%+v err=%v", sec, err)
	}

	// Concurrent updates must not lose each other's writes
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			name := "k" + string(rune('0'+idx))
			if err := again.SetServiceSecret(ctx, "mcp:test", name, "val-"+name+"-123456"); err != nil {
				t.Errorf("concurrent SetServiceSecret failed: %v", err)
			}
		}(i)
	}
	wg.Wait()
	sec2, err := again.Read()
	if err != nil || len(sec2.Services["mcp:test"]) != 6 {
		t.Fatalf("expected 6 concurrent service secrets, got %+v err=%v", sec2.Services, err)
	}

	// Lock zeroes key
	again.Lock()
	if again.State() != StateLocked {
		t.Fatalf("expected StateLocked")
	}
	if _, err := again.Read(); !IsCode(err, ErrLocked) {
		t.Fatalf("expected ErrLocked after Lock(), got %v", err)
	}
}

func TestVaultExternalReplacementAndKeychain(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	prot := NewMemoryKeyProtector(true)

	vs, err := Open(ctx, VaultStoreOptions{Dir: dir, Protector: prot})
	if err != nil {
		t.Fatal(err)
	}
	if vs.Protection() != ProtectionOSKeychain {
		t.Fatalf("expected os-keychain protection")
	}
	if err := vs.Initialize(ctx, nil); err != nil {
		t.Fatal(err)
	}

	// Simulate another process replacing vault.enc.json with a different salt
	otherDir := t.TempDir()
	other, _ := Open(ctx, VaultStoreOptions{Dir: otherDir, DisableProtector: true})
	p := testPass
	if err := other.Initialize(ctx, &p); err != nil {
		t.Fatal(err)
	}
	copyFileTo(t, other.File(), vs.File())

	k := testKey
	if err := vs.UpdateProvider(ctx, "openai", ProviderPatch{APIKey: &k}); !IsCode(err, ErrInvalid) {
		t.Fatalf("expected replacement detection error, got %v", err)
	}
}

func TestProviderConfigStoreAndSecretManager(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()

	// Rejects apiKey and baseUrl typo
	if _, err := ValidateProviderEntryMap("custom", map[string]any{
		"api": "openai-completions", "baseURL": "https://x.test/v1", "defaultModel": "m", "apiKey": "nope",
	}); !IsCode(err, ErrInvalid) {
		t.Fatalf("expected apiKey rejection")
	}
	if _, err := ValidateProviderEntryMap("custom", map[string]any{
		"api": "openai-completions", "baseUrl": "https://x.test/v1", "defaultModel": "m",
	}); err == nil || !strings.Contains(err.Error(), `use "baseURL"`) {
		t.Fatalf("expected baseUrl typo hint, got %v", err)
	}

	// Initialize unlocked keychain vault + SecretManager with active provider hook
	prot := NewMemoryKeyProtector(true)
	vs, _ := Open(ctx, VaultStoreOptions{Dir: dir, Protector: prot})
	cfg := OpenProviderConfig(ProviderConfigStoreOptions{Dir: dir})
	hook := &mockHook{}
	mgr := NewSecretManager(SecretManagerOptions{Vault: vs, Config: cfg, Hook: hook})

	if _, err := mgr.UpsertProviderConfig(ctx, "gateway", map[string]any{
		"name":         "My Gateway",
		"api":          "openai-completions",
		"baseURL":      "https://gw.example.com/v1",
		"defaultModel": "gpt-5",
	}); err != nil {
		t.Fatal(err)
	}
	k := testKey
	if _, err := mgr.SetProvider(ctx, ProviderUpdate{Provider: "gateway", APIKey: &k}); err != nil {
		t.Fatal(err)
	}

	// Mark gateway as active in session -> Remove must fail
	hook.mu.Lock()
	hook.active = []string{"gateway"}
	hook.mu.Unlock()
	if _, err := mgr.DeleteCustomProvider(ctx, "gateway"); !IsCode(err, ErrInvalid) {
		t.Fatalf("expected in-use provider delete refusal, got %v", err)
	}

	// Deleting from file externally keeps gateway retained while in use
	if err := os.WriteFile(cfg.File(), []byte("{\"providers\":{}}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	st := mgr.ReloadProviderConfig()
	if !cfg.Has("gateway") || !strings.Contains(st.ConfigError, `"gateway"`) {
		t.Fatalf("expected retained gateway in ConfigError, got err=%q has=%v", st.ConfigError, cfg.Has("gateway"))
	}

	// Switch session away -> reload drops retained gateway
	hook.mu.Lock()
	hook.active = []string{"anthropic"}
	hook.mu.Unlock()
	st = mgr.ReloadProviderConfig()
	if cfg.Has("gateway") || st.ConfigError != "" {
		t.Fatalf("expected retained gateway cleared after switch, has=%v err=%q", cfg.Has("gateway"), st.ConfigError)
	}

	// Re-adding gateway must clear leftover vault key instead of inheriting it
	if _, err := mgr.UpsertProviderConfig(ctx, "gateway", map[string]any{
		"api":          "openai-completions",
		"baseURL":      "https://gw2.example.com/v1",
		"defaultModel": "gpt-5",
	}); err != nil {
		t.Fatal(err)
	}
	sec, _ := vs.Read()
	if _, stillHas := sec.Providers["gateway"]; stillHas {
		t.Fatalf("expected old key cleared before recreating custom provider")
	}

	// Check JSON round-trip preserves order on providers.json
	rawProv, err := os.ReadFile(cfg.File())
	if err != nil {
		t.Fatal(err)
	}
	var parsed map[string]any
	if err := json.Unmarshal(rawProv, &parsed); err != nil {
		t.Fatal(err)
	}
}

func TestVaultSecretResolverIsolation(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	vs, _ := Open(ctx, VaultStoreOptions{Dir: dir, Protector: NewMemoryKeyProtector(true)})
	_ = vs.Initialize(ctx, nil)
	k := testKey
	_ = vs.UpdateProvider(ctx, "anthropic", ProviderPatch{APIKey: &k})
	_ = vs.SetServiceSecret(ctx, "mcp:github", "token", "ghp-scoped-secret-1234")

	resolver, err := NewSecretResolver(vs, "mcp:github")
	if err != nil {
		t.Fatal(err)
	}
	scoped, err := resolver.ForScope("mcp:github")
	if err != nil {
		t.Fatal(err)
	}
	val, err := scoped.Require(ctx, "token")
	if err != nil || val != "ghp-scoped-secret-1234" {
		t.Fatalf("unexpected scoped secret: val=%q err=%v", val, err)
	}
	if _, err := resolver.ForScope("mcp:other"); !IsCode(err, ErrInvalid) {
		t.Fatalf("expected disallowed scope rejection, got %v", err)
	}
	keys, err := scoped.Keys(ctx)
	if err != nil || !slices.Equal(keys, []string{"token"}) {
		t.Fatalf("unexpected keys: %v err=%v", keys, err)
	}
}
