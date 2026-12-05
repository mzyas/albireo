package provider

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/mzyas/albiagent/runtime/internal/types"
	"github.com/mzyas/albiagent/runtime/internal/vault"
)

// ProviderFactory constructs a Provider from a resolved vault configuration.
type ProviderFactory func(cfg ResolvedProviderConfig) types.Provider

// ResolvedProviderConfig holds the explicit endpoint, auth, model, and compat config used to build a Provider.
type ResolvedProviderConfig struct {
	ID      string
	API     types.WireAPI
	Auth    types.ProviderAuthMode
	APIKey  string
	BaseURL string
	Model   string
	Headers types.ProviderHeaders
	Compat  vault.ProviderCompat
	Models  []vault.ProviderModelConfig
}

// UnconfiguredProvider acts as a stand-in when a provider lacks a valid key or baseURL.
type UnconfiguredProvider struct {
	id           string
	defaultModel string
	Reason       string
}

// NewUnconfiguredProvider creates an UnconfiguredProvider failing turns with reason.
func NewUnconfiguredProvider(id, defaultModel, reason string) *UnconfiguredProvider {
	return &UnconfiguredProvider{id: id, defaultModel: defaultModel, Reason: reason}
}

func (u *UnconfiguredProvider) ID() string           { return u.id }
func (u *UnconfiguredProvider) DefaultModel() string { return u.defaultModel }

func (u *UnconfiguredProvider) RunTurn(context.Context, types.TurnRequest, func(types.StreamEvent)) (types.TurnResult, error) {
	return types.TurnResult{}, errors.New(u.Reason)
}

// RedactingProvider scrubs the provider's API key from any error returned by RunTurn.
type RedactingProvider struct {
	inner  types.Provider
	secret string
}

func (r *RedactingProvider) ID() string           { return r.inner.ID() }
func (r *RedactingProvider) DefaultModel() string { return r.inner.DefaultModel() }

func (r *RedactingProvider) RunTurn(ctx context.Context, req types.TurnRequest, onEvent func(types.StreamEvent)) (types.TurnResult, error) {
	res, err := r.inner.RunTurn(ctx, req, onEvent)
	if err != nil {
		return res, vault.RedactError(err, r.secret)
	}
	return res, nil
}

// Registry lazily constructs and caches providers by ID, preserving registration order.
type Registry struct {
	mu        sync.Mutex
	order     []string
	factories map[string]func() types.Provider
	cache     map[string]types.Provider
}

// NewRegistry creates an empty Provider Registry.
func NewRegistry() *Registry {
	return &Registry{
		factories: make(map[string]func() types.Provider),
		cache:     make(map[string]types.Provider),
	}
}

// Register adds or replaces a provider factory and drops any cached instance.
func (r *Registry) Register(id string, factory func() types.Provider) *Registry {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, exists := r.factories[id]; !exists {
		r.order = append(r.order, id)
	}
	r.factories[id] = factory
	delete(r.cache, id)
	return r
}

// Unregister removes a provider and its cached instance.
func (r *Registry) Unregister(id string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, exists := r.factories[id]; !exists {
		return false
	}
	delete(r.factories, id)
	delete(r.cache, id)
	r.order = slices.DeleteFunc(r.order, func(x string) bool { return x == id })
	return true
}

func (r *Registry) Has(id string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	_, ok := r.factories[id]
	return ok
}

func (r *Registry) IDs() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.order)
}

func (r *Registry) Get(id string) (types.Provider, error) {
	r.mu.Lock()
	if cached, ok := r.cache[id]; ok {
		r.mu.Unlock()
		return cached, nil
	}
	factory, ok := r.factories[id]
	if !ok {
		avail := strings.Join(r.order, ", ")
		r.mu.Unlock()
		return nil, fmt.Errorf("Unknown provider %q. Available: %s", id, avail)
	}
	r.mu.Unlock()

	prov := factory()
	r.mu.Lock()
	// Another concurrent Get may have cached it; store if factory unchanged.
	r.cache[id] = prov
	r.mu.Unlock()
	return prov, nil
}

// CreateVaultRegistry creates a new Registry populated from vstore and optional config.
func CreateVaultRegistry(
	vstore *vault.VaultStore,
	factories map[string]ProviderFactory,
	cfg *vault.ProviderConfigStore,
) *Registry {
	return RegisterVaultProviders(NewRegistry(), vstore, factories, cfg)
}

// RegisterVaultProviders registers (and prunes) vault-backed provider factories on reg.
func RegisterVaultProviders(
	reg *Registry,
	vstore *vault.VaultStore,
	factories map[string]ProviderFactory,
	cfg *vault.ProviderConfigStore,
) *Registry {
	defs := vault.DefaultProviderDefinitions()
	if cfg != nil {
		defs = cfg.List()
	}
	active := make(map[string]struct{}, len(defs))
	for _, d := range defs {
		active[d.ID] = struct{}{}
	}
	for _, existingID := range reg.IDs() {
		if _, keep := active[existingID]; !keep {
			reg.Unregister(existingID)
		}
	}

	var secrets *vault.VaultSecrets
	if vstore.State() == vault.StateUnlocked {
		if s, err := vstore.Read(); err == nil {
			secrets = &s
		}
	}

	for _, def := range defs {
		var entryPtr *vault.ProviderSecret
		if secrets != nil {
			if e, ok := secrets.Providers[def.ID]; ok {
				entryPtr = &e
			}
		}
		model := def.DefaultModel
		if entryPtr != nil && entryPtr.Model != "" {
			model = entryPtr.Model
		}
		prob := vault.ProblemWith(vstore, def, entryPtr)
		if prob != nil {
			id, m, msg := def.ID, model, prob.Message
			reg.Register(id, func() types.Provider {
				return NewUnconfiguredProvider(id, m, msg)
			})
			continue
		}

		baseURL := def.BaseURL
		if entryPtr != nil && entryPtr.BaseURL != "" {
			baseURL = entryPtr.BaseURL
		}
		apiKey := ""
		if def.Auth != types.AuthModeNone && entryPtr != nil {
			apiKey = entryPtr.APIKey
		}

		resolved := ResolvedProviderConfig{
			ID:      def.ID,
			API:     def.API,
			Auth:    def.Auth,
			APIKey:  apiKey,
			BaseURL: baseURL,
			Model:   model,
			Headers: types.CloneHeaders(def.Headers),
			Compat:  def.Compat,
			Models:  def.Models,
		}
		factory := CreateProviderFromConfig
		if factories != nil {
			if customFactory, ok := factories[def.ID]; ok && customFactory != nil {
				factory = customFactory
			}
		}
		reg.Register(def.ID, func() types.Provider {
			inner := factory(resolved)
			if resolved.APIKey != "" {
				return &RedactingProvider{inner: inner, secret: resolved.APIKey}
			}
			return inner
		})
	}
	return reg
}

