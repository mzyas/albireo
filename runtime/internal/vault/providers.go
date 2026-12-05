package vault

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/mzyas/albiagent/runtime/internal/fsutil"
	"github.com/mzyas/albiagent/runtime/internal/types"
)

const (
	ProvidersFile           = "providers.json"
	missingFileRecheckDelay = 150 * time.Millisecond
)

var headerNamePattern = regexp.MustCompile("^[!#$%&'*+\\-.^_`|~0-9A-Za-z]+$")

// ProviderCompat holds per-wire-API compatibility toggles.
type ProviderCompat struct {
	// Anthropic Messages
	SupportsEagerToolInputStreaming *bool  `json:"supportsEagerToolInputStreaming,omitempty"`
	SupportsFallbacks               *bool  `json:"supportsFallbacks,omitempty"`
	ThinkingMode                    string `json:"thinkingMode,omitempty"`

	// OpenAI Completions
	MaxTokensField                  string `json:"maxTokensField,omitempty"`
	SupportsUsageInStreaming        *bool  `json:"supportsUsageInStreaming,omitempty"`
	SupportsDeveloperRole           *bool  `json:"supportsDeveloperRole,omitempty"`
	RequiresNonNullAssistantContent *bool  `json:"requiresNonNullAssistantContent,omitempty"`

	// OpenAI Responses
	ReasoningEffort           string `json:"reasoningEffort,omitempty"`
	ReasoningSummary          string `json:"reasoningSummary,omitempty"`
	Store                     *bool  `json:"store,omitempty"`
	IncludeEncryptedReasoning *bool  `json:"includeEncryptedReasoning,omitempty"`

	// Google Generative AI
	SchemaField     string `json:"schemaField,omitempty"`
	IncludeThoughts *bool  `json:"includeThoughts,omitempty"`
	ThinkingBudget  *int   `json:"thinkingBudget,omitempty"`
	ThinkingLevel   string `json:"thinkingLevel,omitempty"`
}

func boolPtr(b bool) *bool { return &b }

func cloneCompat(c ProviderCompat) ProviderCompat {
	out := c
	if c.SupportsEagerToolInputStreaming != nil {
		out.SupportsEagerToolInputStreaming = boolPtr(*c.SupportsEagerToolInputStreaming)
	}
	if c.SupportsFallbacks != nil {
		out.SupportsFallbacks = boolPtr(*c.SupportsFallbacks)
	}
	if c.SupportsUsageInStreaming != nil {
		out.SupportsUsageInStreaming = boolPtr(*c.SupportsUsageInStreaming)
	}
	if c.SupportsDeveloperRole != nil {
		out.SupportsDeveloperRole = boolPtr(*c.SupportsDeveloperRole)
	}
	if c.RequiresNonNullAssistantContent != nil {
		out.RequiresNonNullAssistantContent = boolPtr(*c.RequiresNonNullAssistantContent)
	}
	if c.Store != nil {
		out.Store = boolPtr(*c.Store)
	}
	if c.IncludeEncryptedReasoning != nil {
		out.IncludeEncryptedReasoning = boolPtr(*c.IncludeEncryptedReasoning)
	}
	if c.IncludeThoughts != nil {
		out.IncludeThoughts = boolPtr(*c.IncludeThoughts)
	}
	if c.ThinkingBudget != nil {
		v := *c.ThinkingBudget
		out.ThinkingBudget = &v
	}
	return out
}

func mergeCompat(base, override ProviderCompat) ProviderCompat {
	out := cloneCompat(base)
	if override.SupportsEagerToolInputStreaming != nil {
		out.SupportsEagerToolInputStreaming = boolPtr(*override.SupportsEagerToolInputStreaming)
	}
	if override.SupportsFallbacks != nil {
		out.SupportsFallbacks = boolPtr(*override.SupportsFallbacks)
	}
	if override.ThinkingMode != "" {
		out.ThinkingMode = override.ThinkingMode
	}
	if override.MaxTokensField != "" {
		out.MaxTokensField = override.MaxTokensField
	}
	if override.SupportsUsageInStreaming != nil {
		out.SupportsUsageInStreaming = boolPtr(*override.SupportsUsageInStreaming)
	}
	if override.SupportsDeveloperRole != nil {
		out.SupportsDeveloperRole = boolPtr(*override.SupportsDeveloperRole)
	}
	if override.RequiresNonNullAssistantContent != nil {
		out.RequiresNonNullAssistantContent = boolPtr(*override.RequiresNonNullAssistantContent)
	}
	if override.ReasoningEffort != "" {
		out.ReasoningEffort = override.ReasoningEffort
	}
	if override.ReasoningSummary != "" {
		out.ReasoningSummary = override.ReasoningSummary
	}
	if override.Store != nil {
		out.Store = boolPtr(*override.Store)
	}
	if override.IncludeEncryptedReasoning != nil {
		out.IncludeEncryptedReasoning = boolPtr(*override.IncludeEncryptedReasoning)
	}
	if override.SchemaField != "" {
		out.SchemaField = override.SchemaField
	}
	if override.IncludeThoughts != nil {
		out.IncludeThoughts = boolPtr(*override.IncludeThoughts)
	}
	if override.ThinkingBudget != nil {
		v := *override.ThinkingBudget
		out.ThinkingBudget = &v
	}
	if override.ThinkingLevel != "" {
		out.ThinkingLevel = override.ThinkingLevel
	}
	return out
}

func defaultAnthropicCompat() ProviderCompat {
	return ProviderCompat{
		SupportsEagerToolInputStreaming: boolPtr(true),
		SupportsFallbacks:               boolPtr(true),
		ThinkingMode:                    "adaptive",
	}
}

func customAnthropicCompat() ProviderCompat {
	return ProviderCompat{
		SupportsEagerToolInputStreaming: boolPtr(false),
		SupportsFallbacks:               boolPtr(false),
		ThinkingMode:                    "none",
	}
}

func defaultOpenAICompat() ProviderCompat {
	return ProviderCompat{
		MaxTokensField:                  "max_completion_tokens",
		SupportsUsageInStreaming:        boolPtr(true),
		SupportsDeveloperRole:           boolPtr(false),
		RequiresNonNullAssistantContent: boolPtr(false),
	}
}

func defaultOpenAIResponsesCompat() ProviderCompat {
	return ProviderCompat{
		Store:                     boolPtr(false),
		IncludeEncryptedReasoning: boolPtr(false),
	}
}

func defaultGoogleCompat() ProviderCompat {
	return ProviderCompat{
		SchemaField:     "parametersJsonSchema",
		IncludeThoughts: boolPtr(true),
	}
}

