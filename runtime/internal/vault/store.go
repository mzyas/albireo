package vault

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sync"
	"time"
	"unicode"

	"github.com/mzyas/albiagent/runtime/internal/fsutil"
)

const (
	VaultFile     = "vault.enc.json"
	MinPassphrase = 8
	masterKeyLen  = 32
)

// BuiltinProviderIDs lists built-in provider IDs in canonical order.
var BuiltinProviderIDs = []string{"anthropic", "openai"}

var (
	providerIDPattern        = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)
	serviceScopePattern      = regexp.MustCompile(`^[a-z0-9][a-z0-9._:-]{0,63}$`)
	serviceSecretNamePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
)

// IsBuiltinProviderID reports whether id is a built-in provider.
func IsBuiltinProviderID(id string) bool {
	for _, b := range BuiltinProviderIDs {
		if b == id {
			return true
		}
	}
	return false
}

// IsValidProviderID reports whether id satisfies the provider identifier syntax.
func IsValidProviderID(id string) bool {
	return providerIDPattern.MatchString(id)
}

// IsValidServiceScope reports whether scope satisfies the service secret scope syntax.
func IsValidServiceScope(scope string) bool {
	return serviceScopePattern.MatchString(scope)
}

// IsValidServiceSecretName reports whether name satisfies the service secret key syntax.
func IsValidServiceSecretName(name string) bool {
	return serviceSecretNamePattern.MatchString(name)
}

func hasControlChars(s string) bool {
	for _, r := range s {
		if r <= 0x1F || r == 0x7F {
			return true
		}
	}
	return false
}

func hasWhitespace(s string) bool {
	for _, r := range s {
		if unicode.IsSpace(r) {
			return true
		}
	}
	return false
}

// ProviderSecret holds encrypted provider-level overrides and API key.
type ProviderSecret struct {
	APIKey  string `json:"apiKey,omitempty"`
	BaseURL string `json:"baseURL,omitempty"`
	Model   string `json:"model,omitempty"`
}

// ServiceSecrets maps secret names to values inside a single service scope.
type ServiceSecrets map[string]string

// VaultSecrets is the decrypted payload of vault.enc.json (lives in memory only while unlocked).
type VaultSecrets struct {
	Providers map[string]ProviderSecret `json:"providers"`
	Services  map[string]ServiceSecrets `json:"services,omitempty"`
	UpdatedAt int64                     `json:"updatedAt"`
}

func cloneSecrets(s *VaultSecrets) VaultSecrets {
	out := VaultSecrets{
		Providers: make(map[string]ProviderSecret, len(s.Providers)),
		UpdatedAt: s.UpdatedAt,
	}
	for id, p := range s.Providers {
		out.Providers[id] = p
	}
	if len(s.Services) > 0 {
		out.Services = make(map[string]ServiceSecrets, len(s.Services))
		for scope, bag := range s.Services {
			cpBag := make(ServiceSecrets, len(bag))
			for k, v := range bag {
				cpBag[k] = v
			}
			out.Services[scope] = cpBag
		}
	}
	return out
}

// VaultState describes the current lock state of VaultStore.
type VaultState string

const (
	StateUninitialized VaultState = "uninitialized"
	StateLocked        VaultState = "locked"
	StateUnlocked      VaultState = "unlocked"
)

// ProviderPatch describes updates to a single provider entry in the vault.
type ProviderPatch struct {
	APIKey      *string
	ClearAPIKey bool
	BaseURL     *string
	Model       *string
}

// VaultStoreOptions configures VaultStore.Open.
type VaultStoreOptions struct {
	// Dir overrides the vault directory (defaults to fsutil.DefaultConfigDir()).
	Dir string
	// Protector overrides the OS key protector when DisableProtector is false.
	Protector KeyProtector
	// DisableProtector forces passphrase-only mode (equivalent to protector: null in TS).
	DisableProtector bool
}

// VaultStore manages the encrypted credential store on disk.
type VaultStore struct {
	dir               string
	file              string
	protector         KeyProtector
	keychainAvailable bool

	opMu    sync.Mutex
	stateMu sync.RWMutex

	kdf     *KdfParams
	key     []byte
	secrets *VaultSecrets
	broken  bool
	problem string
}