// CreateProviderFromConfig constructs one of the four built-in HTTP+SSE wire adapters.
func CreateProviderFromConfig(cfg ResolvedProviderConfig) types.Provider {
	switch cfg.API {
	case types.WireAPIAnthropicMessages:
		overrides := make(map[string]AnthropicModelOverride)
		for _, m := range cfg.Models {
			if m.MaxTokens == nil && m.Headers == nil && m.Compat == nil {
				continue
			}
			var c AnthropicCompat
			if m.Compat != nil {
				c = anthropicCompatFromVault(*m.Compat)
			}
			overrides[m.ID] = AnthropicModelOverride{
				MaxTokens: m.MaxTokens,
				Headers:   types.CloneHeaders(m.Headers),
				Compat:    c,
			}
		}
		opts := AnthropicOptions{
			ID:             cfg.ID,
			BaseURL:        cfg.BaseURL,
			Model:          cfg.Model,
			Auth:           cfg.Auth,
			Headers:        types.CloneHeaders(cfg.Headers),
			Compat:         anthropicCompatFromVault(cfg.Compat),
			ModelOverrides: overrides,
		}
		if cfg.Auth == types.AuthModeBearer {
			opts.AuthToken = cfg.APIKey
		} else if cfg.Auth == types.AuthModeAPIKey {
			opts.APIKey = cfg.APIKey
		}
		return NewAnthropicProvider(opts)

	case types.WireAPIOpenAIResponses:
		overrides := make(map[string]OpenAIResponsesModelOverride)
		for _, m := range cfg.Models {
			if m.MaxTokens == nil && m.Headers == nil && m.Compat == nil {
				continue
			}
			var c OpenAIResponsesCompat
			if m.Compat != nil {
				c = openAIResponsesCompatFromVault(*m.Compat)
			}
			overrides[m.ID] = OpenAIResponsesModelOverride{
				MaxTokens: m.MaxTokens,
				Headers:   types.CloneHeaders(m.Headers),
				Compat:    c,
			}
		}
		opts := OpenAIResponsesOptions{
			ID:             cfg.ID,
			BaseURL:        cfg.BaseURL,
			Model:          cfg.Model,
			Auth:           cfg.Auth,
			Headers:        types.CloneHeaders(cfg.Headers),
			Compat:         openAIResponsesCompatFromVault(cfg.Compat),
			ModelOverrides: overrides,
		}
		if cfg.Auth != types.AuthModeNone {
			opts.APIKey = cfg.APIKey
		}
		return NewOpenAIResponsesProvider(opts)

	case types.WireAPIGoogleGenerativeAI:
		overrides := make(map[string]GoogleModelOverride)
		for _, m := range cfg.Models {
			if m.MaxTokens == nil && m.Headers == nil && m.Compat == nil {
				continue
			}
			var c GoogleCompat
			if m.Compat != nil {
				c = googleCompatFromVault(*m.Compat)
			}
			overrides[m.ID] = GoogleModelOverride{
				MaxTokens: m.MaxTokens,
				Headers:   types.CloneHeaders(m.Headers),
				Compat:    c,
			}
		}
		opts := GoogleOptions{
			ID:             cfg.ID,
			BaseURL:        cfg.BaseURL,
			Model:          cfg.Model,
			Auth:           cfg.Auth,
			Headers:        types.CloneHeaders(cfg.Headers),
			Compat:         googleCompatFromVault(cfg.Compat),
			ModelOverrides: overrides,
		}
		if cfg.Auth != types.AuthModeNone {
			opts.APIKey = cfg.APIKey
		}
		return NewGoogleProvider(opts)

	default:
		overrides := make(map[string]OpenAIModelOverride)
		for _, m := range cfg.Models {
			if m.MaxTokens == nil && m.Headers == nil && m.Compat == nil {
				continue
			}
			var c OpenAICompletionsCompat
			if m.Compat != nil {
				c = openAICompatFromVault(*m.Compat)
			}
			overrides[m.ID] = OpenAIModelOverride{
				MaxTokens: m.MaxTokens,
				Headers:   types.CloneHeaders(m.Headers),
				Compat:    c,
			}
		}
		opts := OpenAIOptions{
			ID:             cfg.ID,
			BaseURL:        cfg.BaseURL,
			Model:          cfg.Model,
			Auth:           cfg.Auth,
			Headers:        types.CloneHeaders(cfg.Headers),
			Compat:         openAICompatFromVault(cfg.Compat),
			ModelOverrides: overrides,
		}
		if cfg.Auth != types.AuthModeNone {
			opts.APIKey = cfg.APIKey
		}
		return NewOpenAIProvider(opts)
	}
}
