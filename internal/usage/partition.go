package usage

import (
	"context"
	"log/slog"
	"time"
)

// PartitionManager keeps monthly usage_logs partitions ahead of the write
// frontier and drops partitions older than the retention window.
type PartitionManager struct {
	store      PartitionStore
	retainDays func() int
	logger     *slog.Logger
	now        func() time.Time
}

// NewPartitionManager builds a PartitionManager.
func NewPartitionManager(store PartitionStore, retainDays func() int, logger *slog.Logger, now func() time.Time) *PartitionManager {
	if logger == nil {
		logger = slog.Default()
	}
	if now == nil {
		now = time.Now
	}
	if retainDays == nil {
		retainDays = func() int { return 90 }
	}
	return &PartitionManager{store: store, retainDays: retainDays, logger: logger, now: now}
}

// Ensure creates the current month plus the next two months, idempotently.
func (m *PartitionManager) Ensure(ctx context.Context) {
	if err := m.store.EnsureUsagePartitions(ctx, m.now().UTC(), 3); err != nil {
		m.logger.Error("ensure usage partitions failed", "err", err)
	}
}

// Cleanup drops whole-month partitions entirely older than the retention
// window. DROP is irreversible; only complete months are removed.
func (m *PartitionManager) Cleanup(ctx context.Context) {
	days := m.retainDays()
	if days < 7 {
		days = 90
	}
	cutoff := m.now().UTC().AddDate(0, 0, -days)
	dropped, err := m.store.DropUsagePartitionsBefore(ctx, cutoff)
	if err != nil {
		m.logger.Error("drop old usage partitions failed", "err", err)
		return
	}
	for _, name := range dropped {
		m.logger.Info("dropped old usage partition", "partition", name, "retain_days", days)
	}
	// Rows that fell into the DEFAULT partition are invisible to whole-month
	// drops; expire them by row so retain_days applies there too.
	deleted, err := m.store.DeleteExpiredDefaultUsageLogs(ctx, cutoff)
	if err != nil {
		m.logger.Error("delete expired default-partition usage logs failed", "err", err)
		return
	}
	if deleted > 0 {
		m.logger.Info("deleted expired usage logs from default partition", "count", deleted, "retain_days", days)
	}
	// usage_hourly is not partitioned, so it needs its own retention pass. It
	// uses the same cutoff as usage_logs on purpose: UsageHourlyGapStart
	// re-aggregates any hour present in usage_logs but missing from
	// usage_hourly, so pruning a bucket while its rows still exist would look
	// like a gap and trigger needless re-aggregation.
	hourly, err := m.store.DeleteExpiredUsageHourly(ctx, cutoff)
	if err != nil {
		m.logger.Error("delete expired usage_hourly failed", "err", err)
		return
	}
	if hourly > 0 {
		m.logger.Info("deleted expired usage_hourly buckets", "count", hourly, "retain_days", days)
	}
}

// Run ensures partitions at startup and daily, cleaning up after each pass.
func (m *PartitionManager) Run(ctx context.Context) {
	m.Ensure(ctx)
	m.Cleanup(ctx)
	ticker := time.NewTicker(24 * time.Hour)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			m.Ensure(ctx)
			m.Cleanup(ctx)
		}
	}
}
