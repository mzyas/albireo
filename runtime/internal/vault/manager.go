package vault

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/mzyas/albiagent/runtime/internal/types"
)

// ProviderProblemCause classifies why a provider cannot run turns right now.
type ProviderProblemCause string

const (
	ProblemCauseBaseURL ProviderProblemCause = "base-url"
	ProblemCauseKey     ProviderProblemCause = "key"
)

// ProviderProblem describes why a provider cannot currently serve turns.
type ProviderProblem struct {
	Cause   ProviderProblemCause
	Message string
}

// ProviderProblemFor checks whether def is usable given the current vault state.
func ProviderProblemFor(v *VaultStore, def ResolvedProviderDefinition) *ProviderProblem {
	var entryPtr *ProviderSecret
	if v.State() == StateUnlocked {
		if sec, err := v.Read(); err == nil {
			if e, ok := sec.Providers[def.ID]; ok {
				entryPtr = &e
			}
		}
	}
	return ProblemWith(v, def, entryPtr)
}

// ProblemWith evaluates usability for def and optional vault entry.
func ProblemWith(v *VaultStore, def ResolvedProviderDefinition, entry *ProviderSecret) *ProviderProblem {
	effectiveURL := def.BaseURL
	if entry != nil && entry.BaseURL != "" {
		effectiveURL = entry.BaseURL
	}
	if urlProblem := BaseURLProblem(effectiveURL, def.API); urlProblem != "" {
		return &ProviderProblem{
			Cause:   ProblemCauseBaseURL,
			Message: fmt.Sprintf(`%s cannot be used: %s Change or clear the base URL under "API Keys" in the panel, or with `+"`albiagent keys set %s --keep-key --base-url \"\"`.", def.Name, urlProblem, def.ID),
		}
	}
	if def.Auth == types.AuthModeNone || (entry != nil && entry.APIKey != "") {
		return nil
	}
	var msg string
	if verr := v.Error(); verr != "" {
		msg = fmt.Sprintf("The Albiagent vault could not be opened, so the %s API key is unavailable: %s", def.Name, verr)
	} else if v.State() == StateLocked {
		msg = fmt.Sprintf(`The Albiagent vault is locked, so the %s API key is unavailable. Unlock it under "API Keys" in the panel.`, def.Name)
	} else {
		msg = fmt.Sprintf(`The %s API key is not configured in the Albiagent vault. Add it under "API Keys" in the panel, or with `+"`albiagent keys set %s`.", def.Name, def.ID)
	}
	return &ProviderProblem{Cause: ProblemCauseKey, Message: msg}
}

// ProviderSecretView is the masked status of a provider safe to send to UI clients.
type ProviderSecretView struct {
	ID             string                 `json:"id"`
	Name           string                 `json:"name"`
	API            types.WireAPI          `json:"api"`
	Auth           types.ProviderAuthMode `json:"auth"`
	Builtin        bool                   `json:"builtin"`
	Configured     bool                   `json:"configured"`
	Problem        string                 `json:"problem,omitempty"`
	HasKey         bool                   `json:"hasKey"`
	KeyHint        *string                `json:"keyHint"`
	DefaultBaseURL string                 `json:"defaultBaseURL"`
	DefaultModel   string                 `json:"defaultModel"`
	BaseURL        string                 `json:"baseURL,omitempty"`
	Model          string                 `json:"model,omitempty"`
	Models         []ProviderModelConfig  `json:"models"`
	Headers        types.ProviderHeaders  `json:"headers,omitempty"`
	Compat         ProviderCompat         `json:"compat"`
}

// SecretsStatus matches @albiagent/vault's SecretsStatus JSON shape.
type SecretsStatus struct {
	Enabled        bool                          `json:"enabled"`
	State          VaultState                    `json:"state"`
	Protection     Protection                    `json:"protection"`
	Keychain       *string                       `json:"keychain"`
	Error          string                        `json:"error,omitempty"`
	NeedsUnlock    bool                          `json:"needsUnlock"`
	ConfigError    string                        `json:"configError,omitempty"`
	RefreshPending bool                          `json:"refreshPending"`
	ProviderOrder  []string                      `json:"providerOrder"`
	Providers      map[string]ProviderSecretView `json:"providers"`
	Services       map[string]map[string]string  `json:"services,omitempty"`
}

// ProviderUpdate carries updates for SecretManager.SetProvider.
type ProviderUpdate struct {
	Provider    string
	APIKey      *string
	ClearAPIKey bool
	BaseURL     *string
	Model       *string
}