// Open reads the vault header and, for an os-keychain vault, automatically unlocks it.
func Open(ctx context.Context, opts VaultStoreOptions) (*VaultStore, error) {
	dir := opts.Dir
	if dir == "" {
		dir = fsutil.DefaultConfigDir()
	}
	var protector KeyProtector
	if !opts.DisableProtector {
		if opts.Protector != nil {
			protector = opts.Protector
		} else {
			protector = DefaultProtector(dir)
		}
	}
	store := &VaultStore{
		dir:       dir,
		file:      filepath.Join(dir, VaultFile),
		protector: protector,
	}
	env, err := store.readEnvelope()
	if err != nil {
		store.broken = true
		var ve *Error
		if errors.As(err, &ve) {
			store.problem = fmt.Sprintf("%s (%s)", ve.Message, store.file)
		} else {
			store.problem = fmt.Sprintf("Cannot read %s.", store.file)
		}
		return store, nil
	}
	if env == nil {
		if store.protector != nil && store.protector.Available(ctx) {
			store.keychainAvailable = true
		}
		return store, nil
	}
	kdfCopy := env.Kdf
	store.kdf = &kdfCopy
	if env.Kdf.Mode == ProtectionOSKeychain {
		store.keychainAvailable = true
		if uerr := store.Unlock(ctx, nil); uerr != nil {
			var ve *Error
			if errors.As(uerr, &ve) {
				store.problem = ve.Message
			} else {
				store.problem = "Could not unlock the vault."
			}
		}
	}
	return store, nil
}

func (s *VaultStore) Dir() string  { return s.dir }
func (s *VaultStore) File() string { return s.file }

func (s *VaultStore) State() VaultState {
	s.stateMu.RLock()
	defer s.stateMu.RUnlock()
	if s.kdf == nil && !s.broken {
		return StateUninitialized
	}
	if s.key != nil {
		return StateUnlocked
	}
	return StateLocked
}

func (s *VaultStore) Protection() Protection {
	s.stateMu.RLock()
	defer s.stateMu.RUnlock()
	if s.broken {
		return ProtectionUnknown
	}
	if s.kdf != nil {
		return s.kdf.Mode
	}
	if s.keychainAvailable {
		return ProtectionOSKeychain
	}
	return ProtectionPassphrase
}

func (s *VaultStore) KeychainLabel() *string {
	if s.Protection() != ProtectionOSKeychain || s.protector == nil {
		return nil
	}
	lbl := s.protector.Label()
	return &lbl
}

func (s *VaultStore) Error() string {
	s.stateMu.RLock()
	defer s.stateMu.RUnlock()
	return s.problem
}

// Read returns a deep copy of the decrypted secrets.
func (s *VaultStore) Read() (VaultSecrets, error) {
	s.stateMu.RLock()
	defer s.stateMu.RUnlock()
	sec, err := s.requireUnlockedLocked()
	if err != nil {
		return VaultSecrets{}, err
	}
	return cloneSecrets(sec), nil
}

// ExistsOnDisk checks whether vault.enc.json exists right now.
func (s *VaultStore) ExistsOnDisk() (bool, error) {
	_, err := os.Stat(s.file)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return false, NewError(ErrUnavailable, fmt.Sprintf("Cannot check %s.", s.file))
}

// Initialize creates the vault in passphrase mode (when passphrase != nil) or os-keychain mode.
func (s *VaultStore) Initialize(ctx context.Context, passphrase *string) error {
	s.opMu.Lock()
	defer s.opMu.Unlock()

	s.stateMu.RLock()
	alreadyExists := s.kdf != nil || s.broken
	s.stateMu.RUnlock()
	if alreadyExists {
		return NewError(ErrInvalid, "The vault already exists.")
	}
	env, err := s.readEnvelope()
	if err != nil {
		return NewError(ErrInvalid, "Another Albiagent process created the vault meanwhile; restart to use it.")
	}
	if env != nil {
		return NewError(ErrInvalid, "Another Albiagent process created the vault meanwhile; restart to use it.")
	}

	var kdf KdfParams
	var key []byte
	if passphrase != nil {
		if len([]rune(*passphrase)) < MinPassphrase {
			return NewError(ErrInvalid, fmt.Sprintf("The passphrase must be at least %d characters.", MinPassphrase))
		}
		kdf, err = NewKdf(ProtectionPassphrase)
		if err != nil {
			return err
		}
		key, err = DeriveFromPassphrase(*passphrase, kdf)
		if err != nil {
			return err
		}
	} else {
		kdf, err = NewKdf(ProtectionOSKeychain)
		if err != nil {
			return err
		}
		key, err = s.createMasterKey(ctx, kdf)
		if err != nil {
			return err
		}
	}

	secrets := VaultSecrets{
		Providers: map[string]ProviderSecret{},
		UpdatedAt: time.Now().UnixMilli(),
	}
	if err := s.persist(key, kdf, secrets); err != nil {
		fsutil.ZeroBytes(key)
		return err
	}

	s.stateMu.Lock()
	s.kdf = &kdf
	s.key = key
	s.secrets = &secrets
	s.problem = ""
	s.stateMu.Unlock()
	return nil
}