func defaultCompatFor(api types.WireAPI) ProviderCompat {
	switch api {
	case types.WireAPIAnthropicMessages:
		return customAnthropicCompat()
	case types.WireAPIOpenAIResponses:
		return defaultOpenAIResponsesCompat()
	case types.WireAPIGoogleGenerativeAI:
		return defaultGoogleCompat()
	default:
		return defaultOpenAICompat()
	}
}

// ProviderModelConfig describes one configured model inside a provider entry.
type ProviderModelConfig struct {
	ID            string                `json:"id"`
	Name          string                `json:"name,omitempty"`
	MaxTokens     *int                  `json:"maxTokens,omitempty"`
	ContextWindow *int                  `json:"contextWindow,omitempty"`
	Headers       types.ProviderHeaders `json:"headers,omitempty"`
	Compat        *ProviderCompat       `json:"compat,omitempty"`
}

func cloneModels(models []ProviderModelConfig) []ProviderModelConfig {
	out := make([]ProviderModelConfig, len(models))
	for i, m := range models {
		cp := m
		if m.MaxTokens != nil {
			v := *m.MaxTokens
			cp.MaxTokens = &v
		}
		if m.ContextWindow != nil {
			v := *m.ContextWindow
			cp.ContextWindow = &v
		}
		if m.Headers != nil {
			cp.Headers = types.CloneHeaders(m.Headers)
		}
		if m.Compat != nil {
			cc := cloneCompat(*m.Compat)
			cp.Compat = &cc
		}
		out[i] = cp
	}
	return out
}

// ProviderConfigEntry is a raw entry stored in providers.json.
type ProviderConfigEntry struct {
	Name         string                 `json:"name,omitempty"`
	API          types.WireAPI          `json:"api,omitempty"`
	BaseURL      string                 `json:"baseURL,omitempty"`
	DefaultModel string                 `json:"defaultModel,omitempty"`
	Auth         types.ProviderAuthMode `json:"auth,omitempty"`
	Headers      types.ProviderHeaders  `json:"headers,omitempty"`
	Compat       *ProviderCompat        `json:"compat,omitempty"`
	Models       []ProviderModelConfig  `json:"models,omitempty"`
}

func cloneEntry(e ProviderConfigEntry) ProviderConfigEntry {
	cp := e
	if e.Headers != nil {
		cp.Headers = types.CloneHeaders(e.Headers)
	}
	if e.Compat != nil {
		cc := cloneCompat(*e.Compat)
		cp.Compat = &cc
	}
	if e.Models != nil {
		cp.Models = cloneModels(e.Models)
	}
	return cp
}

// ResolvedProviderDefinition is the merged built-in or custom provider definition.
type ResolvedProviderDefinition struct {
	ID           string
	Name         string
	API          types.WireAPI
	BaseURL      string
	DefaultModel string
	Auth         types.ProviderAuthMode
	Builtin      bool
	Headers      types.ProviderHeaders
	Compat       ProviderCompat
	Models       []ProviderModelConfig
}

func builtinDefaults() map[string]ResolvedProviderDefinition {
	return map[string]ResolvedProviderDefinition{
		"anthropic": {
			ID:           "anthropic",
			Name:         "Anthropic",
			API:          types.WireAPIAnthropicMessages,
			BaseURL:      types.AnthropicDefaultBaseURL,
			DefaultModel: types.AnthropicDefaultModel,
			Auth:         types.AuthModeAPIKey,
			Builtin:      true,
			Compat:       defaultAnthropicCompat(),
			Models:       []ProviderModelConfig{},
		},
		"openai": {
			ID:           "openai",
			Name:         "OpenAI",
			API:          types.WireAPIOpenAICompletions,
			BaseURL:      types.OpenAIDefaultBaseURL,
			DefaultModel: types.OpenAIDefaultModel,
			Auth:         types.AuthModeAPIKey,
			Builtin:      true,
			Compat:       defaultOpenAICompat(),
			Models:       []ProviderModelConfig{},
		},
	}
}

// DefaultProviderDefinitions returns the built-in provider definitions without overrides.
func DefaultProviderDefinitions() []ResolvedProviderDefinition {
	defs := builtinDefaults()
	out := make([]ResolvedProviderDefinition, 0, len(BuiltinProviderIDs))
	for _, id := range BuiltinProviderIDs {
		out = append(out, defs[id])
	}
	return out
}

// ProviderConfigWatcher follows commits to ProviderConfigStore.
type ProviderConfigWatcher interface {
	Keep() []string
	Committed()
}

type providerSnapshot struct {
	order   []string
	entries map[string]ProviderConfigEntry
	problem string
}

// ProviderConfigStoreOptions configures OpenProviderConfig.
type ProviderConfigStoreOptions struct {
	Dir string
}

// ProviderConfigStore manages non-secret provider endpoint definitions in providers.json.
type ProviderConfigStore struct {
	dir  string
	file string

	opMu    sync.Mutex
	stateMu sync.RWMutex

	order    []string
	entries  map[string]ProviderConfigEntry
	problem  string
	retained map[string]struct{}
	watchers map[int]ProviderConfigWatcher
	nextWat  int
}

// OpenProviderConfig reads and validates providers.json without failing on a missing or corrupt file.
func OpenProviderConfig(opts ProviderConfigStoreOptions) *ProviderConfigStore {
	dir := opts.Dir
	if dir == "" {
		dir = fsutil.DefaultConfigDir()
	}
	s := &ProviderConfigStore{
		dir:      dir,
		file:     filepath.Join(dir, ProvidersFile),
		entries:  map[string]ProviderConfigEntry{},
		retained: map[string]struct{}{},
		watchers: map[int]ProviderConfigWatcher{},
	}
	s.commit(s.readSnapshot())
	return s
}

func (s *ProviderConfigStore) Dir() string  { return s.dir }
func (s *ProviderConfigStore) File() string { return s.file }

func (s *ProviderConfigStore) Error() string {
	s.stateMu.RLock()
	defer s.stateMu.RUnlock()
	return s.problem
}

func (s *ProviderConfigStore) Retained() map[string]struct{} {
	s.stateMu.RLock()
	defer s.stateMu.RUnlock()
	out := make(map[string]struct{}, len(s.retained))
	for k := range s.retained {
		out[k] = struct{}{}
	}
	return out
}

