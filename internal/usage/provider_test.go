package usage

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/fishpond-studio/Weirgate/internal/channel"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeQueryStore struct {
	rows      []ChannelModelUsage
	stats     []ChannelStats
	err       error
	callCount int
	lastFrom  time.Time
	lastTo    time.Time
	aggFrom   time.Time
	aggTo     time.Time
	aggCalls  int
	gapStart  time.Time
	gapFound  bool
	gapErr    error
}

func (f *fakeQueryStore) UsageSummary(context.Context, SummaryQuery) (*SummaryResult, error) {
	return nil, nil
}
func (f *fakeQueryStore) UsageTimeseries(context.Context, TimeseriesQuery) ([]TimeseriesPoint, error) {
	return nil, nil
}
func (f *fakeQueryStore) UsageLogs(context.Context, LogFilter) ([]Log, int64, error) {
	return nil, 0, nil
}
func (f *fakeQueryStore) AggregateUsageHourly(_ context.Context, from, to time.Time) error {
	f.aggCalls++
	f.aggFrom, f.aggTo = from, to
	return f.err
}
func (f *fakeQueryStore) UsageHourlyGapStart(context.Context, time.Time) (time.Time, bool, error) {
	return f.gapStart, f.gapFound, f.gapErr
}
func (f *fakeQueryStore) UsageByChannelModel(_ context.Context, from, to time.Time) ([]ChannelModelUsage, error) {
	f.callCount++
	f.lastFrom, f.lastTo = from, to
	return f.rows, f.err
}
func (f *fakeQueryStore) ChannelUsageStats(context.Context, time.Time) ([]ChannelStats, error) {
	return f.stats, f.err
}

func usageRuleCache(t *testing.T, configs ...string) func() *channel.Cache {
	t.Helper()
	ch := &channel.Channel{ID: 7, Name: "c7", Type: channel.ProtocolOpenAI, Models: []string{"gpt-4o"}, Status: 1}
	for i, cfg := range configs {
		ch.Rules = append(ch.Rules, channel.Rule{
			ID: int64(i + 1), ChannelID: 7, Type: channel.RuleUsagePercent,
			Config: []byte(cfg), Enabled: true,
		})
	}
	cache := channel.Build([]*channel.Channel{ch}, map[int64][]string{7: ch.Models}, time.Now())
	return func() *channel.Cache { return cache }
}

func TestProvider_RefreshAndLookup(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 11, 18, 10, 30, 0, 0, time.UTC)
	store := &fakeQueryStore{rows: []ChannelModelUsage{
		{ChannelID: 7, Model: "gpt-4o", Requests: 10, Tokens: 900},
		{ChannelID: 7, Model: "gpt-4o-mini", Requests: 5, Tokens: 100},
		{ChannelID: 8, Model: "gpt-4o", Requests: 1, Tokens: 50},
	}}
	p := NewProvider(store, usageRuleCache(t,
		`{"basis":"channel_total","period":"day","metric":"tokens","timezone":"Asia/Shanghai","threshold_percent":80,"baseline":2000}`,
		`{"basis":"channel_model","period":"day","metric":"requests","timezone":"Asia/Shanghai","threshold_percent":80,"baseline":100}`,
	), nil, nil, func() time.Time { return now })

	p.Refresh(context.Background())

	// channel_total tokens sums across models.
	used, updatedAt, ok := p.ChannelUsage(7, "gpt-4o", "channel_total", "day", "tokens", "Asia/Shanghai", now)
	require.True(t, ok)
	assert.Equal(t, int64(1000), used)
	assert.Equal(t, now, updatedAt)

	// channel_model requests counts only that model.
	used, _, ok = p.ChannelUsage(7, "gpt-4o", "channel_model", "day", "requests", "Asia/Shanghai", now)
	require.True(t, ok)
	assert.Equal(t, int64(10), used)

	// custom uses channel_total totals.
	used, _, ok = p.ChannelUsage(7, "", "custom", "day", "tokens", "Asia/Shanghai", now)
	require.True(t, ok)
	assert.Equal(t, int64(1000), used)

	// Unconfigured dimension is absent.
	_, _, ok = p.ChannelUsage(7, "", "channel_total", "week", "tokens", "Asia/Shanghai", now)
	assert.False(t, ok)

	// Asia/Shanghai day start = 2026-11-17T16:00:00Z.
	assert.Equal(t, time.Date(2026, 11, 17, 16, 0, 0, 0, time.UTC), store.lastFrom.UTC())
}