// Unlock opens an existing vault with passphrase (or OS credential store). No-op when unlocked.
func (s *VaultStore) Unlock(ctx context.Context, passphrase *string) error {
	s.opMu.Lock()
	defer s.opMu.Unlock()

	s.stateMu.RLock()
	broken := s.broken
	problem := s.problem
	alreadyUnlocked := s.key != nil
	s.stateMu.RUnlock()

	if broken {
		if problem == "" {
			problem = "The vault file is unreadable."
		}
		return NewError(ErrCorrupt, problem)
	}
	if alreadyUnlocked {
		return nil
	}

	env, err := s.readEnvelope()
	if err != nil {
		return err
	}
	if env == nil {
		return NewError(ErrUninitialized, "The vault has not been created yet.")
	}

	var key []byte
	if env.Kdf.Mode == ProtectionPassphrase {
		if passphrase == nil || *passphrase == "" {
			return NewError(ErrInvalid, "A passphrase is required to unlock the vault.")
		}
		key, err = DeriveFromPassphrase(*passphrase, env.Kdf)
	} else {
		key, err = s.keyFromKeychain(ctx, env.Kdf)
	}
	if err != nil {
		return err
	}

	plain, err := Unseal(key, *env)
	if err != nil {
		fsutil.ZeroBytes(key)
		return err
	}
	secrets, err := parseSecrets(plain)
	if err != nil {
		fsutil.ZeroBytes(key)
		return err
	}

	kdfCopy := env.Kdf
	s.stateMu.Lock()
	s.kdf = &kdfCopy
	s.key = key
	s.secrets = &secrets
	s.problem = ""
	s.stateMu.Unlock()
	return nil
}

// Lock zeroes the in-memory key buffer and drops decrypted secrets.
func (s *VaultStore) Lock() {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	fsutil.ZeroBytes(s.key)
	s.key = nil
	s.secrets = nil
}

// UpdateProvider atomically updates one provider entry, merging with latest disk state.
func (s *VaultStore) UpdateProvider(_ context.Context, id string, patch ProviderPatch) error {
	s.opMu.Lock()
	defer s.opMu.Unlock()

	if !IsValidProviderID(id) {
		return NewError(ErrInvalid, fmt.Sprintf("Invalid provider id: %s. Use lowercase letters, digits, '.', '_' or '-'.", id))
	}
	clean, err := validatePatch(patch)
	if err != nil {
		return err
	}

	key, kdf, err := s.unlockedKeyAndKdf()
	if err != nil {
		return err
	}
	current, err := s.latest(key, kdf)
	if err != nil {
		return err
	}
	next := cloneSecrets(&current)
	next.UpdatedAt = time.Now().UnixMilli()

	entry := next.Providers[id]
	if clean.ClearAPIKey {
		entry.APIKey = ""
	} else if clean.APIKey != nil && *clean.APIKey != "" {
		entry.APIKey = *clean.APIKey
	}
	if clean.BaseURL != nil {
		entry.BaseURL = *clean.BaseURL
	}
	if clean.Model != nil {
		entry.Model = *clean.Model
	}
	if entry.APIKey == "" && entry.BaseURL == "" && entry.Model == "" {
		delete(next.Providers, id)
	} else {
		next.Providers[id] = entry
	}

	if err := s.persist(key, kdf, next); err != nil {
		return err
	}
	s.setSecretsIfSameKey(key, &next)
	return nil
}

// DeleteProvider removes all stored fields for one provider. No-op when absent.
func (s *VaultStore) DeleteProvider(_ context.Context, id string) error {
	s.opMu.Lock()
	defer s.opMu.Unlock()

	if !IsValidProviderID(id) {
		return NewError(ErrInvalid, fmt.Sprintf("Invalid provider id: %s.", id))
	}
	key, kdf, err := s.unlockedKeyAndKdf()
	if err != nil {
		return err
	}
	current, err := s.latest(key, kdf)
	if err != nil {
		return err
	}
	if _, exists := current.Providers[id]; !exists {
		return nil
	}
	next := cloneSecrets(&current)
	next.UpdatedAt = time.Now().UnixMilli()
	delete(next.Providers, id)
	if err := s.persist(key, kdf, next); err != nil {
		return err
	}
	s.setSecretsIfSameKey(key, &next)
	return nil
}