// Watch registers a watcher and returns an unsubscribe function.
func (s *ProviderConfigStore) Watch(w ProviderConfigWatcher) func() {
	s.stateMu.Lock()
	id := s.nextWat
	s.nextWat++
	s.watchers[id] = w
	s.stateMu.Unlock()
	return func() {
		s.stateMu.Lock()
		delete(s.watchers, id)
		s.stateMu.Unlock()
	}
}

// List returns all resolved providers: built-ins first, then custom providers in file order.
func (s *ProviderConfigStore) List() []ResolvedProviderDefinition {
	s.stateMu.RLock()
	defer s.stateMu.RUnlock()
	return resolveDefinitions(s.order, s.entries)
}

// IDs returns all known provider IDs in canonical display order.
func (s *ProviderConfigStore) IDs() []string {
	list := s.List()
	out := make([]string, len(list))
	for i, d := range list {
		out[i] = d.ID
	}
	return out
}

func (s *ProviderConfigStore) Get(id string) (ResolvedProviderDefinition, bool) {
	for _, d := range s.List() {
		if d.ID == id {
			return d, true
		}
	}
	return ResolvedProviderDefinition{}, false
}

func (s *ProviderConfigStore) Has(id string) bool {
	_, ok := s.Get(id)
	return ok
}

func (s *ProviderConfigStore) RawEntry(id string) (ProviderConfigEntry, bool) {
	s.stateMu.RLock()
	defer s.stateMu.RUnlock()
	e, ok := s.entries[id]
	if !ok {
		return ProviderConfigEntry{}, false
	}
	return cloneEntry(e), true
}

// Reload re-reads providers.json and reports whether anything visible changed.
func (s *ProviderConfigStore) Reload() bool {
	s.opMu.Lock()
	defer s.opMu.Unlock()
	return s.commit(s.readSnapshot())
}

// Upsert validates and writes a provider entry from a map payload or typed struct.
func (s *ProviderConfigStore) Upsert(id string, raw map[string]any, beforeCreate func() error) (ResolvedProviderDefinition, error) {
	s.opMu.Lock()
	defer s.opMu.Unlock()

	clean, err := ValidateProviderEntryMap(id, raw)
	if err != nil {
		return ResolvedProviderDefinition{}, err
	}
	_, curOrder, current, err := s.readForWrite()
	if err != nil {
		return ResolvedProviderDefinition{}, err
	}
	_, exists := current[id]
	if !IsBuiltinProviderID(id) && !exists && beforeCreate != nil {
		if err := beforeCreate(); err != nil {
			return ResolvedProviderDefinition{}, err
		}
	}
	next := make(map[string]ProviderConfigEntry, len(current)+1)
	for k, v := range current {
		next[k] = v
	}
	next[id] = clean
	nextOrder := slices.Clone(curOrder)
	if !exists {
		nextOrder = append(nextOrder, id)
	}
	if err := s.persist(nextOrder, next); err != nil {
		return ResolvedProviderDefinition{}, err
	}
	s.commit(providerSnapshot{order: nextOrder, entries: next})
	return resolveOne(id, &clean)
}

// Remove deletes a custom provider from providers.json unless a watcher marks it in use.
func (s *ProviderConfigStore) Remove(id string) (bool, error) {
	s.opMu.Lock()
	defer s.opMu.Unlock()

	if !IsValidProviderID(id) {
		return false, NewError(ErrInvalid, fmt.Sprintf("Invalid provider id: %s.", id))
	}
	if _, used := s.inUse()[id]; used {
		return false, inUseError(id)
	}
	origText, curOrder, current, err := s.readForWrite()
	if err != nil {
		return false, err
	}
	_, existed := current[id]
	next := make(map[string]ProviderConfigEntry, len(current))
	nextOrder := make([]string, 0, len(curOrder))
	for _, k := range curOrder {
		if k == id {
			continue
		}
		if v, ok := current[k]; ok {
			next[k] = v
			nextOrder = append(nextOrder, k)
		}
	}
	if existed {
		if err := s.persist(nextOrder, next); err != nil {
			return false, err
		}
	}
	if _, used := s.inUse()[id]; used {
		if existed {
			s.putBack(origText, nextOrder, next)
		}
		return false, inUseError(id)
	}
	s.commit(providerSnapshot{order: nextOrder, entries: next})
	return existed, nil
}

func (s *ProviderConfigStore) commit(snap providerSnapshot) bool {
	inUse := s.inUse()

	s.stateMu.Lock()
	entries := make(map[string]ProviderConfigEntry, len(snap.entries))
	order := slices.Clone(snap.order)
	for k, v := range snap.entries {
		entries[k] = cloneEntry(v)
	}
	kept := make(map[string]struct{})
	for _, id := range s.order {
		if _, used := inUse[id]; used {
			if _, inSnap := entries[id]; !inSnap {
				if prev, hadPrev := s.entries[id]; hadPrev {
					entries[id] = cloneEntry(prev)
					order = append(order, id)
					kept[id] = struct{}{}
				}
			}
		}
	}

	changed := !equalEntryMaps(s.order, s.entries, order, entries) ||
		snap.problem != s.problem ||
		!equalStringSets(kept, s.retained)

	s.order = order
	s.entries = entries
	s.problem = snap.problem
	s.retained = kept

	var watchers []ProviderConfigWatcher
	if changed {
		watchers = make([]ProviderConfigWatcher, 0, len(s.watchers))
		for _, w := range s.watchers {
			watchers = append(watchers, w)
		}
	}
	s.stateMu.Unlock()

	for _, w := range watchers {
		w.Committed()
	}
	return changed
}

func (s *ProviderConfigStore) inUse() map[string]struct{} {
	s.stateMu.RLock()
	watchers := make([]ProviderConfigWatcher, 0, len(s.watchers))
	for _, w := range s.watchers {
		watchers = append(watchers, w)
	}
	s.stateMu.RUnlock()

	ids := make(map[string]struct{})
	for _, w := range watchers {
		for _, id := range w.Keep() {
			if id != "" && !IsBuiltinProviderID(id) {
				ids[id] = struct{}{}
			}
		}
	}
	return ids
}

func (s *ProviderConfigStore) fileEntries() ([]string, map[string]ProviderConfigEntry) {
	s.stateMu.RLock()
	defer s.stateMu.RUnlock()
	order := make([]string, 0, len(s.order))
	out := make(map[string]ProviderConfigEntry, len(s.entries))
	for _, id := range s.order {
		if _, isKept := s.retained[id]; isKept {
			continue
		}
		if e, ok := s.entries[id]; ok {
			order = append(order, id)
			out[id] = cloneEntry(e)
		}
	}
	return order, out
}

