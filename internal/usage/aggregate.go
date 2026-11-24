package usage

import (
	"context"
	"log/slog"
	"time"
)

// AggregateMetrics counts pre-aggregation runs by status.
type AggregateMetrics interface {
	UsageAggregated(status string)
}

// Aggregator rolls usage_logs into usage_hourly every minute, looking back two
// whole hours so late-arriving records are corrected by the overwrite upsert.
// pendingFrom remembers the oldest unaggregated hour after a failure so an
// outage longer than the lookback cannot leave permanent holes.
type Aggregator struct {
	store       QueryStore
	logger      *slog.Logger
	metrics     AggregateMetrics
	now         func() time.Time
	pendingFrom time.Time
}

// NewAggregator builds an Aggregator.
func NewAggregator(store QueryStore, logger *slog.Logger, metrics AggregateMetrics, now func() time.Time) *Aggregator {
	if logger == nil {
		logger = slog.Default()
	}
	if now == nil {
		now = time.Now
	}
	return &Aggregator{store: store, logger: logger, metrics: metrics, now: now}
}

// Run aggregates once immediately, then every minute until ctx is canceled.
// At startup it first detects hourly buckets left missing or stale by an
// aggregation outage that spanned a restart, since the in-memory failure
// watermark does not survive one.
func (a *Aggregator) Run(ctx context.Context) {
	a.catchUp(ctx)
	a.AggregateOnce(ctx)
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			a.AggregateOnce(ctx)
		}
	}
}

func (a *Aggregator) catchUp(ctx context.Context) {
	currentHour := a.now().UTC().Truncate(time.Hour)
	gap, found, err := a.store.UsageHourlyGapStart(ctx, currentHour)
	if err != nil {
		a.logger.Error("usage hourly gap detection failed", "err", err)
		return
	}
	if found {
		a.pendingFrom = gap
		a.logger.Info("usage hourly catch-up scheduled", "from", gap)
	}
}

// AggregateOnce re-aggregates the previous two complete hours, extending the
// window back to the oldest failed hour so a long outage heals in one run
// once the store recovers.
func (a *Aggregator) AggregateOnce(ctx context.Context) {
	currentHour := a.now().UTC().Truncate(time.Hour)
	from := currentHour.Add(-2 * time.Hour)
	if !a.pendingFrom.IsZero() && a.pendingFrom.Before(from) {
		from = a.pendingFrom
	}
	if err := a.aggregate(ctx, from, currentHour); err != nil {
		a.pendingFrom = from
		a.logger.Error("usage hourly aggregation failed", "err", err, "from", from, "to", currentHour)
		return
	}
	a.pendingFrom = time.Time{}
}

// AggregateRange re-aggregates every whole hour touched by [from, to], used to
// backfill buckets for records recovered from fallback files whose CreatedAt
// lies outside the rolling two-hour window. The upsert is idempotent. The
// error is returned so recovery can keep the fallback file for a later retry
// instead of deleting it with buckets still missing.
func (a *Aggregator) AggregateRange(ctx context.Context, from, to time.Time) error {
	start := from.UTC().Truncate(time.Hour)
	end := to.UTC().Truncate(time.Hour).Add(time.Hour)
	return a.aggregate(ctx, start, end)
}

func (a *Aggregator) aggregate(ctx context.Context, from, to time.Time) error {
	if err := a.store.AggregateUsageHourly(ctx, from, to); err != nil {
		if a.metrics != nil {
			a.metrics.UsageAggregated("error")
		}
		return err
	}
	if a.metrics != nil {
		a.metrics.UsageAggregated("ok")
	}
	return nil
}