// SetServiceSecret stores or overwrites a service secret inside scope without disturbing providers.
func (s *VaultStore) SetServiceSecret(_ context.Context, scope, name, value string) error {
	s.opMu.Lock()
	defer s.opMu.Unlock()

	if err := assertServiceScope(scope); err != nil {
		return err
	}
	if err := assertServiceSecretName(name); err != nil {
		return err
	}
	cleanVal, err := validateServiceSecretValue(value)
	if err != nil {
		return err
	}
	key, kdf, err := s.unlockedKeyAndKdf()
	if err != nil {
		return err
	}
	current, err := s.latest(key, kdf)
	if err != nil {
		return err
	}
	next := cloneSecrets(&current)
	next.UpdatedAt = time.Now().UnixMilli()
	if next.Services == nil {
		next.Services = make(map[string]ServiceSecrets)
	}
	if next.Services[scope] == nil {
		next.Services[scope] = make(ServiceSecrets)
	}
	next.Services[scope][name] = cleanVal
	if err := s.persist(key, kdf, next); err != nil {
		return err
	}
	s.setSecretsIfSameKey(key, &next)
	return nil
}

// DeleteServiceSecret deletes one service secret from scope and returns whether it existed.
func (s *VaultStore) DeleteServiceSecret(_ context.Context, scope, name string) (bool, error) {
	s.opMu.Lock()
	defer s.opMu.Unlock()

	if err := assertServiceScope(scope); err != nil {
		return false, err
	}
	if err := assertServiceSecretName(name); err != nil {
		return false, err
	}
	key, kdf, err := s.unlockedKeyAndKdf()
	if err != nil {
		return false, err
	}
	current, err := s.latest(key, kdf)
	if err != nil {
		return false, err
	}
	bag, ok := current.Services[scope]
	if !ok {
		return false, nil
	}
	if _, exists := bag[name]; !exists {
		return false, nil
	}
	next := cloneSecrets(&current)
	next.UpdatedAt = time.Now().UnixMilli()
	delete(next.Services[scope], name)
	if len(next.Services[scope]) == 0 {
		delete(next.Services, scope)
	}
	if len(next.Services) == 0 {
		next.Services = nil
	}
	if err := s.persist(key, kdf, next); err != nil {
		return false, err
	}
	s.setSecretsIfSameKey(key, &next)
	return true, nil
}

// DeleteServiceScope removes all secrets under scope and returns whether the scope existed.
func (s *VaultStore) DeleteServiceScope(_ context.Context, scope string) (bool, error) {
	s.opMu.Lock()
	defer s.opMu.Unlock()

	if err := assertServiceScope(scope); err != nil {
		return false, err
	}
	key, kdf, err := s.unlockedKeyAndKdf()
	if err != nil {
		return false, err
	}
	current, err := s.latest(key, kdf)
	if err != nil {
		return false, err
	}
	if _, exists := current.Services[scope]; !exists {
		return false, nil
	}
	next := cloneSecrets(&current)
	next.UpdatedAt = time.Now().UnixMilli()
	delete(next.Services, scope)
	if len(next.Services) == 0 {
		next.Services = nil
	}
	if err := s.persist(key, kdf, next); err != nil {
		return false, err
	}
	s.setSecretsIfSameKey(key, &next)
	return true, nil
}

func (s *VaultStore) requireUnlockedLocked() (*VaultSecrets, error) {
	if s.kdf == nil && !s.broken {
		return nil, NewError(ErrUninitialized, "The vault has not been created yet.")
	}
	if s.secrets == nil || s.key == nil {
		return nil, NewError(ErrLocked, "The vault is locked.")
	}
	return s.secrets, nil
}

func (s *VaultStore) unlockedKeyAndKdf() ([]byte, KdfParams, error) {
	s.stateMu.RLock()
	defer s.stateMu.RUnlock()
	if _, err := s.requireUnlockedLocked(); err != nil {
		return nil, KdfParams{}, err
	}
	keyCopy := make([]byte, len(s.key))
	copy(keyCopy, s.key)
	return keyCopy, *s.kdf, nil
}