func (s *ProviderConfigStore) hasFileEntries() bool {
	order, _ := s.fileEntries()
	return len(order) > 0
}

func (s *ProviderConfigStore) readText() ([]byte, bool, error) {
	text, found, err := readIfExists(s.file)
	if err != nil || found || !s.hasFileEntries() {
		return text, found, err
	}
	time.Sleep(missingFileRecheckDelay)
	return readIfExists(s.file)
}

func (s *ProviderConfigStore) describeErr(err error) string {
	var ve *Error
	if errors.As(err, &ve) {
		return fmt.Sprintf("%s (%s)", ve.Message, s.file)
	}
	return fmt.Sprintf("Cannot parse %s.", s.file)
}

func (s *ProviderConfigStore) readSnapshot() providerSnapshot {
	fallbackOrder, fallbackEntries := s.fileEntries()
	raw, found, err := s.readText()
	if err != nil {
		return providerSnapshot{
			order:   fallbackOrder,
			entries: fallbackEntries,
			problem: fmt.Sprintf("Cannot read %s.", s.file),
		}
	}
	if !found {
		return providerSnapshot{entries: map[string]ProviderConfigEntry{}}
	}
	order, entries, errs, fatalErr := parseProviders(raw, fallbackOrder, fallbackEntries)
	if fatalErr != nil {
		return providerSnapshot{
			order:   fallbackOrder,
			entries: fallbackEntries,
			problem: s.describeErr(fatalErr),
		}
	}
	var problem string
	if len(errs) > 0 {
		msgs := make([]string, len(errs))
		for i, e := range errs {
			msgs[i] = e.Error()
		}
		problem = fmt.Sprintf("%s (%s)", strings.Join(msgs, " "), s.file)
	}
	return providerSnapshot{order: order, entries: entries, problem: problem}
}

func (s *ProviderConfigStore) readForWrite() ([]byte, []string, map[string]ProviderConfigEntry, error) {
	raw, found, err := s.readText()
	if err != nil {
		return nil, nil, nil, NewError(ErrCorrupt, fmt.Sprintf("Cannot read %s.", s.file))
	}
	if !found {
		return nil, nil, map[string]ProviderConfigEntry{}, nil
	}
	order, entries, err := ParseProvidersFile(raw)
	if err != nil {
		return nil, nil, nil, NewError(
			ErrCorrupt,
			fmt.Sprintf("Fix or remove %s before saving provider settings: %s", s.file, s.describeErr(err)),
		)
	}
	return raw, order, entries, nil
}

func (s *ProviderConfigStore) persist(order []string, providers map[string]ProviderConfigEntry) error {
	encoded, err := encodeProvidersFile(order, providers)
	if err != nil {
		return err
	}
	return fsutil.WriteFileAtomic(s.file, encoded)
}

func (s *ProviderConfigStore) putBack(origText []byte, writtenOrder []string, written map[string]ProviderConfigEntry) {
	if origText != nil {
		if err := fsutil.WriteFileAtomic(s.file, origText); err == nil {
			return
		}
	}
	s.commit(providerSnapshot{order: writtenOrder, entries: written})
}

func readIfExists(file string) ([]byte, bool, error) {
	for attempt := 0; ; attempt++ {
		data, err := os.ReadFile(file)
		if err == nil {
			return data, true, nil
		}
		if errors.Is(err, os.ErrNotExist) {
			return nil, false, nil
		}
		if attempt < 1 && fsutil.IsTransientErr(err) {
			time.Sleep(missingFileRecheckDelay)
			continue
		}
		return nil, false, err
	}
}

func inUseError(id string) *Error {
	return NewError(ErrInvalid, fmt.Sprintf("Provider %q is in use; switch to another provider before deleting it.", id))
}

// ParseProvidersFile strictly validates providers.json (used before writing back).
func ParseProvidersFile(text []byte) ([]string, map[string]ProviderConfigEntry, error) {
	order, providers, errs, fatalErr := parseProviders(text, nil, nil)
	if fatalErr != nil {
		return nil, nil, fatalErr
	}
	if len(errs) > 0 {
		return nil, nil, errs[0]
	}
	return order, providers, nil
}

func parseProviders(
	text []byte,
	fallbackOrder []string,
	fallback map[string]ProviderConfigEntry,
) ([]string, map[string]ProviderConfigEntry, []error, error) {
	fileOrder, rawEntries, err := decodeProvidersObject(text)
	if err != nil {
		return nil, nil, nil, err
	}
	providers := make(map[string]ProviderConfigEntry, len(rawEntries))
	order := make([]string, 0, len(fileOrder))
	seenOrder := make(map[string]struct{}, len(fileOrder))
	var errs []error

	for _, id := range fileOrder {
		rawBytes := rawEntries[id]
		var val any
		dec := json.NewDecoder(bytes.NewReader(rawBytes))
		dec.UseNumber()
		if err := dec.Decode(&val); err != nil {
			errs = append(errs, NewError(ErrInvalid, fmt.Sprintf("Provider %q must be an object.", id)))
			if fb, ok := fallback[id]; ok {
				providers[id] = cloneEntry(fb)
				order = append(order, id)
				seenOrder[id] = struct{}{}
			}
			continue
		}
		m, ok := val.(map[string]any)
		if !ok || m == nil {
			errs = append(errs, NewError(ErrInvalid, fmt.Sprintf("Provider %q must be an object.", id)))
			if fb, ok := fallback[id]; ok {
				providers[id] = cloneEntry(fb)
				order = append(order, id)
				seenOrder[id] = struct{}{}
			}
			continue
		}
		entry, verr := ValidateProviderEntryMap(id, m)
		if verr != nil {
			errs = append(errs, verr)
			if fb, ok := fallback[id]; ok {
				providers[id] = cloneEntry(fb)
				order = append(order, id)
				seenOrder[id] = struct{}{}
			}
			continue
		}
		providers[id] = entry
		order = append(order, id)
		seenOrder[id] = struct{}{}
	}
	_ = fallbackOrder
	return order, providers, errs, nil
}