// ServiceSecretUpdate carries updates for SecretManager.SetServiceSecret.
type ServiceSecretUpdate struct {
	Scope string
	Name  string
	Value *string
	Clear bool
}

// SessionSyncHook connects live sessions / registries to SecretManager without creating circular dependencies.
type SessionSyncHook interface {
	ActiveProviderIDs() []string
	// RefreshIdleSessions refreshes registry + idle sessions, returning true if any session is currently running.
	RefreshIdleSessions(v *VaultStore, cfg *ProviderConfigStore) bool
}

// SecretManagerOptions configures NewSecretManager.
type SecretManagerOptions struct {
	Vault  *VaultStore
	Config *ProviderConfigStore
	Hook   SessionSyncHook
}

// SecretManager coordinates VaultStore, ProviderConfigStore, and live session refreshes.
type SecretManager struct {
	Vault  *VaultStore
	Config *ProviderConfigStore

	hook    SessionSyncHook
	unwatch func()

	mu             sync.Mutex
	pendingRefresh bool
	changeSeq      uint64
	listeners      map[int]func()
	nextListenerID int
}

// NewSecretManager creates a SecretManager wired to vault and optional config/hook.
func NewSecretManager(opts SecretManagerOptions) *SecretManager {
	m := &SecretManager{
		Vault:     opts.Vault,
		Config:    opts.Config,
		hook:      opts.Hook,
		listeners: make(map[int]func()),
	}
	if opts.Config != nil {
		m.unwatch = opts.Config.Watch(&managerConfigWatcher{m: m})
	}
	return m
}

type managerConfigWatcher struct {
	m *SecretManager
}

func (w *managerConfigWatcher) Keep() []string {
	if w.m.hook == nil {
		return nil
	}
	return w.m.hook.ActiveProviderIDs()
}

func (w *managerConfigWatcher) Committed() {
	w.m.changed()
}

func (m *SecretManager) Dispose() {
	if m.unwatch != nil {
		m.unwatch()
		m.unwatch = nil
	}
	m.mu.Lock()
	m.listeners = make(map[int]func())
	m.mu.Unlock()
}

// OnChange subscribes a callback run after visible vault or config changes.
func (m *SecretManager) OnChange(fn func()) func() {
	m.mu.Lock()
	id := m.nextListenerID
	m.nextListenerID++
	m.listeners[id] = fn
	m.mu.Unlock()
	return func() {
		m.mu.Lock()
		delete(m.listeners, id)
		m.mu.Unlock()
	}
}

// NotifySessionIdle lets the runtime notify SecretManager when a running session becomes idle.
func (m *SecretManager) NotifySessionIdle() {
	m.mu.Lock()
	pending := m.pendingRefresh
	m.mu.Unlock()
	if !pending {
		return
	}
	m.refreshSessions()
	m.notify()
}