func TestProvider_RefreshSeedsMappedAliasWithZeroUsage(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 11, 18, 10, 30, 0, 0, time.UTC)
	ch := &channel.Channel{
		ID: 7, Name: "c7", Type: channel.ProtocolOpenAI,
		Models: []string{"upstream-model"},
		ModelMapping: map[string]string{
			"public-alias": "upstream-model",
		},
		Status: 1,
		Rules: []channel.Rule{{
			ID: 1, ChannelID: 7, Type: channel.RuleUsagePercent,
			Config:  []byte(`{"basis":"channel_model","period":"day","metric":"tokens","timezone":"UTC"}`),
			Enabled: true,
		}},
	}
	cache := channel.Build([]*channel.Channel{ch}, map[int64][]string{7: ch.Models}, now)
	store := &fakeQueryStore{}
	p := NewProvider(store, func() *channel.Cache { return cache }, nil, nil, func() time.Time { return now })

	p.Refresh(context.Background())

	used, updatedAt, ok := p.ChannelUsage(7, "public-alias", "channel_model", "day", "tokens", "UTC", now)
	require.True(t, ok, "mapped alias must have a zero-usage snapshot before its first request")
	assert.Zero(t, used)
	assert.Equal(t, now, updatedAt)
}

func TestProvider_SharedWindowDifferentBasisNoDoubleCount(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 11, 18, 10, 30, 0, 0, time.UTC)
	store := &fakeQueryStore{rows: []ChannelModelUsage{
		{ChannelID: 7, Model: "gpt-4o", Requests: 10, Tokens: 100},
	}}
	// Same period/metric/timezone, different basis: the shared aggregate rows
	// must feed channel_total exactly once.
	p := NewProvider(store, usageRuleCache(t,
		`{"basis":"channel_total","period":"day","metric":"tokens","timezone":"Asia/Shanghai","threshold_percent":80,"baseline":2000}`,
		`{"basis":"channel_model","period":"day","metric":"tokens","timezone":"Asia/Shanghai","threshold_percent":80,"baseline":100}`,
	), nil, nil, func() time.Time { return now })

	p.Refresh(context.Background())

	used, _, ok := p.ChannelUsage(7, "", "channel_total", "day", "tokens", "Asia/Shanghai", now)
	require.True(t, ok)
	assert.Equal(t, int64(100), used, "channel_total must not double-count across basis dimensions")

	used, _, ok = p.ChannelUsage(7, "gpt-4o", "channel_model", "day", "tokens", "Asia/Shanghai", now)
	require.True(t, ok)
	assert.Equal(t, int64(100), used)

	assert.Equal(t, 1, store.callCount, "shared (period, timezone) window needs one query")
}

func TestProvider_FailureKeepsPreviousSnapshot(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 11, 18, 10, 30, 0, 0, time.UTC)
	store := &fakeQueryStore{rows: []ChannelModelUsage{{ChannelID: 7, Model: "gpt-4o", Requests: 1, Tokens: 42}}}
	cache := usageRuleCache(t, `{"basis":"channel_total","period":"day","timezone":"UTC","threshold_percent":80,"baseline":100}`)
	p := NewProvider(store, cache, nil, nil, func() time.Time { return now })
	p.Refresh(context.Background())

	store.err = errors.New("db down")
	p.Refresh(context.Background())

	used, updatedAt, ok := p.ChannelUsage(7, "", "channel_total", "day", "tokens", "UTC", now)
	require.True(t, ok, "previous snapshot must survive a failed refresh")
	assert.Equal(t, int64(42), used)
	assert.Equal(t, now, updatedAt)
}

func TestProvider_NoRulesSkipsQueries(t *testing.T) {
	t.Parallel()
	store := &fakeQueryStore{}
	p := NewProvider(store, usageRuleCache(t), nil, nil, nil)
	p.Refresh(context.Background())
	assert.Zero(t, store.callCount)
	assert.Less(t, p.SnapshotAge(), time.Minute, "an empty refresh is still a fresh snapshot")
}

func TestPeriodStart(t *testing.T) {
	t.Parallel()
	// 2026-11-18 is a Wednesday.
	now := time.Date(2026, 11, 18, 10, 30, 0, 0, time.UTC)

	day, err := periodStart("day", "Asia/Shanghai", now)
	require.NoError(t, err)
	assert.Equal(t, time.Date(2026, 11, 17, 16, 0, 0, 0, time.UTC), day.UTC())

	week, err := periodStart("week", "UTC", now)
	require.NoError(t, err)
	assert.Equal(t, time.Date(2026, 11, 16, 0, 0, 0, 0, time.UTC), week.UTC(), "week starts Monday")

	month, err := periodStart("month", "UTC", now)
	require.NoError(t, err)
	assert.Equal(t, time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC), month.UTC())

	_, err = periodStart("year", "UTC", now)
	assert.Error(t, err)
	_, err = periodStart("day", "Not/AZone", now)
	assert.Error(t, err)
}

func TestAggregator_TwoHourLookback(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 11, 18, 10, 30, 0, 0, time.UTC)
	store := &fakeQueryStore{}
	a := NewAggregator(store, nil, nil, func() time.Time { return now })
	a.AggregateOnce(context.Background())
	assert.Equal(t, time.Date(2026, 11, 18, 8, 0, 0, 0, time.UTC), store.aggFrom)
	assert.Equal(t, time.Date(2026, 11, 18, 10, 0, 0, 0, time.UTC), store.aggTo)
}