// decodeProvidersObject parses providers.json while preserving key insertion order inside "providers".
func decodeProvidersObject(text []byte) ([]string, map[string]json.RawMessage, error) {
	dec := json.NewDecoder(bytes.NewReader(text))
	dec.UseNumber()

	tok, err := dec.Token()
	if err != nil {
		return nil, nil, NewError(ErrCorrupt, fmt.Sprintf("%s is not valid JSON.", ProvidersFile))
	}
	delim, ok := tok.(json.Delim)
	if !ok || delim != '{' {
		return nil, nil, NewError(ErrInvalid, fmt.Sprintf("%s must contain a JSON object.", ProvidersFile))
	}

	var order []string
	var rawMap map[string]json.RawMessage
	hasProviders := false

	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return nil, nil, NewError(ErrCorrupt, fmt.Sprintf("%s is not valid JSON.", ProvidersFile))
		}
		key, ok := keyTok.(string)
		if !ok {
			return nil, nil, NewError(ErrCorrupt, fmt.Sprintf("%s is not valid JSON.", ProvidersFile))
		}
		if key != "providers" {
			return nil, nil, NewError(ErrInvalid, fmt.Sprintf("Unknown top-level field %q in %s.", key, ProvidersFile))
		}
		hasProviders = true
		var provBytes json.RawMessage
		if err := dec.Decode(&provBytes); err != nil {
			return nil, nil, NewError(ErrCorrupt, fmt.Sprintf("%s is not valid JSON.", ProvidersFile))
		}
		order, rawMap, err = decodeOrderedMap(provBytes)
		if err != nil {
			return nil, nil, err
		}
	}
	endTok, err := dec.Token()
	if err != nil || endTok != json.Delim('}') {
		return nil, nil, NewError(ErrCorrupt, fmt.Sprintf("%s is not valid JSON.", ProvidersFile))
	}
	if _, extraErr := dec.Token(); extraErr != io.EOF {
		return nil, nil, NewError(ErrCorrupt, fmt.Sprintf("%s is not valid JSON.", ProvidersFile))
	}
	if !hasProviders {
		return nil, map[string]json.RawMessage{}, nil
	}
	return order, rawMap, nil
}

func decodeOrderedMap(raw json.RawMessage) ([]string, map[string]json.RawMessage, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	tok, err := dec.Token()
	if err != nil {
		return nil, nil, NewError(ErrInvalid, fmt.Sprintf(`"providers" in %s must be an object.`, ProvidersFile))
	}
	if tok != json.Delim('{') {
		return nil, nil, NewError(ErrInvalid, fmt.Sprintf(`"providers" in %s must be an object.`, ProvidersFile))
	}
	order := make([]string, 0)
	entries := make(map[string]json.RawMessage)
	for dec.More() {
		kTok, err := dec.Token()
		if err != nil {
			return nil, nil, NewError(ErrCorrupt, fmt.Sprintf("%s is not valid JSON.", ProvidersFile))
		}
		id := kTok.(string)
		var val json.RawMessage
		if err := dec.Decode(&val); err != nil {
			return nil, nil, NewError(ErrCorrupt, fmt.Sprintf("%s is not valid JSON.", ProvidersFile))
		}
		if _, exists := entries[id]; !exists {
			order = append(order, id)
		}
		entries[id] = val
	}
	if _, err := dec.Token(); err != nil {
		return nil, nil, NewError(ErrCorrupt, fmt.Sprintf("%s is not valid JSON.", ProvidersFile))
	}
	return order, entries, nil
}

func encodeProvidersFile(order []string, providers map[string]ProviderConfigEntry) ([]byte, error) {
	var buf bytes.Buffer
	buf.WriteString("{\n  \"providers\": {")
	written := 0
	for _, id := range order {
		entry, ok := providers[id]
		if !ok {
			continue
		}
		if written == 0 {
			buf.WriteByte('\n')
		} else {
			buf.WriteString(",\n")
		}
		keyBytes, err := fsutil.MarshalJSONNoEscape(id)
		if err != nil {
			return nil, err
		}
		valBytes, err := fsutil.MarshalJSONIndentNoEscape(entry, "    ", "  ")
		if err != nil {
			return nil, err
		}
		valBytes = bytes.TrimSuffix(valBytes, []byte("\n"))
		buf.WriteString("    ")
		buf.Write(keyBytes)
		buf.WriteString(": ")
		buf.Write(valBytes)
		written++
	}
	if written > 0 {
		buf.WriteString("\n  ")
	}
	buf.WriteString("}\n}\n")
	return buf.Bytes(), nil
}

var (
	validWireAPIs = map[string]struct{}{
		string(types.WireAPIAnthropicMessages):  {},
		string(types.WireAPIOpenAICompletions):  {},
		string(types.WireAPIOpenAIResponses):    {},
		string(types.WireAPIGoogleGenerativeAI): {},
	}
	validAuthModes = map[string]struct{}{
		string(types.AuthModeAPIKey): {},
		string(types.AuthModeBearer): {},
		string(types.AuthModeNone):   {},
	}
	allowedProviderKeys = map[string]struct{}{
		"name":         {},
		"api":          {},
		"baseURL":      {},
		"defaultModel": {},
		"auth":         {},
		"headers":      {},
		"compat":       {},
		"models":       {},
	}
	allowedModelKeys = map[string]struct{}{
		"id":            {},
		"name":          {},
		"maxTokens":     {},
		"contextWindow": {},
		"headers":       {},
		"compat":        {},
	}
)