// Status builds a masked status view safe for panels and CLI output.
func (m *SecretManager) Status() SecretsStatus {
	var secrets *VaultSecrets
	if m.Vault.State() == StateUnlocked {
		if sec, err := m.Vault.Read(); err == nil {
			secrets = &sec
		}
	}

	inUse := make(map[string]struct{})
	if m.hook != nil {
		for _, id := range m.hook.ActiveProviderIDs() {
			inUse[id] = struct{}{}
		}
	}

	var retainedInUse []string
	var configErrText string
	if m.Config != nil {
		for id := range m.Config.Retained() {
			if _, ok := inUse[id]; ok {
				retainedInUse = append(retainedInUse, id)
			}
		}
		slices.Sort(retainedInUse)
		configErrText = m.Config.Error()
	}

	var errParts []string
	if len(retainedInUse) > 0 {
		quoted := make([]string, len(retainedInUse))
		for i, id := range retainedInUse {
			quoted[i] = fmt.Sprintf("%q", id)
		}
		pluralS, verb, pron := "", "is", "it stays"
		if len(retainedInUse) > 1 {
			pluralS, verb, pron = "s", "are", "they stay"
		}
		errParts = append(errParts, fmt.Sprintf(
			"Active provider%s %s %s no longer in providers.json; %s available until you switch to another provider.",
			pluralS, strings.Join(quoted, ", "), verb, pron,
		))
	}
	if configErrText != "" {
		errParts = append(errParts, configErrText)
	}

	defs := m.definitions()
	order := make([]string, 0, len(defs))
	providers := make(map[string]ProviderSecretView, len(defs))
	for _, def := range defs {
		order = append(order, def.ID)
		var entryPtr *ProviderSecret
		if secrets != nil {
			if e, ok := secrets.Providers[def.ID]; ok {
				entryPtr = &e
			}
		}
		hasKey := entryPtr != nil && entryPtr.APIKey != ""
		prob := ProblemWith(m.Vault, def, entryPtr)

		var keyHint *string
		if hasKey {
			keyHint = MaskAPIKey(entryPtr.APIKey)
		}
		view := ProviderSecretView{
			ID:             def.ID,
			Name:           def.Name,
			API:            def.API,
			Auth:           def.Auth,
			Builtin:        def.Builtin,
			Configured:     prob == nil,
			HasKey:         hasKey,
			KeyHint:        keyHint,
			DefaultBaseURL: def.BaseURL,
			DefaultModel:   def.DefaultModel,
			Models:         maskModelHeaders(def.Models),
			Compat:         cloneCompat(def.Compat),
		}
		if prob != nil && prob.Cause == ProblemCauseBaseURL {
			view.Problem = prob.Message
		}
		if entryPtr != nil {
			if entryPtr.BaseURL != "" {
				view.BaseURL = MaskBaseURL(entryPtr.BaseURL)
			}
			if entryPtr.Model != "" {
				view.Model = entryPtr.Model
			}
		}
		if def.Headers != nil {
			view.Headers = maskHeaders(def.Headers)
		}
		providers[def.ID] = view
	}

	var services map[string]map[string]string
	if secrets != nil && len(secrets.Services) > 0 {
		services = make(map[string]map[string]string)
		for scope, bag := range secrets.Services {
			masked := make(map[string]string, len(bag))
			for k, v := range bag {
				h := MaskAPIKey(v)
				if h != nil {
					masked[k] = *h
				} else {
					masked[k] = maskToken
				}
			}
			if len(masked) > 0 {
				services[scope] = masked
			}
		}
		if len(services) == 0 {
			services = nil
		}
	}

	m.mu.Lock()
	refreshPending := m.pendingRefresh
	m.mu.Unlock()

	return SecretsStatus{
		Enabled:        true,
		State:          m.Vault.State(),
		Protection:     m.Vault.Protection(),
		Keychain:       m.Vault.KeychainLabel(),
		Error:          m.Vault.Error(),
		NeedsUnlock:    m.needsUnlock(),
		ConfigError:    strings.Join(errParts, " "),
		RefreshPending: refreshPending,
		ProviderOrder:  order,
		Providers:      providers,
		Services:       services,
	}
}

// SecretResolver returns a VaultSecretResolver backed by this manager's vault.
func (m *SecretManager) SecretResolver(allowedScopes ...string) (*VaultSecretResolver, error) {
	return NewSecretResolver(m.Vault, allowedScopes...)
}

// Unlock creates a passphrase-protected vault or unlocks an existing one.
func (m *SecretManager) Unlock(ctx context.Context, passphrase string) (SecretsStatus, error) {
	if passphrase == "" {
		return SecretsStatus{}, NewError(ErrInvalid, "passphrase is required.")
	}
	if m.Vault.State() == StateUninitialized {
		if err := m.Vault.Initialize(ctx, &passphrase); err != nil {
			return SecretsStatus{}, err
		}
	} else {
		if err := m.Vault.Unlock(ctx, &passphrase); err != nil {
			return SecretsStatus{}, err
		}
	}
	m.changed()
	return m.Status(), nil
}

// Lock zeroes the in-memory key for passphrase-protected vaults.
func (m *SecretManager) Lock() (SecretsStatus, error) {
	if m.Vault.Protection() != ProtectionPassphrase {
		return SecretsStatus{}, NewError(ErrInvalid, "Only a passphrase-protected vault can be locked.")
	}
	m.Vault.Lock()
	m.changed()
	return m.Status(), nil
}

// ReloadProviderConfig reloads providers.json and returns the current status.
func (m *SecretManager) ReloadProviderConfig() SecretsStatus {
	if m.Config != nil {
		m.Config.Reload()
	}
	return m.Status()
}

