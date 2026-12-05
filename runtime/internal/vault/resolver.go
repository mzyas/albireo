package vault

import (
	"context"
	"fmt"
	"sort"

	"github.com/mzyas/albiagent/runtime/internal/types"
)

// VaultSecretResolver provides scoped access to decrypted service secrets (never LLM keys or env vars).
type VaultSecretResolver struct {
	vault         *VaultStore
	allowedScopes map[string]struct{}
}

// NewSecretResolver creates a scoped secret resolver backed by vault.
func NewSecretResolver(vault *VaultStore, allowedScopes ...string) (*VaultSecretResolver, error) {
	var allowed map[string]struct{}
	if len(allowedScopes) > 0 {
		allowed = make(map[string]struct{}, len(allowedScopes))
		for _, scope := range allowedScopes {
			if !IsValidServiceScope(scope) {
				return nil, NewError(ErrInvalid, fmt.Sprintf("Invalid service scope %q.", scope))
			}
			allowed[scope] = struct{}{}
		}
	}
	return &VaultSecretResolver{vault: vault, allowedScopes: allowed}, nil
}

func (r *VaultSecretResolver) assertPermittedScope(scope string) error {
	if !IsValidServiceScope(scope) {
		return NewError(ErrInvalid, fmt.Sprintf("Invalid service scope %q.", scope))
	}
	if r.allowedScopes != nil {
		if _, ok := r.allowedScopes[scope]; !ok {
			return NewError(ErrInvalid, fmt.Sprintf("Secret scope %q is not permitted.", scope))
		}
	}
	return nil
}

func (r *VaultSecretResolver) ForScope(scope string) (types.ScopedSecretResolver, error) {
	if err := r.assertPermittedScope(scope); err != nil {
		return nil, err
	}
	return &scopedVaultResolver{parent: r, scope: scope}, nil
}

func (r *VaultSecretResolver) Get(_ context.Context, scope, name string) (string, bool, error) {
	if err := r.assertPermittedScope(scope); err != nil {
		return "", false, err
	}
	if !IsValidServiceSecretName(name) {
		return "", false, NewError(ErrInvalid, fmt.Sprintf("Invalid secret name %q.", name))
	}
	if errMsg := r.vault.Error(); errMsg != "" {
		return "", false, NewError(ErrUnavailable, fmt.Sprintf("The Albiagent vault could not be opened: %s", errMsg))
	}
	switch r.vault.State() {
	case StateLocked:
		return "", false, NewError(ErrLocked, "The Albiagent vault is locked; unlock it to access service secrets.")
	case StateUninitialized:
		return "", false, nil
	}
	sec, err := r.vault.Read()
	if err != nil {
		return "", false, err
	}
	val, ok := sec.Services[scope][name]
	return val, ok, nil
}

func (r *VaultSecretResolver) Keys(_ context.Context, scope string) ([]string, error) {
	if err := r.assertPermittedScope(scope); err != nil {
		return nil, err
	}
	if errMsg := r.vault.Error(); errMsg != "" {
		return nil, NewError(ErrUnavailable, fmt.Sprintf("The Albiagent vault could not be opened: %s", errMsg))
	}
	switch r.vault.State() {
	case StateLocked:
		return nil, NewError(ErrLocked, "The Albiagent vault is locked; unlock it to access service secrets.")
	case StateUninitialized:
		return []string{}, nil
	}
	sec, err := r.vault.Read()
	if err != nil {
		return nil, err
	}
	bag := sec.Services[scope]
	out := make([]string, 0, len(bag))
	for k := range bag {
		out = append(out, k)
	}
	sort.Strings(out)
	return out, nil
}

type scopedVaultResolver struct {
	parent *VaultSecretResolver
	scope  string
}

func (s *scopedVaultResolver) Scope() string { return s.scope }

func (s *scopedVaultResolver) Get(ctx context.Context, name string) (string, bool, error) {
	return s.parent.Get(ctx, s.scope, name)
}

func (s *scopedVaultResolver) Require(ctx context.Context, name string) (string, error) {
	val, ok, err := s.parent.Get(ctx, s.scope, name)
	if err != nil {
		return "", err
	}
	if !ok {
		return "", NewError(ErrInvalid, fmt.Sprintf("Secret %q is not configured for scope %q.", name, s.scope))
	}
	return val, nil
}

func (s *scopedVaultResolver) Keys(ctx context.Context) ([]string, error) {
	return s.parent.Keys(ctx, s.scope)
}