func (s *VaultStore) setSecretsIfSameKey(expectedKey []byte, next *VaultSecrets) {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	if s.key != nil && bytes.Equal(s.key, expectedKey) {
		s.secrets = next
	}
	fsutil.ZeroBytes(expectedKey)
}

func (s *VaultStore) latest(key []byte, kdf KdfParams) (VaultSecrets, error) {
	env, err := s.readEnvelope()
	if err != nil {
		return VaultSecrets{}, err
	}
	s.stateMu.RLock()
	stillUnlocked := s.key != nil && bytes.Equal(s.key, key)
	s.stateMu.RUnlock()
	if !stillUnlocked {
		return VaultSecrets{}, NewError(ErrLocked, "The vault is locked.")
	}
	if env == nil || env.Kdf.Mode != kdf.Mode || env.Kdf.Salt != kdf.Salt {
		return VaultSecrets{}, NewError(
			ErrInvalid,
			fmt.Sprintf("Another Albiagent process replaced the vault (%s); restart to use it.", s.file),
		)
	}
	plain, err := Unseal(key, *env)
	if err != nil {
		return VaultSecrets{}, err
	}
	sec, err := parseSecrets(plain)
	if err != nil {
		return VaultSecrets{}, err
	}
	s.stateMu.Lock()
	if s.key != nil && bytes.Equal(s.key, key) {
		s.secrets = &sec
	}
	s.stateMu.Unlock()
	return sec, nil
}

func (s *VaultStore) readEnvelope() (*VaultEnvelope, error) {
	data, err := os.ReadFile(s.file)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	env, err := ParseEnvelope(data)
	if err != nil {
		return nil, err
	}
	return &env, nil
}

func (s *VaultStore) persist(key []byte, kdf KdfParams, secrets VaultSecrets) error {
	plaintext, err := fsutil.MarshalJSONNoEscape(secrets)
	if err != nil {
		return err
	}
	defer fsutil.ZeroBytes(plaintext)
	env, err := Seal(key, kdf, plaintext)
	if err != nil {
		return err
	}
	encoded, err := fsutil.MarshalJSONIndentNoEscape(env, "", "  ")
	if err != nil {
		return err
	}
	return fsutil.WriteFileAtomic(s.file, encoded)
}

func (s *VaultStore) createMasterKey(ctx context.Context, kdf KdfParams) ([]byte, error) {
	if s.protector == nil || !s.protector.Available(ctx) {
		return nil, NewError(
			ErrUnavailable,
			"No OS credential store is available here; protect the vault with a passphrase.",
		)
	}
	var master [masterKeyLen]byte
	if _, err := rand.Read(master[:]); err != nil {
		return nil, err
	}
	defer fsutil.ZeroBytes(master[:])

	if err := s.protector.Save(ctx, master[:]); err != nil {
		return nil, NewError(ErrUnavailable, fmt.Sprintf("Could not store the master key in %s.", s.protector.Label()))
	}
	back, err := s.protector.Load(ctx)
	if err != nil || !bytes.Equal(back, master[:]) {
		fsutil.ZeroBytes(back)
		return nil, NewError(ErrUnavailable, fmt.Sprintf("Could not store the master key in %s.", s.protector.Label()))
	}
	fsutil.ZeroBytes(back)
	return DeriveFromMasterKey(master[:], kdf)
}

func (s *VaultStore) keyFromKeychain(ctx context.Context, kdf KdfParams) ([]byte, error) {
	if s.protector == nil {
		return nil, NewError(ErrUnavailable, "This vault needs an OS credential store, and none is configured.")
	}
	master, err := s.protector.Load(ctx)
	if err != nil {
		return nil, NewError(ErrUnavailable, fmt.Sprintf("Could not read the master key from %s.", s.protector.Label()))
	}
	if master == nil {
		return nil, NewError(ErrBadKey, fmt.Sprintf("The master key is missing from %s.", s.protector.Label()))
	}
	defer fsutil.ZeroBytes(master)
	return DeriveFromMasterKey(master, kdf)
}