// SetProvider stores one provider's credentials or overrides, initializing an empty os-keychain vault if needed.
func (m *SecretManager) SetProvider(ctx context.Context, upd ProviderUpdate) (SecretsStatus, error) {
	defs := m.definitions()
	var matched *ResolvedProviderDefinition
	ids := make([]string, len(defs))
	for i := range defs {
		ids[i] = defs[i].ID
		if defs[i].ID == upd.Provider {
			matched = &defs[i]
		}
	}
	if matched == nil {
		return SecretsStatus{}, NewError(ErrInvalid, fmt.Sprintf("provider must be one of: %s.", strings.Join(ids, ", ")))
	}
	if upd.BaseURL != nil {
		trimmed := strings.TrimSpace(*upd.BaseURL)
		if trimmed != "" {
			if _, err := ParseBaseURL(trimmed, "The base URL", matched.API); err != nil {
				return SecretsStatus{}, err
			}
		}
	}
	if m.Vault.State() == StateUninitialized {
		if err := m.Vault.Initialize(ctx, nil); err != nil {
			return SecretsStatus{}, err
		}
	}
	if err := m.Vault.UpdateProvider(ctx, upd.Provider, ProviderPatch{
		APIKey:      upd.APIKey,
		ClearAPIKey: upd.ClearAPIKey,
		BaseURL:     upd.BaseURL,
		Model:       upd.Model,
	}); err != nil {
		return SecretsStatus{}, err
	}
	m.changed()
	return m.Status(), nil
}

// SetServiceSecret stores or clears a scoped non-LLM service secret.
func (m *SecretManager) SetServiceSecret(ctx context.Context, upd ServiceSecretUpdate) (SecretsStatus, error) {
	if err := assertServiceScope(upd.Scope); err != nil {
		return SecretsStatus{}, err
	}
	if err := assertServiceSecretName(upd.Name); err != nil {
		return SecretsStatus{}, err
	}
	if upd.Clear {
		return m.DeleteServiceSecret(ctx, upd.Scope, upd.Name)
	}
	if upd.Value == nil || strings.TrimSpace(*upd.Value) == "" {
		return SecretsStatus{}, NewError(ErrInvalid, "value must be a non-empty string.")
	}
	if errMsg := m.Vault.Error(); errMsg != "" {
		return SecretsStatus{}, NewError(ErrUnavailable, errMsg)
	}
	if m.Vault.State() == StateUninitialized {
		if err := m.Vault.Initialize(ctx, nil); err != nil {
			return SecretsStatus{}, err
		}
	}
	if err := m.Vault.SetServiceSecret(ctx, upd.Scope, upd.Name, *upd.Value); err != nil {
		return SecretsStatus{}, err
	}
	m.notify()
	return m.Status(), nil
}

// DeleteServiceSecret deletes one scoped service secret.
func (m *SecretManager) DeleteServiceSecret(ctx context.Context, scope, name string) (SecretsStatus, error) {
	if err := assertServiceScope(scope); err != nil {
		return SecretsStatus{}, err
	}
	if err := assertServiceSecretName(name); err != nil {
		return SecretsStatus{}, err
	}
	if errMsg := m.Vault.Error(); errMsg != "" {
		return SecretsStatus{}, NewError(ErrUnavailable, errMsg)
	}
	if m.needsUnlock() {
		return SecretsStatus{}, NewError(ErrLocked, "Unlock the vault before deleting a service secret.")
	}
	if m.Vault.State() == StateUninitialized {
		exists, err := m.Vault.ExistsOnDisk()
		if err != nil {
			return SecretsStatus{}, err
		}
		if exists {
			return SecretsStatus{}, NewError(ErrUnavailable, "Another Albiagent process created the vault meanwhile; restart to access it.")
		}
		return m.Status(), nil
	}
	removed, err := m.Vault.DeleteServiceSecret(ctx, scope, name)
	if err != nil {
		return SecretsStatus{}, err
	}
	if removed {
		m.notify()
	}
	return m.Status(), nil
}

// UpsertProviderConfig creates or updates an entry in providers.json while clearing stale keys on new custom IDs.
func (m *SecretManager) UpsertProviderConfig(ctx context.Context, id string, raw map[string]any) (SecretsStatus, error) {
	if m.Config == nil {
		return SecretsStatus{}, NewError(ErrUnavailable, "Provider configuration store is not enabled.")
	}
	if !IsValidProviderID(id) {
		return SecretsStatus{}, NewError(ErrInvalid, fmt.Sprintf("Invalid provider id: %s. Use lowercase letters, digits, '.', '_' or '-'.", id))
	}
	vaultTouched := false
	var seqAfterClear uint64

	_, err := m.Config.Upsert(id, raw, func() error {
		defer func() {
			m.mu.Lock()
			seqAfterClear = m.changeSeq
			m.mu.Unlock()
		}()
		return m.clearLeftovers(ctx, id, func() {
			vaultTouched = true
		})
	})

	m.mu.Lock()
	sameSeq := m.changeSeq == seqAfterClear
	m.mu.Unlock()
	if vaultTouched && sameSeq {
		m.changed()
	}
	if err != nil {
		return SecretsStatus{}, err
	}
	return m.Status(), nil
}

