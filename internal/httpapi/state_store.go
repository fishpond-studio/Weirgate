package httpapi

import (
	"context"
	"sync"
	"time"
)

// MemoryStateStore is an in-process LoginState store for tests and for
// single-process deployments without Redis.
type MemoryStateStore struct {
	mu    sync.Mutex
	items map[string]memoryState
	now   func() time.Time
}

type memoryState struct {
	state LoginState
	until time.Time
}

// NewMemoryStateStore builds an empty store.
func NewMemoryStateStore() *MemoryStateStore {
	return &MemoryStateStore{items: make(map[string]memoryState), now: time.Now}
}

// Put stores a state with a TTL.
func (m *MemoryStateStore) Put(_ context.Context, key string, st *LoginState, ttl time.Duration) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.items[key] = memoryState{state: *st, until: m.now().Add(ttl)}
	return nil
}

// Take atomically removes and returns a state, or nil when missing/expired.
func (m *MemoryStateStore) Take(_ context.Context, key string) (*LoginState, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	item, ok := m.items[key]
	delete(m.items, key)
	if !ok || m.now().After(item.until) {
		return nil, nil
	}
	return &item.state, nil
}
