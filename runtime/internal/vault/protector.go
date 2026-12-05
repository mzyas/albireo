package vault

import (
	"context"
	"errors"
	"sync"

	"github.com/mzyas/albiagent/runtime/internal/fsutil"
)

const (
	serviceName  = "com.albiagent.vault"
	accountName  = "master-key"
	dpapiEntropy = "albiagent-vault-v1"
)

// KeyProtector holds the vault's 256-bit master key in an OS credential store.
type KeyProtector interface {
	Label() string
	Available(ctx context.Context) bool
	Save(ctx context.Context, masterKey []byte) error
	// Load returns the stored key, or (nil, nil) when nothing is stored.
	Load(ctx context.Context) ([]byte, error)
	Clear(ctx context.Context) error
}

// MemoryKeyProtector is an in-memory KeyProtector for tests.
type MemoryKeyProtector struct {
	isAvailable bool
	mu          sync.Mutex
	stored      []byte
}

// NewMemoryKeyProtector constructs an in-memory KeyProtector.
func NewMemoryKeyProtector(available bool) *MemoryKeyProtector {
	return &MemoryKeyProtector{isAvailable: available}
}

func (m *MemoryKeyProtector) Label() string { return "memory" }

func (m *MemoryKeyProtector) Available(context.Context) bool {
	return m.isAvailable
}

func (m *MemoryKeyProtector) Save(_ context.Context, masterKey []byte) error {
	if !m.isAvailable {
		return errors.New("unavailable")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	fsutil.ZeroBytes(m.stored)
	cp := make([]byte, len(masterKey))
	copy(cp, masterKey)
	m.stored = cp
	return nil
}

func (m *MemoryKeyProtector) Load(context.Context) ([]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.stored == nil {
		return nil, nil
	}
	cp := make([]byte, len(m.stored))
	copy(cp, m.stored)
	return cp, nil
}

func (m *MemoryKeyProtector) Clear(context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	fsutil.ZeroBytes(m.stored)
	m.stored = nil
	return nil
}