// DeleteCustomProvider deletes a custom provider from providers.json and cleans its vault entry.
func (m *SecretManager) DeleteCustomProvider(ctx context.Context, id string) (SecretsStatus, error) {
	if m.Config == nil {
		return SecretsStatus{}, NewError(ErrUnavailable, "Provider configuration store is not enabled.")
	}
	if !IsValidProviderID(id) {
		return SecretsStatus{}, NewError(ErrInvalid, fmt.Sprintf("Invalid provider id: %s.", id))
	}
	if IsBuiltinProviderID(id) {
		return SecretsStatus{}, NewError(ErrInvalid, fmt.Sprintf("Built-in provider %q cannot be deleted.", id))
	}
	if !m.Config.Has(id) {
		return SecretsStatus{}, NewError(ErrInvalid, fmt.Sprintf("Unknown provider %q.", id))
	}
	if m.needsUnlock() {
		return SecretsStatus{}, NewError(ErrLocked, fmt.Sprintf("Unlock the vault before deleting %q, so its stored key is deleted too.", id))
	}
	if m.Vault.State() == StateUninitialized {
		exists, err := m.Vault.ExistsOnDisk()
		if err != nil {
			return SecretsStatus{}, err
		}
		if exists {
			return SecretsStatus{}, NewError(ErrUnavailable, fmt.Sprintf("Another Albiagent process created the vault meanwhile; restart before deleting %q, so its stored key is deleted too.", id))
		}
	}
	if _, err := m.Config.Remove(id); err != nil {
		return SecretsStatus{}, err
	}
	if m.Vault.State() == StateUnlocked {
		err := m.Vault.DeleteProvider(ctx, id)
		m.changed()
		if err != nil {
			return SecretsStatus{}, err
		}
	}
	return m.Status(), nil
}

func (m *SecretManager) clearLeftovers(ctx context.Context, id string, onTouch func()) error {
	if m.needsUnlock() {
		return NewError(ErrLocked, fmt.Sprintf("Unlock the vault before adding %q, so anything stored under that ID before can be cleared.", id))
	}
	if errMsg := m.Vault.Error(); errMsg != "" {
		return NewError(ErrUnavailable, fmt.Sprintf("Fix the Albiagent vault before adding %q: while it can't be opened, a key stored under that ID before can't be cleared. %s", id, errMsg))
	}
	if m.Vault.State() == StateUninitialized {
		exists, err := m.Vault.ExistsOnDisk()
		if err != nil {
			return err
		}
		if exists {
			return NewError(ErrUnavailable, fmt.Sprintf("Another Albiagent process created the vault meanwhile; restart before adding %q, so anything stored under that ID before can be cleared.", id))
		}
	}
	if m.Vault.State() == StateUnlocked {
		if onTouch != nil {
			onTouch()
		}
		return m.Vault.DeleteProvider(ctx, id)
	}
	return nil
}

func (m *SecretManager) needsUnlock() bool {
	return m.Vault.State() == StateLocked && m.Vault.Error() == ""
}

func (m *SecretManager) definitions() []ResolvedProviderDefinition {
	if m.Config != nil {
		return m.Config.List()
	}
	return DefaultProviderDefinitions()
}

func (m *SecretManager) changed() {
	m.mu.Lock()
	m.changeSeq++
	m.mu.Unlock()
	m.refreshSessions()
	m.notify()
}

func (m *SecretManager) refreshSessions() {
	waiting := false
	if m.hook != nil {
		waiting = m.hook.RefreshIdleSessions(m.Vault, m.Config)
	}
	m.mu.Lock()
	m.pendingRefresh = waiting
	m.mu.Unlock()
}

func (m *SecretManager) notify() {
	m.mu.Lock()
	listeners := make([]func(), 0, len(m.listeners))
	for _, fn := range m.listeners {
		listeners = append(listeners, fn)
	}
	m.mu.Unlock()
	for _, fn := range listeners {
		fn()
	}
}

func maskHeaders(headers types.ProviderHeaders) types.ProviderHeaders {
	out := make(types.ProviderHeaders, len(headers))
	for k, v := range headers {
		if v == nil {
			out[k] = nil
		} else {
			m := maskToken
			out[k] = &m
		}
	}
	return out
}

func maskModelHeaders(models []ProviderModelConfig) []ProviderModelConfig {
	out := cloneModels(models)
	for i := range out {
		if out[i].Headers != nil {
			out[i].Headers = maskHeaders(out[i].Headers)
		}
	}
	return out
}
