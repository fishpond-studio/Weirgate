package usage

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/fishpond-studio/Weirgate/internal/channel"
)

// SnapshotMetrics exposes the snapshot age gauge.
type SnapshotMetrics interface {
	SetUsageSnapshotAge(seconds float64)
}

// usagePercentRule is the subset of the usage_percent config the snapshot
// builder needs to know which dimensions to aggregate.
type usagePercentRule struct {
	Basis    string `json:"basis"`
	Period   string `json:"period"`
	Metric   string `json:"metric"`
	Timezone string `json:"timezone"`
}

// snapshotDimension is one distinct (basis, period, metric, timezone) tuple
// across all enabled usage_percent rules.
type snapshotDimension struct {
	basis    string
	period   string
	metric   string
	timezone string
}

type snapshotItem struct {
	used      int64
	updatedAt time.Time
}

// snapshot is an immutable map replaced wholesale on refresh. builtAt is the
// last successful refresh time; an empty refresh (no rules configured) still
// counts as success so rules for newly added dimensions fail open on a fresh
// snapshot instead of a stale one.
type snapshot struct {
	items   map[string]snapshotItem
	builtAt time.Time
}

// Provider implements rules.UsageProvider from a periodically refreshed
// in-memory snapshot, so admission never issues a per-request SQL query.
type Provider struct {
	store   QueryStore
	cache   func() *channel.Cache
	logger  *slog.Logger
	metrics SnapshotMetrics
	now     func() time.Time
	current atomic.Pointer[snapshot]
}

// NewProvider builds a Provider seeded with an empty snapshot.
func NewProvider(store QueryStore, cache func() *channel.Cache, logger *slog.Logger, metrics SnapshotMetrics, now func() time.Time) *Provider {
	if logger == nil {
		logger = slog.Default()
	}
	if now == nil {
		now = time.Now
	}
	p := &Provider{store: store, cache: cache, logger: logger, metrics: metrics, now: now}
	p.current.Store(&snapshot{items: map[string]snapshotItem{}})
	return p
}

// ChannelUsage implements rules.UsageProvider. basis=custom uses the same
// per-channel totals as channel_total; only the rule's baseline differs.
func (p *Provider) ChannelUsage(channelID int64, model, basis, period, metric, timezone string, _ time.Time) (int64, time.Time, bool) {
	snap := p.current.Load()
	if basis == "custom" {
		basis = "channel_total"
	}
	if basis != "channel_model" {
		model = ""
	}
	key := providerKey(channelID, model, basis, period, metric, timezone)
	item, ok := snap.items[key]
	if !ok {
		return 0, time.Time{}, false
	}
	return item.used, item.updatedAt, true
}

// SnapshotAge reports the age of the current snapshot (max duration when never built).
func (p *Provider) SnapshotAge() time.Duration {
	built := p.current.Load().builtAt
	if built.IsZero() {
		return time.Duration(1<<63 - 1)
	}
	return p.now().Sub(built)
}

// Run refreshes the snapshot immediately, then on the settings interval.
func (p *Provider) Run(ctx context.Context, interval func() time.Duration) {
	p.Refresh(ctx)
	current := interval()
	if current <= 0 {
		current = time.Minute
	}
	ticker := time.NewTicker(current)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			p.Refresh(ctx)
			if next := interval(); next > 0 && next != current {
				current = next
				ticker.Reset(current)
			}
		}
	}
}

// Refresh rebuilds the snapshot for the dimensions actually configured on
// enabled usage_percent rules. On any store failure the previous snapshot is
// kept; rules fail open once it exceeds the stale threshold.
func (p *Provider) Refresh(ctx context.Context) {
	dims := p.dimensions()
	now := p.now()
	items := make(map[string]snapshotItem)

	// Cache the channel lists once per refresh so seeding and aggregation see
	// the same cache snapshot even if it is swapped mid-refresh.
	channelIDs := p.channelIDs()
	modelsByChannel := make(map[int64][]string, len(channelIDs))
	for _, id := range channelIDs {
		modelsByChannel[id] = p.channelModels(id)
	}

	// Group dimensions by period boundary: each distinct (period, timezone)
	// needs only one aggregate query, shared by its metric/basis variants.
	type windowKey struct{ period, timezone string }
	rowsByWindow := make(map[windowKey][]ChannelModelUsage)

	// channel_total is basis-independent: dimensions sharing (period, metric,
	// timezone) but differing in basis reuse the same rows, so the total must
	// be accumulated only once per such tuple or it would double-count.
	type totalKey struct{ period, metric, timezone string }
	totalsDone := make(map[totalKey]struct{})

	for dim := range dims {
		win := windowKey{period: dim.period, timezone: dim.timezone}
		rows, cached := rowsByWindow[win]
		if !cached {
			from, err := periodStart(dim.period, dim.timezone, now)
			if err != nil {
				p.logger.Warn("usage snapshot: invalid period boundary", "dim", dim, "err", err)
				p.reportAge()
				return
			}
			rows, err = p.store.UsageByChannelModel(ctx, from, now)
			if err != nil {
				p.logger.Warn("usage snapshot refresh failed, keeping previous", "err", err)
				p.reportAge()
				return
			}
			rowsByWindow[win] = rows
		}
		// Every configured dimension must yield a lookup key per channel even
		// when usage is zero, otherwise a zero-usage channel would fail open
		// instead of evaluating against its baseline.
		for _, id := range channelIDs {
			totalKey := providerKey(id, "", "channel_total", dim.period, dim.metric, dim.timezone)
			if _, exists := items[totalKey]; !exists {
				items[totalKey] = snapshotItem{used: 0, updatedAt: now}
			}
			if dim.basis == "channel_model" {
				for _, model := range modelsByChannel[id] {
					key := providerKey(id, model, "channel_model", dim.period, dim.metric, dim.timezone)
					if _, exists := items[key]; !exists {
						items[key] = snapshotItem{used: 0, updatedAt: now}
					}
				}
			}
		}
		tk := totalKey{period: dim.period, metric: dim.metric, timezone: dim.timezone}
		_, totaled := totalsDone[tk]
		for _, row := range rows {
			used := row.Tokens
			if dim.metric == "requests" {
				used = row.Requests
			}
			// channel_total / custom aggregate across models.
			if !totaled {
				key := providerKey(row.ChannelID, "", "channel_total", dim.period, dim.metric, dim.timezone)
				item := items[key]
				item.used += used
				item.updatedAt = now
				items[key] = item
			}

			if dim.basis == "channel_model" {
				modelKey := providerKey(row.ChannelID, row.Model, "channel_model", dim.period, dim.metric, dim.timezone)
				items[modelKey] = snapshotItem{used: used, updatedAt: now}
			}
		}
		totalsDone[tk] = struct{}{}
	}

	p.current.Store(&snapshot{items: items, builtAt: now})
	if p.metrics != nil {
		p.metrics.SetUsageSnapshotAge(0)
	}
}