func parseSecrets(buf []byte) (VaultSecrets, error) {
	defer fsutil.ZeroBytes(buf)
	var raw map[string]any
	dec := json.NewDecoder(bytes.NewReader(buf))
	dec.UseNumber()
	if err := dec.Decode(&raw); err != nil {
		return VaultSecrets{}, NewError(ErrCorrupt, "The decrypted vault is not valid JSON.")
	}
	out := VaultSecrets{
		Providers: map[string]ProviderSecret{},
	}
	if num, ok := raw["updatedAt"].(json.Number); ok {
		if ts, err := num.Int64(); err == nil {
			out.UpdatedAt = ts
		} else if f, err := num.Float64(); err == nil {
			out.UpdatedAt = int64(f)
		}
	}
	if provRaw, ok := raw["providers"].(map[string]any); ok && provRaw != nil {
		for id, entryAny := range provRaw {
			if !IsValidProviderID(id) {
				continue
			}
			entryMap, ok := entryAny.(map[string]any)
			if !ok || entryMap == nil {
				continue
			}
			var clean ProviderSecret
			if v, ok := entryMap["apiKey"].(string); ok && v != "" {
				clean.APIKey = v
			}
			if v, ok := entryMap["baseURL"].(string); ok && v != "" {
				clean.BaseURL = v
			}
			if v, ok := entryMap["model"].(string); ok && v != "" {
				clean.Model = v
			}
			if clean.APIKey != "" || clean.BaseURL != "" || clean.Model != "" {
				out.Providers[id] = clean
			}
		}
	}
	if svcRaw, ok := raw["services"].(map[string]any); ok && svcRaw != nil {
		servicesOut := make(map[string]ServiceSecrets)
		for scope, bagAny := range svcRaw {
			if !IsValidServiceScope(scope) {
				continue
			}
			bagMap, ok := bagAny.(map[string]any)
			if !ok || bagMap == nil {
				continue
			}
			cleanBag := make(ServiceSecrets)
			for name, valAny := range bagMap {
				if val, ok := valAny.(string); ok && IsValidServiceSecretName(name) && len(val) > 0 && !hasControlChars(val) {
					cleanBag[name] = val
				}
			}
			if len(cleanBag) > 0 {
				servicesOut[scope] = cleanBag
			}
		}
		if len(servicesOut) > 0 {
			out.Services = servicesOut
		}
	}
	return out, nil
}

func assertServiceScope(scope string) error {
	if !IsValidServiceScope(scope) {
		return NewError(ErrInvalid, fmt.Sprintf("Invalid service scope: %s. Use lowercase letters, digits, '.', '_', ':' or '-'.", scope))
	}
	return nil
}

func assertServiceSecretName(name string) error {
	if !IsValidServiceSecretName(name) {
		return NewError(ErrInvalid, fmt.Sprintf("Invalid secret name: %s. Use letters, digits, '.', '_' or '-'.", name))
	}
	return nil
}

func validateServiceSecretValue(value string) (string, error) {
	trimmed := trimASCIIAndUnicodeSpace(value)
	if trimmed == "" || len([]rune(trimmed)) > 8192 || hasControlChars(trimmed) {
		return "", NewError(ErrInvalid, "Service secret value is invalid or empty.")
	}
	return trimmed, nil
}

func validatePatch(patch ProviderPatch) (ProviderPatch, error) {
	cleanStr := func(v *string, field string, maxRunes int) (*string, error) {
		if v == nil {
			return nil, nil
		}
		t := trimASCIIAndUnicodeSpace(*v)
		if len([]rune(t)) > maxRunes || hasControlChars(t) {
			return nil, NewError(ErrInvalid, fmt.Sprintf("%s is not valid.", field))
		}
		return &t, nil
	}
	apiKey, err := cleanStr(patch.APIKey, "apiKey", 4096)
	if err != nil {
		return ProviderPatch{}, err
	}
	if apiKey != nil && *apiKey != "" && hasWhitespace(*apiKey) {
		return ProviderPatch{}, NewError(ErrInvalid, "The API key must not contain whitespace.")
	}
	baseURL, err := cleanStr(patch.BaseURL, "baseURL", 2048)
	if err != nil {
		return ProviderPatch{}, err
	}
	if baseURL != nil && *baseURL != "" {
		if _, err := ParseBaseURL(*baseURL, "The base URL"); err != nil {
			return ProviderPatch{}, err
		}
	}
	model, err := cleanStr(patch.Model, "model", 200)
	if err != nil {
		return ProviderPatch{}, err
	}
	return ProviderPatch{
		APIKey:      apiKey,
		ClearAPIKey: patch.ClearAPIKey,
		BaseURL:     baseURL,
		Model:       model,
	}, nil
}

func trimASCIIAndUnicodeSpace(s string) string {
	return string(bytes.TrimSpace([]byte(s)))
}