// ValidateProviderEntryMap strictly validates a raw decoded JSON object for a provider entry.
func ValidateProviderEntryMap(id string, raw map[string]any) (ProviderConfigEntry, error) {
	if !IsValidProviderID(id) {
		return ProviderConfigEntry{}, NewError(
			ErrInvalid,
			fmt.Sprintf("Invalid provider id: %s. Use lowercase letters, digits, '.', '_' or '-'.", id),
		)
	}
	if raw == nil {
		return ProviderConfigEntry{}, NewError(ErrInvalid, fmt.Sprintf("Provider %q must be an object.", id))
	}
	if _, hasKey := raw["apiKey"]; hasKey {
		return ProviderConfigEntry{}, NewError(
			ErrInvalid,
			fmt.Sprintf("Provider %q must not contain apiKey or authToken in %s. Store credentials in the Albiagent vault via the panel or `albiagent keys set %s`.", id, ProvidersFile, id),
		)
	}
	if _, hasTok := raw["authToken"]; hasTok {
		return ProviderConfigEntry{}, NewError(
			ErrInvalid,
			fmt.Sprintf("Provider %q must not contain apiKey or authToken in %s. Store credentials in the Albiagent vault via the panel or `albiagent keys set %s`.", id, ProvidersFile, id),
		)
	}
	for k := range raw {
		if _, ok := allowedProviderKeys[k]; !ok {
			hint := ""
			if k == "baseUrl" {
				hint = ` (use "baseURL")`
			}
			return ProviderConfigEntry{}, NewError(ErrInvalid, fmt.Sprintf("Unknown field %q for provider %q%s.", k, id, hint))
		}
	}

	builtin := IsBuiltinProviderID(id)
	var out ProviderConfigEntry

	if v, exists := raw["name"]; exists && v != nil {
		name, err := validateText(v, fmt.Sprintf("providers.%s.name", id), 100)
		if err != nil {
			return ProviderConfigEntry{}, err
		}
		if name != "" {
			out.Name = name
		}
	}

	var resolvedAPI types.WireAPI
	if v, exists := raw["api"]; exists && v != nil {
		apiStr, ok := v.(string)
		if !ok {
			return ProviderConfigEntry{}, NewError(ErrInvalid, fmt.Sprintf("providers.%s.api must be one of: anthropic-messages, openai-completions, openai-responses, google-generative-ai.", id))
		}
		if _, ok := validWireAPIs[apiStr]; !ok {
			return ProviderConfigEntry{}, NewError(ErrInvalid, fmt.Sprintf("providers.%s.api must be one of: anthropic-messages, openai-completions, openai-responses, google-generative-ai.", id))
		}
		out.API = types.WireAPI(apiStr)
		resolvedAPI = out.API
	} else if builtin {
		resolvedAPI = builtinDefaults()[id].API
	} else {
		return ProviderConfigEntry{}, NewError(ErrInvalid, fmt.Sprintf("Custom provider %q must set api (anthropic-messages or openai-completions or openai-responses or google-generative-ai).", id))
	}

	if v, exists := raw["baseURL"]; exists && v != nil {
		baseURL, err := validateBaseURL(v, fmt.Sprintf("providers.%s.baseURL", id), resolvedAPI)
		if err != nil {
			return ProviderConfigEntry{}, err
		}
		if baseURL != "" {
			out.BaseURL = baseURL
		}
	}
	if !builtin && out.BaseURL == "" {
		return ProviderConfigEntry{}, NewError(ErrInvalid, fmt.Sprintf("Custom provider %q must set baseURL.", id))
	}

	if v, exists := raw["auth"]; exists && v != nil {
		authStr, ok := v.(string)
		if !ok {
			return ProviderConfigEntry{}, NewError(ErrInvalid, fmt.Sprintf("providers.%s.auth must be one of: api-key, bearer, none.", id))
		}
		if _, ok := validAuthModes[authStr]; !ok {
			return ProviderConfigEntry{}, NewError(ErrInvalid, fmt.Sprintf("providers.%s.auth must be one of: api-key, bearer, none.", id))
		}
		out.Auth = types.ProviderAuthMode(authStr)
	}

	if v, exists := raw["headers"]; exists && v != nil {
		headers, err := validateHeaders(v, fmt.Sprintf("providers.%s.headers", id))
		if err != nil {
			return ProviderConfigEntry{}, err
		}
		out.Headers = headers
	}

	if v, exists := raw["compat"]; exists && v != nil {
		compat, err := validateCompat(v, resolvedAPI, fmt.Sprintf("providers.%s.compat", id))
		if err != nil {
			return ProviderConfigEntry{}, err
		}
		out.Compat = &compat
	}

	if v, exists := raw["defaultModel"]; exists && v != nil {
		model, err := validateText(v, fmt.Sprintf("providers.%s.defaultModel", id), 200)
		if err != nil {
			return ProviderConfigEntry{}, err
		}
		if model != "" {
			out.DefaultModel = model
		}
	}

	if v, exists := raw["models"]; exists && v != nil {
		models, err := validateModels(v, resolvedAPI, fmt.Sprintf("providers.%s.models", id))
		if err != nil {
			return ProviderConfigEntry{}, err
		}
		out.Models = models
	}

	if !builtin && out.DefaultModel == "" && len(out.Models) == 0 {
		return ProviderConfigEntry{}, NewError(ErrInvalid, fmt.Sprintf("Custom provider %q must set defaultModel or a non-empty models list.", id))
	}

	return out, nil
}

func resolveDefinitions(order []string, entries map[string]ProviderConfigEntry) []ResolvedProviderDefinition {
	out := make([]ResolvedProviderDefinition, 0, len(BuiltinProviderIDs)+len(order))
	for _, id := range BuiltinProviderIDs {
		var entryPtr *ProviderConfigEntry
		if e, ok := entries[id]; ok {
			entryPtr = &e
		}
		def, err := resolveOne(id, entryPtr)
		if err == nil {
			out = append(out, def)
		}
	}
	for _, id := range order {
		if IsBuiltinProviderID(id) {
			continue
		}
		e, ok := entries[id]
		if !ok {
			continue
		}
		def, err := resolveOne(id, &e)
		if err == nil {
			out = append(out, def)
		}
	}
	return out
}

func resolveOne(id string, entry *ProviderConfigEntry) (ResolvedProviderDefinition, error) {
	if IsBuiltinProviderID(id) {
		base := builtinDefaults()[id]
		if entry == nil {
			return base, nil
		}
		api := base.API
		if entry.API != "" {
			api = entry.API
		}
		baseCompat := defaultCompatFor(api)
		if api == base.API {
			baseCompat = base.Compat
		}
		compat := baseCompat
		if entry.Compat != nil {
			compat = mergeCompat(baseCompat, *entry.Compat)
		}
		models := []ProviderModelConfig{}
		if entry.Models != nil {
			models = cloneModels(entry.Models)
		}
		name := base.Name
		if entry.Name != "" {
			name = entry.Name
		}
		baseURL := base.BaseURL
		if entry.BaseURL != "" {
			baseURL = entry.BaseURL
		}
		defaultModel := base.DefaultModel
		if entry.DefaultModel != "" {
			defaultModel = entry.DefaultModel
		}
		auth := base.Auth
		if entry.Auth != "" {
			auth = entry.Auth
		}
		return ResolvedProviderDefinition{
			ID:           id,
			Name:         name,
			API:          api,
			BaseURL:      baseURL,
			DefaultModel: defaultModel,
			Auth:         auth,
			Builtin:      true,
			Headers:      types.CloneHeaders(entry.Headers),
			Compat:       compat,
			Models:       models,
		}, nil
	}

	if entry == nil || entry.API == "" || entry.BaseURL == "" {
		return ResolvedProviderDefinition{}, NewError(ErrInvalid, fmt.Sprintf("Custom provider %q is incomplete.", id))
	}
	models := []ProviderModelConfig{}
	if entry.Models != nil {
		models = cloneModels(entry.Models)
	}
	defaultModel := entry.DefaultModel
	if defaultModel == "" && len(models) > 0 {
		defaultModel = models[0].ID
	}
	if defaultModel == "" {
		return ResolvedProviderDefinition{}, NewError(ErrInvalid, fmt.Sprintf("Custom provider %q has no defaultModel.", id))
	}
	name := id
	if entry.Name != "" {
		name = entry.Name
	}
	auth := types.AuthModeAPIKey
	if entry.Auth != "" {
		auth = entry.Auth
	}
	compat := defaultCompatFor(entry.API)
	if entry.Compat != nil {
		compat = mergeCompat(compat, *entry.Compat)
	}
	return ResolvedProviderDefinition{
		ID:           id,
		Name:         name,
		API:          entry.API,
		BaseURL:      entry.BaseURL,
		DefaultModel: defaultModel,
		Auth:         auth,
		Builtin:      false,
		Headers:      types.CloneHeaders(entry.Headers),
		Compat:       compat,
		Models:       models,
	}, nil
}

