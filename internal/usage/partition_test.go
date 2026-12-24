package usage

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/fishpond-studio/Weirgate/internal/relay"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakePartitionStore struct {
	ensureNow     time.Time
	ensureMonths  int
	dropCutoff    time.Time
	dropped       []string
	defaultCutoff time.Time
	defaultCalls  int
	hourlyCutoff  time.Time
	hourlyCalls   int
	hourlyDeleted int64
	err           error
	hourlyErr     error
}

func (f *fakePartitionStore) EnsureUsagePartitions(_ context.Context, now time.Time, months int) error {
	f.ensureNow, f.ensureMonths = now, months
	return f.err
}

func (f *fakePartitionStore) DropUsagePartitionsBefore(_ context.Context, cutoff time.Time) ([]string, error) {
	f.dropCutoff = cutoff
	return f.dropped, f.err
}

func (f *fakePartitionStore) DeleteExpiredDefaultUsageLogs(_ context.Context, cutoff time.Time) (int64, error) {
	f.defaultCutoff = cutoff
	f.defaultCalls++
	return 0, f.err
}

func (f *fakePartitionStore) DeleteExpiredUsageHourly(_ context.Context, cutoff time.Time) (int64, error) {
	f.hourlyCutoff = cutoff
	f.hourlyCalls++
	return f.hourlyDeleted, f.hourlyErr
}

func TestPartitionManager_EnsureAndCleanup(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 11, 18, 10, 0, 0, 0, time.UTC)
	store := &fakePartitionStore{dropped: []string{"usage_logs_2026_07"}}
	m := NewPartitionManager(store, func() int { return 90 }, nil, func() time.Time { return now })

	m.Ensure(context.Background())
	assert.Equal(t, 3, store.ensureMonths)
	assert.Equal(t, now, store.ensureNow)

	m.Cleanup(context.Background())
	assert.Equal(t, now.AddDate(0, 0, -90), store.dropCutoff)
	assert.Equal(t, now.AddDate(0, 0, -90), store.defaultCutoff, "DEFAULT partition rows must expire at the same cutoff")
	assert.Equal(t, 1, store.defaultCalls)
	assert.Equal(t, now.AddDate(0, 0, -90), store.hourlyCutoff,
		"usage_hourly must use the same cutoff as usage_logs, or gap detection re-aggregates it")
	assert.Equal(t, 1, store.hourlyCalls)

	// Invalid retention falls back to 90 days instead of dropping everything.
	m2 := NewPartitionManager(store, func() int { return 0 }, nil, func() time.Time { return now })
	m2.Cleanup(context.Background())
	assert.Equal(t, now.AddDate(0, 0, -90), store.dropCutoff)

	// Errors are logged, not propagated.
	store.err = errors.New("pg down")
	m.Ensure(context.Background())
	m.Cleanup(context.Background())
}

// Cleanup must prune usage_hourly even though it is not partitioned, and a
// failure there must not panic or skip the earlier steps silently.
func TestPartitionManager_CleansUsageHourly(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 11, 18, 10, 0, 0, 0, time.UTC)
	store := &fakePartitionStore{hourlyDeleted: 42}
	m := NewPartitionManager(store, func() int { return 30 }, nil, func() time.Time { return now })

	m.Cleanup(context.Background())

	assert.Equal(t, 1, store.hourlyCalls)
	assert.Equal(t, now.AddDate(0, 0, -30), store.hourlyCutoff)

	// A failure in the hourly prune is logged and swallowed, like the others.
	store.hourlyErr = errors.New("pg down")
	m.Cleanup(context.Background())
	assert.Equal(t, 2, store.hourlyCalls)
}

func TestPartitionManager_RunStopsOnCancel(t *testing.T) {
	t.Parallel()
	store := &fakePartitionStore{}
	m := NewPartitionManager(store, nil, nil, nil)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); m.Run(ctx) }()
	time.Sleep(20 * time.Millisecond)
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("partition manager did not stop")
	}
	assert.Equal(t, 3, store.ensureMonths, "startup ensure must run immediately")
}