// reportAge publishes the current snapshot age so a stale snapshot is visible
// on /metrics even when refreshes keep failing.
func (p *Provider) reportAge() {
	if p.metrics == nil {
		return
	}
	age := p.SnapshotAge()
	if age == time.Duration(1<<63-1) {
		p.metrics.SetUsageSnapshotAge(-1)
		return
	}
	p.metrics.SetUsageSnapshotAge(age.Seconds())
}

// dimensions collects distinct snapshot dimensions from the channel cache.
func (p *Provider) dimensions() map[snapshotDimension]struct{} {
	out := make(map[snapshotDimension]struct{})
	if p.cache == nil {
		return out
	}
	cache := p.cache()
	if cache == nil {
		return out
	}
	for _, id := range cache.ChannelIDs() {
		ch, ok := cache.Channel(id)
		if !ok {
			continue
		}
		for _, rule := range ch.Rules {
			if rule.Type != channel.RuleUsagePercent || !rule.Enabled {
				continue
			}
			var cfg usagePercentRule
			if err := json.Unmarshal(rule.Config, &cfg); err != nil {
				continue
			}
			dim := snapshotDimension{basis: cfg.Basis, period: cfg.Period, metric: cfg.Metric, timezone: cfg.Timezone}
			if dim.basis == "custom" {
				dim.basis = "channel_total"
			}
			if dim.period == "" {
				dim.period = "day"
			}
			if dim.metric == "" {
				dim.metric = "tokens"
			}
			if dim.timezone == "" {
				dim.timezone = "Asia/Shanghai"
			}
			out[dim] = struct{}{}
		}
	}
	return out
}

func (p *Provider) channelIDs() []int64 {
	if p.cache == nil {
		return nil
	}
	cache := p.cache()
	if cache == nil {
		return nil
	}
	return cache.ChannelIDs()
}

func (p *Provider) channelModels(id int64) []string {
	if p.cache == nil {
		return nil
	}
	cache := p.cache()
	if cache == nil {
		return nil
	}
	ch, ok := cache.Channel(id)
	if !ok {
		return nil
	}
	models := append([]string(nil), ch.Models...)
	seen := make(map[string]struct{}, len(models)+len(ch.ModelMapping))
	for _, model := range models {
		seen[model] = struct{}{}
	}
	for public := range ch.ModelMapping {
		if _, ok := seen[public]; !ok {
			seen[public] = struct{}{}
			models = append(models, public)
		}
	}
	return models
}

func providerKey(channelID int64, model, basis, period, metric, timezone string) string {
	return fmt.Sprintf("%s|%s|%s|%s|%s|%s", strconv.FormatInt(channelID, 10), model, basis, period, metric, timezone)
}

// periodStart computes the natural day/week/month start in tz. Weeks start on
// Monday (ISO convention).
func periodStart(period, timezone string, now time.Time) (time.Time, error) {
	loc, err := time.LoadLocation(timezone)
	if err != nil {
		return time.Time{}, err
	}
	local := now.In(loc)
	switch period {
	case "day":
		return time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, loc), nil
	case "week":
		day := time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, loc)
		offset := (int(day.Weekday()) + 6) % 7
		return day.AddDate(0, 0, -offset), nil
	case "month":
		return time.Date(local.Year(), local.Month(), 1, 0, 0, 0, 0, loc), nil
	default:
		return time.Time{}, ErrInvalidInterval
	}
}