func validateText(v any, label string, max int) (string, error) {
	s, ok := v.(string)
	if !ok {
		return "", NewError(ErrInvalid, fmt.Sprintf("%s must be a string.", label))
	}
	trimmed := strings.TrimSpace(s)
	if len([]rune(trimmed)) > max || hasControlChars(trimmed) {
		return "", NewError(ErrInvalid, fmt.Sprintf("%s is not valid.", label))
	}
	return trimmed, nil
}

func validateBaseURL(v any, label string, api types.WireAPI) (string, error) {
	trimmed, err := validateText(v, label, 2048)
	if err != nil {
		return "", err
	}
	if trimmed != "" {
		if _, err := ParseBaseURL(trimmed, label, api); err != nil {
			return "", err
		}
	}
	return trimmed, nil
}

func validateHeaders(v any, label string) (types.ProviderHeaders, error) {
	m, ok := v.(map[string]any)
	if !ok || m == nil {
		return nil, NewError(ErrInvalid, fmt.Sprintf("%s must be an object.", label))
	}
	if len(m) > 64 {
		return nil, NewError(ErrInvalid, fmt.Sprintf("%s has too many entries.", label))
	}
	out := make(types.ProviderHeaders, len(m))
	for name, val := range m {
		if name == "" || len(name) > 128 || !headerNamePattern.MatchString(name) {
			return nil, NewError(ErrInvalid, fmt.Sprintf("Invalid header name %q in %s.", name, label))
		}
		if val == nil {
			out[name] = nil
			continue
		}
		if IsCredentialHeader(name) {
			return nil, NewError(ErrInvalid, fmt.Sprintf("Header %q is not allowed in %s: it looks like a credential, and keys belong in the vault.", name, label))
		}
		strVal, ok := val.(string)
		if !ok || len([]rune(strVal)) > 4096 || hasControlChars(strVal) {
			return nil, NewError(ErrInvalid, fmt.Sprintf("Invalid header value for %q in %s.", name, label))
		}
		cp := strVal
		out[name] = &cp
	}
	return out, nil
}

func validateCompat(v any, api types.WireAPI, label string) (ProviderCompat, error) {
	m, ok := v.(map[string]any)
	if !ok || m == nil {
		return ProviderCompat{}, NewError(ErrInvalid, fmt.Sprintf("%s must be an object.", label))
	}
	var out ProviderCompat
	switch api {
	case types.WireAPIAnthropicMessages:
		for k, val := range m {
			switch k {
			case "supportsEagerToolInputStreaming":
				b, ok := val.(bool)
				if !ok {
					return ProviderCompat{}, NewError(ErrInvalid, fmt.Sprintf("%s.%s must be a boolean.", label, k))
				}
				out.SupportsEagerToolInputStreaming = boolPtr(b)
			case "supportsFallbacks":
				b, ok := val.(bool)
				if !ok {
					return ProviderCompat{}, NewError(ErrInvalid, fmt.Sprintf("%s.%s must be a boolean.", label, k))
				}
				out.SupportsFallbacks = boolPtr(b)
			case "thinkingMode":
				s, ok := val.(string)
				if !ok || (s != "adaptive" && s != "none") {
					return ProviderCompat{}, NewError(ErrInvalid, fmt.Sprintf(`%s.thinkingMode must be "adaptive" or "none".`, label))
				}
				out.ThinkingMode = s
			default:
				return ProviderCompat{}, NewError(ErrInvalid, fmt.Sprintf("Unknown Anthropic compat field %q in %s.", k, label))
			}
		}
	case types.WireAPIOpenAIResponses:
		for k, val := range m {
			switch k {
			case "reasoningEffort":
				s, ok := val.(string)
				if !ok || (s != "none" && s != "minimal" && s != "low" && s != "medium" && s != "high" && s != "xhigh") {
					return ProviderCompat{}, NewError(ErrInvalid, fmt.Sprintf("%s.reasoningEffort must be one of: none, minimal, low, medium, high, xhigh.", label))
				}
				out.ReasoningEffort = s
			case "reasoningSummary":
				s, ok := val.(string)
				if !ok || (s != "auto" && s != "concise" && s != "detailed") {
					return ProviderCompat{}, NewError(ErrInvalid, fmt.Sprintf(`%s.reasoningSummary must be "auto", "concise", or "detailed".`, label))
				}
				out.ReasoningSummary = s
			case "store":
				b, ok := val.(bool)
				if !ok {
					return ProviderCompat{}, NewError(ErrInvalid, fmt.Sprintf("%s.%s must be a boolean.", label, k))
				}
				out.Store = boolPtr(b)
			case "includeEncryptedReasoning":
				b, ok := val.(bool)
				if !ok {
					return ProviderCompat{}, NewError(ErrInvalid, fmt.Sprintf("%s.%s must be a boolean.", label, k))
				}
				out.IncludeEncryptedReasoning = boolPtr(b)
			default:
				return ProviderCompat{}, NewError(ErrInvalid, fmt.Sprintf("Unknown OpenAI Responses compat field %q in %s.", k, label))
			}
		}
	case types.WireAPIGoogleGenerativeAI:
		for k, val := range m {
			switch k {
			case "schemaField":
				s, ok := val.(string)
				if !ok || (s != "parametersJsonSchema" && s != "parameters") {
					return ProviderCompat{}, NewError(ErrInvalid, fmt.Sprintf(`%s.schemaField must be "parametersJsonSchema" or "parameters".`, label))
				}
				out.SchemaField = s
			case "includeThoughts":
				b, ok := val.(bool)
				if !ok {
					return ProviderCompat{}, NewError(ErrInvalid, fmt.Sprintf("%s.includeThoughts must be a boolean.", label))
				}
				out.IncludeThoughts = boolPtr(b)
			case "thinkingBudget":
				n, ok := asBoundedInt(val, 0, 1_000_000)
				if !ok {
					return ProviderCompat{}, NewError(ErrInvalid, fmt.Sprintf("%s.thinkingBudget must be a non-negative integer.", label))
				}
				out.ThinkingBudget = &n
			case "thinkingLevel":
				s, ok := val.(string)
				if !ok || (s != "minimal" && s != "low" && s != "medium" && s != "high") {
					return ProviderCompat{}, NewError(ErrInvalid, fmt.Sprintf("%s.thinkingLevel must be one of: minimal, low, medium, high.", label))
				}
				out.ThinkingLevel = s
			default:
				return ProviderCompat{}, NewError(ErrInvalid, fmt.Sprintf("Unknown Google compat field %q in %s.", k, label))
			}
		}
	default:
		for k, val := range m {
			switch k {
			case "maxTokensField":
				s, ok := val.(string)
				if !ok || (s != "max_completion_tokens" && s != "max_tokens") {
					return ProviderCompat{}, NewError(ErrInvalid, fmt.Sprintf(`%s.maxTokensField must be "max_completion_tokens" or "max_tokens".`, label))
				}
				out.MaxTokensField = s
			case "supportsUsageInStreaming":
				b, ok := val.(bool)
				if !ok {
					return ProviderCompat{}, NewError(ErrInvalid, fmt.Sprintf("%s.%s must be a boolean.", label, k))
				}
				out.SupportsUsageInStreaming = boolPtr(b)
			case "supportsDeveloperRole":
				b, ok := val.(bool)
				if !ok {
					return ProviderCompat{}, NewError(ErrInvalid, fmt.Sprintf("%s.%s must be a boolean.", label, k))
				}
				out.SupportsDeveloperRole = boolPtr(b)
			case "requiresNonNullAssistantContent":
				b, ok := val.(bool)
				if !ok {
					return ProviderCompat{}, NewError(ErrInvalid, fmt.Sprintf("%s.%s must be a boolean.", label, k))
				}
				out.RequiresNonNullAssistantContent = boolPtr(b)
			default:
				return ProviderCompat{}, NewError(ErrInvalid, fmt.Sprintf("Unknown OpenAI compat field %q in %s.", k, label))
			}
		}
	}
	return out, nil
}

