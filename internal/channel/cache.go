package channel

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"
)

// Store is the persistence surface the cache needs.
type Store interface {
	// ListChannels returns every channel, including disabled ones.
	ListChannels(ctx context.Context) ([]*Channel, error)
	// ListChannelKeys returns stored keys grouped by channel ID, in pool order.
	ListChannelKeys(ctx context.Context) (map[int64][]KeyRecord, error)
	// ListEnabledAbilities returns channel ID -> enabled public model names.
	ListEnabledAbilities(ctx context.Context) (map[int64][]string, error)
	// ListEnabledRules returns enabled rules grouped by channel ID.
	ListEnabledRules(ctx context.Context) (map[int64][]Rule, error)
	// ReapExpiredKeys re-enables auto-disabled keys whose cooldown has elapsed
	// and reports how many it restored.
	ReapExpiredKeys(ctx context.Context) (int64, error)
}

// Decrypter decrypts a stored channel key.
type Decrypter interface {
	Decrypt(data []byte) (string, error)
}

// Manager owns the cache snapshot and its rebuild loop.
type Manager struct {
	store   Store
	cipher  Decrypter
	logger  *slog.Logger
	current atomic.Pointer[Cache]
	trigger chan struct{}
	now     func() time.Time

	mu      sync.Mutex
	lastErr error
}

// NewManager builds a Manager with an empty cache.
func NewManager(store Store, cipher Decrypter, logger *slog.Logger) *Manager {
	m := &Manager{
		store:   store,
		cipher:  cipher,
		logger:  logger,
		trigger: make(chan struct{}, 1),
		now:     time.Now,
	}
	m.current.Store(&Cache{byModel: map[string][]*Channel{}, byID: map[int64]*Channel{}, builtAt: time.Time{}})
	return m
}

// Get returns the current snapshot. It never returns nil.
func (m *Manager) Get() *Cache { return m.current.Load() }

// Age reports how long ago the snapshot was built.
func (m *Manager) Age() time.Duration {
	built := m.Get().BuiltAt()
	if built.IsZero() {
		return time.Duration(1<<63 - 1)
	}
	return m.now().Sub(built)
}

// Rebuild loads routing data and swaps the snapshot atomically.
func (m *Manager) Rebuild(ctx context.Context) error {
	// Cooldown expiry is settled in the database so the snapshot, the panel and
	// the audit trail all agree on which keys are back in rotation. It is
	// best-effort maintenance: a failure here must not stop routing data from
	// refreshing, or a channel edit would not take effect until the write
	// succeeds.
	if reaped, err := m.store.ReapExpiredKeys(ctx); err != nil {
		m.logger.Error("channel key cooldown reap failed", "err", err)
	} else if reaped > 0 {
		m.logger.Info("channel keys returned to rotation after cooldown", "count", reaped)
	}

	channels, err := m.store.ListChannels(ctx)
	if err != nil {
		return m.fail(err)
	}

	storedKeys, err := m.store.ListChannelKeys(ctx)
	if err != nil {
		return m.fail(err)
	}

	abilities, err := m.store.ListEnabledAbilities(ctx)
	if err != nil {
		return m.fail(err)
	}

	rules, err := m.store.ListEnabledRules(ctx)
	if err != nil {
		return m.fail(err)
	}

	// Only channels that are enabled and hold at least one decryptable key can
	// be routed to.
	routable := make([]*Channel, 0, len(channels))
	for _, ch := range channels {
		if ch.Status != StatusEnabled {
			continue
		}
		if !m.decryptKeys(ch, storedKeys[ch.ID]) {
			continue
		}
		if len(ch.ProxyURLEnc) > 0 {
			proxyURL, err := m.cipher.Decrypt(ch.ProxyURLEnc)
			if err != nil {
				m.logger.Error("decrypt channel proxy failed", "channel_id", ch.ID, "err", err)
				continue
			}
			ch.ProxyURL = proxyURL
		}
		ch.Rules = rules[ch.ID]
		routable = append(routable, ch)
	}

	m.current.Store(Build(routable, abilities, m.now()))

	// The routing cache silently serving only the first 50 channels went
	// unnoticed for months because nothing reported what it had loaded.
	// Log the counts so a future truncation or mass drop is visible.
	m.logger.Info("routing cache loaded",
		"channels", len(channels), "routable", len(routable))

	m.mu.Lock()
	m.lastErr = nil
	m.mu.Unlock()
	return nil
}

// decryptKeys fills in the plaintext secrets of ch.Keys and reports whether any
// key survived.
//
// A key that fails to decrypt is dropped rather than taking the whole channel
// down: the remaining keys still serve traffic, and the panel keeps showing the
// broken one so an admin can replace it.
func (m *Manager) decryptKeys(ch *Channel, stored []KeyRecord) bool {
	byID := make(map[int64][]byte, len(stored))
	for _, k := range stored {
		byID[k.ID] = k.KeyEncrypted
	}

	kept := ch.Keys[:0]
	for _, k := range ch.Keys {
		enc, ok := byID[k.ID]
		if !ok {
			m.logger.Error("channel key vanished from the store", "channel_id", ch.ID, "key_id", k.ID)
			continue
		}
		secret, err := m.cipher.Decrypt(enc)
		if err != nil {
			m.logger.Error("decrypt channel key failed", "channel_id", ch.ID, "key_id", k.ID, "err", err)
			continue
		}
		k.Secret = secret
		kept = append(kept, k)
	}
	ch.Keys = kept
	return len(kept) > 0
}

// LastError returns the error from the most recent failed rebuild, if any.
func (m *Manager) LastError() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.lastErr
}

func (m *Manager) fail(err error) error {
	m.mu.Lock()
	m.lastErr = err
	m.mu.Unlock()
	m.logger.Error("channel cache rebuild failed, keeping previous", "err", err)
	return err
}

// NotifyChange asks the rebuild loop to refresh immediately.
//
// Concurrent notifications collapse into one pending rebuild.
func (m *Manager) NotifyChange() {
	select {
	case m.trigger <- struct{}{}:
	default:
	}
}

// Run rebuilds periodically and on demand until ctx is canceled.
func (m *Manager) Run(ctx context.Context, interval time.Duration) {
	if err := m.Rebuild(ctx); err != nil {
		// A failed initial rebuild leaves an empty cache; requests will
		// report model_not_found until a later rebuild succeeds.
		m.logger.Error("initial channel cache rebuild failed", "err", err)
	}

	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			_ = m.Rebuild(ctx)
		case <-m.trigger:
			_ = m.Rebuild(ctx)
		}
	}
}

// ErrNoStore is returned when the manager has no store configured.
var ErrNoStore = errors.New("channel store is nil")