func TestAggregatorRun_AndProviderRun_StopOnCancel(t *testing.T) {
	t.Parallel()
	store := &fakeQueryStore{}
	a := NewAggregator(store, nil, nil, nil)
	p := NewProvider(store, usageRuleCache(t), nil, nil, nil)
	h := NewHealthSnapshot(store, nil, nil, nil, nil)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{}, 3)
	go func() { a.Run(ctx); done <- struct{}{} }()
	go func() { p.Run(ctx, func() time.Duration { return 10 * time.Millisecond }); done <- struct{}{} }()
	go func() { h.Run(ctx); done <- struct{}{} }()
	time.Sleep(50 * time.Millisecond)
	cancel()
	for i := 0; i < 3; i++ {
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("background job did not stop")
		}
	}
	assert.GreaterOrEqual(t, store.aggCalls, 1, "aggregation must run once at startup")
}

func TestAggregator_ErrorMetrics(t *testing.T) {
	t.Parallel()
	store := &fakeQueryStore{err: errors.New("down")}
	metrics := &fakeAggregateMetrics{}
	a := NewAggregator(store, nil, metrics, nil)
	a.AggregateOnce(context.Background())
	assert.Equal(t, 1, metrics.errors)

	store.err = nil
	a.AggregateOnce(context.Background())
	assert.Equal(t, 1, metrics.oks)
}

type fakeAggregateMetrics struct{ oks, errors int }

func (m *fakeAggregateMetrics) UsageAggregated(status string) {
	if status == "ok" {
		m.oks++
	} else {
		m.errors++
	}
}

func TestRelayRecorder_AdaptsAllFields(t *testing.T) {
	t.Parallel()
	store := &fakeInsertStore{}
	r := NewRecorder(store, RecorderOptions{
		BatchSize:     func() int { return 1 },
		FlushInterval: func() time.Duration { return 5 * time.Millisecond },
	})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); r.Run(ctx) }()

	created := time.Now().UTC().Truncate(time.Second)
	adapter := RelayRecorder{Recorder: r}
	adapter.Enqueue(relay.UsageRecord{
		RequestID: "adapt-1", UserID: 7, TokenID: 3, ChannelID: 9,
		EntryProtocol: "anthropic", Kind: "chat", Model: "m", UpstreamModel: "m-up",
		IsStream: true, PromptTokens: 11, CompletionTokens: 22,
		StatusCode: 200, ErrorCode: "code", EndReason: "client_gone",
		LatencyMs: 333, FirstTokenMs: 44, RetryCount: 2,
		UpstreamError: "sanitized", CreatedAt: created,
	})
	time.Sleep(50 * time.Millisecond)
	cancel()
	<-done

	records := store.allRecords()
	require.Len(t, records, 1)
	rec := records[0]
	assert.Equal(t, "adapt-1", rec.RequestID)
	assert.Equal(t, int64(7), rec.UserID)
	assert.Equal(t, int64(3), rec.TokenID)
	assert.Equal(t, int64(9), rec.ChannelID)
	assert.Equal(t, "anthropic", rec.EntryProtocol)
	assert.Equal(t, "chat", rec.Kind)
	assert.Equal(t, "m", rec.Model)
	assert.Equal(t, "m-up", rec.UpstreamModel)
	assert.True(t, rec.IsStream)
	assert.Equal(t, 11, rec.PromptTokens)
	assert.Equal(t, 22, rec.CompletionTokens)
	assert.Equal(t, 200, rec.StatusCode)
	assert.Equal(t, "code", rec.ErrorCode)
	assert.Equal(t, "client_gone", rec.EndReason)
	assert.Equal(t, 333, rec.LatencyMs)
	assert.Equal(t, 44, rec.FirstTokenMs)
	assert.Equal(t, 2, rec.RetryCount)
	assert.Equal(t, "sanitized", rec.UpstreamError)
	assert.Equal(t, created, rec.CreatedAt.UTC())
}