func TestAggregator_AggregateRangeAlignsHours(t *testing.T) {
	t.Parallel()
	store := &fakeQueryStore{}
	a := NewAggregator(store, nil, nil, nil)
	require.NoError(t, a.AggregateRange(context.Background(),
		time.Date(2026, 11, 17, 3, 45, 0, 0, time.UTC),
		time.Date(2026, 11, 17, 5, 10, 0, 0, time.UTC)))
	assert.Equal(t, time.Date(2026, 11, 17, 3, 0, 0, 0, time.UTC), store.aggFrom)
	assert.Equal(t, time.Date(2026, 11, 17, 6, 0, 0, 0, time.UTC), store.aggTo)

	// The error must reach the caller so fallback recovery keeps the file.
	store.err = errors.New("down")
	assert.Error(t, a.AggregateRange(context.Background(),
		time.Date(2026, 11, 17, 3, 45, 0, 0, time.UTC),
		time.Date(2026, 11, 17, 5, 10, 0, 0, time.UTC)))
}

func TestAggregator_FailureWatermarkHealsLongOutage(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 11, 18, 10, 30, 0, 0, time.UTC)
	store := &fakeQueryStore{err: errors.New("down")}
	a := NewAggregator(store, nil, nil, func() time.Time { return now })

	// First failure pins the watermark at the start of the 2h lookback.
	a.AggregateOnce(context.Background())
	assert.Equal(t, time.Date(2026, 11, 18, 8, 0, 0, 0, time.UTC), store.aggFrom)

	// Three hours later the normal lookback would start at 11:00 and skip the
	// failed 08:00–11:00 hours; the watermark must pull the window back to 08:00.
	now = time.Date(2026, 11, 18, 13, 30, 0, 0, time.UTC)
	a.AggregateOnce(context.Background())
	assert.Equal(t, time.Date(2026, 11, 18, 8, 0, 0, 0, time.UTC), store.aggFrom)
	assert.Equal(t, time.Date(2026, 11, 18, 13, 0, 0, 0, time.UTC), store.aggTo)

	// Recovery aggregates the whole outstanding range in one run.
	store.err = nil
	a.AggregateOnce(context.Background())
	assert.Equal(t, time.Date(2026, 11, 18, 8, 0, 0, 0, time.UTC), store.aggFrom)

	// After success the watermark clears and the window returns to 2h.
	now = time.Date(2026, 11, 18, 14, 30, 0, 0, time.UTC)
	a.AggregateOnce(context.Background())
	assert.Equal(t, time.Date(2026, 11, 18, 12, 0, 0, 0, time.UTC), store.aggFrom)
}

func TestAggregator_StartupCatchUpSeedsWatermark(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 11, 18, 10, 30, 0, 0, time.UTC)
	gap := time.Date(2026, 11, 18, 5, 0, 0, 0, time.UTC)
	store := &fakeQueryStore{gapStart: gap, gapFound: true}
	a := NewAggregator(store, nil, nil, func() time.Time { return now })

	a.catchUp(context.Background())
	a.AggregateOnce(context.Background())
	assert.Equal(t, gap, store.aggFrom, "startup gap must extend the window past the 2h lookback")
	assert.Equal(t, time.Date(2026, 11, 18, 10, 0, 0, 0, time.UTC), store.aggTo)
}

func TestAggregator_CatchUpErrorFallsBackToLookback(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 11, 18, 10, 30, 0, 0, time.UTC)
	store := &fakeQueryStore{gapErr: errors.New("scan failed")}
	a := NewAggregator(store, nil, nil, func() time.Time { return now })

	a.catchUp(context.Background())
	a.AggregateOnce(context.Background())
	assert.Equal(t, time.Date(2026, 11, 18, 8, 0, 0, 0, time.UTC), store.aggFrom)
}

type fakeCircuit struct{ open map[int64]bool }

func (f fakeCircuit) IsCircuitOpen(id int64) bool { return f.open[id] }

func TestHealthSnapshot(t *testing.T) {
	t.Parallel()
	store := &fakeQueryStore{stats: []ChannelStats{
		{ChannelID: 1, Requests: 100, Errors: 2},  // 98% -> ok
		{ChannelID: 2, Requests: 100, Errors: 20}, // 80% -> degraded
		{ChannelID: 3, Requests: 100, Errors: 80}, // 20% -> down
		{ChannelID: 4, Requests: 0, Errors: 0},    // no traffic -> unknown
	}}
	h := NewHealthSnapshot(store, fakeCircuit{open: map[int64]bool{1: true}}, nil, nil, nil)
	h.Refresh(context.Background())

	assert.Equal(t, HealthDown, h.Health(1), "open circuit forces down")
	assert.Equal(t, HealthDegraded, h.Health(2))
	assert.Equal(t, HealthDown, h.Health(3))
	assert.Equal(t, HealthUnknown, h.Health(4))
	assert.Equal(t, HealthUnknown, h.Health(999))

	// Failure keeps previous state.
	store.err = errors.New("db down")
	h.Refresh(context.Background())
	assert.Equal(t, HealthDegraded, h.Health(2))
}
