package core

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"

	"github.com/mzyas/albiagent/runtime/internal/types"
)

const (
	redactMask   = "••••"
	minRedactLen = 8
)

// RedactSecrets replaces any secret value (>= 8 chars) occurring in text with a fixed mask.
func RedactSecrets(text string, secrets []string) string {
	if text == "" || len(secrets) == 0 {
		return text
	}
	seen := make(map[string]struct{}, len(secrets))
	targets := make([]string, 0, len(secrets))
	for _, s := range secrets {
		if len([]rune(s)) < minRedactLen {
			continue
		}
		if _, dup := seen[s]; dup {
			continue
		}
		seen[s] = struct{}{}
		targets = append(targets, s)
	}
	sort.Slice(targets, func(i, j int) bool {
		return len(targets[i]) > len(targets[j])
	})
	out := text
	for _, sec := range targets {
		if strings.Contains(out, sec) {
			out = strings.ReplaceAll(out, sec, redactMask)
		}
	}
	return out
}

// SecretTracker safely tracks non-empty secret values accessed by a tool invocation across concurrent reads.
type SecretTracker struct {
	mu     sync.Mutex
	values map[string]struct{}
}

func newSecretTracker() *SecretTracker {
	return &SecretTracker{values: make(map[string]struct{})}
}

func (t *SecretTracker) Record(val string) {
	if val == "" {
		return
	}
	t.mu.Lock()
	t.values[val] = struct{}{}
	t.mu.Unlock()
}

func (t *SecretTracker) Snapshot() []string {
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(t.values) == 0 {
		return nil
	}
	out := make([]string, 0, len(t.values))
	for v := range t.values {
		out = append(out, v)
	}
	return out
}

func (t *SecretTracker) Clear() {
	t.mu.Lock()
	t.values = nil
	t.mu.Unlock()
}

// TrackScopedSecrets wraps inner so every non-empty secret read is recorded into tracker.
func TrackScopedSecrets(inner types.ScopedSecretResolver, tracker *SecretTracker) types.ScopedSecretResolver {
	return &trackedScopedResolver{inner: inner, tracker: tracker}
}

type trackedScopedResolver struct {
	inner   types.ScopedSecretResolver
	tracker *SecretTracker
}

func (t *trackedScopedResolver) Scope() string { return t.inner.Scope() }

func (t *trackedScopedResolver) Get(ctx context.Context, name string) (string, bool, error) {
	val, ok, err := t.inner.Get(ctx, name)
	if ok && val != "" {
		t.tracker.Record(val)
	}
	return val, ok, err
}

func (t *trackedScopedResolver) Require(ctx context.Context, name string) (string, error) {
	val, err := t.inner.Require(ctx, name)
	if err == nil && val != "" {
		t.tracker.Record(val)
	}
	return val, err
}

func (t *trackedScopedResolver) Keys(ctx context.Context) ([]string, error) {
	return t.inner.Keys(ctx)
}

// MemorySecretResolver is a defensive-copied in-memory SecretResolver for tests and embedded hosts.
type MemorySecretResolver struct {
	store map[string]map[string]string
}

// CreateMemorySecretResolver constructs a defensive-copied MemorySecretResolver.
func CreateMemorySecretResolver(entries map[string]map[string]string) *MemorySecretResolver {
	store := make(map[string]map[string]string)
	for scope, bag := range entries {
		clean := make(map[string]string)
		for name, val := range bag {
			if val != "" {
				clean[name] = val
			}
		}
		if len(clean) > 0 {
			store[scope] = clean
		}
	}
	return &MemorySecretResolver{store: store}
}

func (m *MemorySecretResolver) Get(_ context.Context, scope, name string) (string, bool, error) {
	bag, ok := m.store[scope]
	if !ok {
		return "", false, nil
	}
	val, ok := bag[name]
	return val, ok, nil
}

func (m *MemorySecretResolver) Keys(_ context.Context, scope string) ([]string, error) {
	bag := m.store[scope]
	out := make([]string, 0, len(bag))
	for k := range bag {
		out = append(out, k)
	}
	sort.Strings(out)
	return out, nil
}

func (m *MemorySecretResolver) ForScope(scope string) (types.ScopedSecretResolver, error) {
	return &memoryScopedResolver{parent: m, scope: scope}, nil
}

type memoryScopedResolver struct {
	parent *MemorySecretResolver
	scope  string
}

func (s *memoryScopedResolver) Scope() string { return s.scope }

func (s *memoryScopedResolver) Get(ctx context.Context, name string) (string, bool, error) {
	return s.parent.Get(ctx, s.scope, name)
}

func (s *memoryScopedResolver) Require(ctx context.Context, name string) (string, error) {
	val, ok, err := s.parent.Get(ctx, s.scope, name)
	if err != nil {
		return "", err
	}
	if !ok {
		return "", fmt.Errorf("Missing secret %q in scope %q.", name, s.scope)
	}
	return val, nil
}

func (s *memoryScopedResolver) Keys(ctx context.Context) ([]string, error) {
	return s.parent.Keys(ctx, s.scope)
}
