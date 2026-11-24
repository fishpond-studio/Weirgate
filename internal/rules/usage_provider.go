package rules

import (
	"fmt"
	"sync"
	"time"
)

// NoopUsageProvider implements UsageProvider by always reporting no snapshot,
// causing usage_percent rules to fail-open safely.
type NoopUsageProvider struct{}

func (NoopUsageProvider) ChannelUsage(int64, string, string, string, string, string, time.Time) (int64, time.Time, bool) {
	return 0, time.Time{}, false
}

// MemoryUsageProvider provides an in-memory usage snapshot store, suitable
// for testing and standalone operation.
type MemoryUsageProvider struct {
	mu    sync.RWMutex
	items map[string]usageEntry
}

type usageEntry struct {
	used      int64
	updatedAt time.Time
}

// NewMemoryUsageProvider builds an empty MemoryUsageProvider.
func NewMemoryUsageProvider() *MemoryUsageProvider {
	return &MemoryUsageProvider{
		items: make(map[string]usageEntry),
	}
}

// SetUsage updates the recorded usage for a specific channel snapshot dimension.
func (m *MemoryUsageProvider) SetUsage(channelID int64, model, basis, period, metric, timezone string, used int64, updatedAt time.Time) {
	if basis != "channel_model" {
		model = ""
	}
	key := makeUsageKey(channelID, model, basis, period, metric, timezone)
	m.mu.Lock()
	defer m.mu.Unlock()
	m.items[key] = usageEntry{used: used, updatedAt: updatedAt}
}

// ChannelUsage implements UsageProvider.
func (m *MemoryUsageProvider) ChannelUsage(channelID int64, model, basis, period, metric, timezone string, _ time.Time) (int64, time.Time, bool) {
	if basis != "channel_model" {
		model = ""
	}
	key := makeUsageKey(channelID, model, basis, period, metric, timezone)
	m.mu.RLock()
	defer m.mu.RUnlock()
	entry, ok := m.items[key]
	if !ok {
		return 0, time.Time{}, false
	}
	return entry.used, entry.updatedAt, true
}

func makeUsageKey(channelID int64, model, basis, period, metric, timezone string) string {
	return fmt.Sprintf("%d|%s|%s|%s|%s|%s", channelID, model, basis, period, metric, timezone)
}