func validateModels(v any, api types.WireAPI, label string) ([]ProviderModelConfig, error) {
	arr, ok := v.([]any)
	if !ok {
		return nil, NewError(ErrInvalid, fmt.Sprintf("%s must be an array.", label))
	}
	if len(arr) > 200 {
		return nil, NewError(ErrInvalid, fmt.Sprintf("%s has too many entries.", label))
	}
	seen := make(map[string]struct{}, len(arr))
	out := make([]ProviderModelConfig, 0, len(arr))
	for i, itemAny := range arr {
		itemLabel := fmt.Sprintf("%s[%d]", label, i)
		item, ok := itemAny.(map[string]any)
		if !ok || item == nil {
			return nil, NewError(ErrInvalid, fmt.Sprintf("%s must be an object.", itemLabel))
		}
		for k := range item {
			if _, ok := allowedModelKeys[k]; !ok {
				return nil, NewError(ErrInvalid, fmt.Sprintf("Unknown field %q in %s.", k, itemLabel))
			}
		}
		id, err := validateText(item["id"], itemLabel+".id", 200)
		if err != nil {
			return nil, err
		}
		if id == "" {
			return nil, NewError(ErrInvalid, fmt.Sprintf("%s.id must be a non-empty string.", itemLabel))
		}
		if _, dup := seen[id]; dup {
			return nil, NewError(ErrInvalid, fmt.Sprintf("Duplicate model id %q in %s.", id, label))
		}
		seen[id] = struct{}{}

		clean := ProviderModelConfig{ID: id}
		if nameVal, exists := item["name"]; exists && nameVal != nil {
			name, err := validateText(nameVal, itemLabel+".name", 100)
			if err != nil {
				return nil, err
			}
			if name != "" {
				clean.Name = name
			}
		}
		if mtVal, exists := item["maxTokens"]; exists && mtVal != nil {
			mt, ok := asBoundedInt(mtVal, 1, 1_000_000)
			if !ok {
				return nil, NewError(ErrInvalid, fmt.Sprintf("%s.maxTokens must be a positive integer.", itemLabel))
			}
			clean.MaxTokens = &mt
		}
		if cwVal, exists := item["contextWindow"]; exists && cwVal != nil {
			cw, ok := asBoundedInt(cwVal, 1, 10_000_000)
			if !ok {
				return nil, NewError(ErrInvalid, fmt.Sprintf("%s.contextWindow must be a positive integer.", itemLabel))
			}
			clean.ContextWindow = &cw
		}
		if hdrVal, exists := item["headers"]; exists && hdrVal != nil {
			h, err := validateHeaders(hdrVal, itemLabel+".headers")
			if err != nil {
				return nil, err
			}
			clean.Headers = h
		}
		if cmpVal, exists := item["compat"]; exists && cmpVal != nil {
			c, err := validateCompat(cmpVal, api, itemLabel+".compat")
			if err != nil {
				return nil, err
			}
			clean.Compat = &c
		}
		out = append(out, clean)
	}
	return out, nil
}

func asBoundedInt(v any, minVal, maxVal int) (int, bool) {
	switch x := v.(type) {
	case json.Number:
		i, ok := asStrictInt(x)
		if !ok || i < minVal || i > maxVal {
			return 0, false
		}
		return i, true
	case float64:
		i := int(x)
		if float64(i) != x || i < minVal || i > maxVal {
			return 0, false
		}
		return i, true
	case int:
		if x < minVal || x > maxVal {
			return 0, false
		}
		return x, true
	default:
		return 0, false
	}
}

func equalEntryMaps(orderA []string, a map[string]ProviderConfigEntry, orderB []string, b map[string]ProviderConfigEntry) bool {
	if !slices.Equal(orderA, orderB) || len(a) != len(b) {
		return false
	}
	ab, errA := encodeProvidersFile(orderA, a)
	bb, errB := encodeProvidersFile(orderB, b)
	return errA == nil && errB == nil && bytes.Equal(ab, bb)
}

func equalStringSets(a, b map[string]struct{}) bool {
	if len(a) != len(b) {
		return false
	}
	for k := range a {
		if _, ok := b[k]; !ok {
			return false
		}
	}
	return true
}
