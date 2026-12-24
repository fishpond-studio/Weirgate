package postgres

import (
	"context"
	"database/sql"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fishpond-studio/Weirgate/internal/usage"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func usageTestRecord(id string, userID, channelID int64, model string, created time.Time, status int, endReason string, prompt, completion, latency int) usage.Record {
	return usage.Record{
		RequestID: id, UserID: userID, TokenID: 1, ChannelID: channelID,
		EntryProtocol: "openai", Kind: "chat", Model: model, UpstreamModel: model + "-upstream",
		IsStream: endReason != "", PromptTokens: prompt, CompletionTokens: completion,
		StatusCode: status, EndReason: endReason, LatencyMs: latency, FirstTokenMs: 10,
		CreatedAt: created,
	}
}

func TestUsageLogs_InsertBatchAndDedup(t *testing.T) {
	db := newTestSchema(t)
	s := NewStore(db)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)

	batch := make([]usage.Record, 0, 100)
	for i := 0; i < 100; i++ {
		batch = append(batch, usageTestRecord(
			"batch-"+time.Now().Format("150405")+"-"+string(rune('A'+i%26))+"-"+string(rune('a'+i/26)),
			1, 1, "gpt-4o", now.Add(time.Duration(i)*time.Millisecond), 200, "done", 10, 5, 100))
	}
	require.NoError(t, s.InsertUsageLogs(ctx, batch))

	var count int64
	require.NoError(t, db.QueryRowContext(ctx, `SELECT count(*) FROM usage_logs`).Scan(&count))
	assert.Equal(t, int64(100), count)

	// Replay half the batch plus a new record: only the new one lands.
	replay := append([]usage.Record(nil), batch[:50]...)
	newRec := usageTestRecord("dedup-new", 1, 1, "gpt-4o", now, 200, "done", 1, 1, 10)
	replay = append(replay, newRec, newRec) // duplicate within batch
	inserted, err := s.InsertUsageLogsMissing(ctx, replay)
	require.NoError(t, err)
	assert.Equal(t, 1, inserted)

	require.NoError(t, db.QueryRowContext(ctx, `SELECT count(*) FROM usage_logs`).Scan(&count))
	assert.Equal(t, int64(101), count)

	// NULL mapping: zero token/channel IDs and empty optional strings.
	require.NoError(t, s.InsertUsageLogs(ctx, []usage.Record{{
		RequestID: "null-fields", UserID: 1, EntryProtocol: "openai", Kind: "chat",
		Model: "m", StatusCode: 200, CreatedAt: now,
	}}))
	logs, total, err := s.UsageLogs(ctx, usage.LogFilter{
		Start: now.Add(-time.Minute), End: now.Add(time.Minute), RequestID: "null-fields",
	})
	require.NoError(t, err)
	require.Equal(t, int64(1), total)
	require.Len(t, logs, 1)
	assert.Nil(t, logs[0].TokenID)
	assert.Nil(t, logs[0].ChannelID)
	assert.Nil(t, logs[0].FirstTokenMs)
	assert.Nil(t, logs[0].UpstreamError)
}

func TestUsageSummary_GroupingAndErrorSemantics(t *testing.T) {
	db := newTestSchema(t)
	s := NewStore(db)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)

	records := []usage.Record{
		usageTestRecord("s1", 1, 10, "gpt-4o", now, 200, "done", 10, 5, 100),
		usageTestRecord("s2", 1, 10, "gpt-4o", now, 200, "error", 10, 5, 200),         // stream error counts
		usageTestRecord("s3", 2, 20, "gpt-4o", now, 200, "incomplete", 10, 5, 300),    // incomplete counts
		usageTestRecord("s4", 2, 20, "claude-x", now, 200, "client_gone", 10, 5, 400), // client_gone NOT an error
		usageTestRecord("s5", 2, 20, "claude-x", now, 500, "", 0, 0, 500),             // HTTP error counts
		usageTestRecord("s6", 2, 20, "claude-x", now, 499, "client_gone", 10, 5, 100), // transport 499 still not an error
	}
	require.NoError(t, s.InsertUsageLogs(ctx, records))

	start, end := now.Add(-time.Minute), now.Add(time.Minute)

	result, err := s.UsageSummary(ctx, usage.SummaryQuery{Start: start, End: end, GroupBy: "model"})
	require.NoError(t, err)
	assert.Equal(t, int64(6), result.Total.Requests)
	assert.Equal(t, int64(3), result.Total.Errors)
	assert.Equal(t, int64(50), result.Total.PromptTokens)
	require.Len(t, result.Items, 2)
	assert.Equal(t, "claude-x", result.Items[0].Key)
	assert.Equal(t, int64(3), result.Items[0].Requests)
	assert.Equal(t, int64(1), result.Items[0].Errors)

	// Scope filters to one user.
	result, err = s.UsageSummary(ctx, usage.SummaryQuery{Start: start, End: end, GroupBy: "user", ScopeUserID: 2})
	require.NoError(t, err)
	assert.Equal(t, int64(4), result.Total.Requests)
	require.Len(t, result.Items, 1)
	assert.Equal(t, "2", result.Items[0].Key)

	// channel / entry_protocol / kind grouping all work.
	for _, group := range []string{"channel", "entry_protocol", "kind"} {
		_, err := s.UsageSummary(ctx, usage.SummaryQuery{Start: start, End: end, GroupBy: group})
		require.NoError(t, err, group)
	}
	_, err = s.UsageSummary(ctx, usage.SummaryQuery{Start: start, End: end, GroupBy: "1=1"})
	assert.ErrorIs(t, err, usage.ErrInvalidGroupBy)

	// Detail filters: status=error excludes client_gone; success includes it.
	logs, total, err := s.UsageLogs(ctx, usage.LogFilter{Start: start, End: end, Status: "error"})
	require.NoError(t, err)
	assert.Equal(t, int64(3), total)
	assert.Len(t, logs, 3)
	logs, total, err = s.UsageLogs(ctx, usage.LogFilter{Start: start, End: end, Status: "success"})
	require.NoError(t, err)
	assert.Equal(t, int64(3), total)
	assert.Len(t, logs, 3)

	// Pagination is stable and ordered by created_at DESC, id DESC.
	page1, total, err := s.UsageLogs(ctx, usage.LogFilter{Start: start, End: end, Page: 1, PageSize: 2})
	require.NoError(t, err)
	assert.Equal(t, int64(6), total)
	require.Len(t, page1, 2)
	page2, _, err := s.UsageLogs(ctx, usage.LogFilter{Start: start, End: end, Page: 2, PageSize: 2})
	require.NoError(t, err)
	require.Len(t, page2, 2)
	assert.NotEqual(t, page1[0].ID, page2[0].ID)
}

func TestUsageHourly_IdempotentAndLateData(t *testing.T) {
	db := newTestSchema(t)
	s := NewStore(db)
	ctx := context.Background()

	currentHour := time.Now().UTC().Truncate(time.Hour)
	prevHour := currentHour.Add(-time.Hour)

	require.NoError(t, s.InsertUsageLogs(ctx, []usage.Record{
		usageTestRecord("h1", 1, 10, "gpt-4o", prevHour.Add(time.Minute), 200, "done", 10, 5, 100),
		usageTestRecord("h2", 1, 10, "gpt-4o", prevHour.Add(2*time.Minute), 500, "", 0, 0, 200),
	}))

	from, to := currentHour.Add(-2*time.Hour), currentHour
	require.NoError(t, s.AggregateUsageHourly(ctx, from, to))
	require.NoError(t, s.AggregateUsageHourly(ctx, from, to)) // rerun must not double-count

	var requests, errors, latencySum, latencyCount int64
	require.NoError(t, db.QueryRowContext(ctx, `
SELECT requests, errors, latency_sum_ms, latency_count FROM usage_hourly WHERE bucket = $1`, prevHour).
		Scan(&requests, &errors, &latencySum, &latencyCount))
	assert.Equal(t, int64(2), requests)
	assert.Equal(t, int64(1), errors)
	assert.Equal(t, int64(300), latencySum)
	assert.Equal(t, int64(2), latencyCount)

	// Late record lands after the first aggregation; the lookback corrects it.
	require.NoError(t, s.InsertUsageLogs(ctx, []usage.Record{
		usageTestRecord("h3-late", 1, 10, "gpt-4o", prevHour.Add(3*time.Minute), 200, "done", 1, 1, 50),
	}))
	require.NoError(t, s.AggregateUsageHourly(ctx, from, to))
	require.NoError(t, db.QueryRowContext(ctx, `
SELECT requests, latency_sum_ms FROM usage_hourly WHERE bucket = $1`, prevHour).Scan(&requests, &latencySum))
	assert.Equal(t, int64(3), requests)
	assert.Equal(t, int64(350), latencySum)
}

// TestUsageHourly_BackfillOldRangeNonUTCSession covers two review regressions:
// records recovered from fallback files whose CreatedAt lies outside the
// rolling two-hour window must be backfillable into usage_hourly (otherwise
// timeseries permanently disagrees with summary), and bucket alignment must
// not depend on the session timezone (a pooled SET timezone would leak).
func TestUsageHourly_BackfillOldRangeNonUTCSession(t *testing.T) {
	db := newTestSchema(t)
	s := NewStore(db)
	ctx := context.Background()

	// newTestSchema pins the pool to one connection, so this GUC persists for
	// every query below — exactly the leak scenario the fix must survive.
	_, err := db.ExecContext(ctx, `SET timezone = 'Asia/Shanghai'`)
	require.NoError(t, err)

	oldHour := time.Now().UTC().Truncate(time.Hour).Add(-5 * time.Hour)
	require.NoError(t, s.InsertUsageLogs(ctx, []usage.Record{
		usageTestRecord("bf1", 1, 10, "gpt-4o", oldHour.Add(time.Minute), 200, "done", 10, 5, 100),
		usageTestRecord("bf2", 1, 10, "gpt-4o", oldHour.Add(2*time.Minute), 500, "", 0, 0, 200),
	}))

	start, end := oldHour, oldHour.Add(time.Hour)

	// Before backfill the completed hour has no usage_hourly rows, so
	// timeseries returns nothing while summary (detail table) sees traffic.
	points, err := s.UsageTimeseries(ctx, usage.TimeseriesQuery{Start: start, End: end, Interval: "hour"})
	require.NoError(t, err)
	assert.Empty(t, points)
	summary, err := s.UsageSummary(ctx, usage.SummaryQuery{Start: start, End: end, GroupBy: "model"})
	require.NoError(t, err)
	require.Equal(t, int64(2), summary.Total.Requests)

	// Backfill the old range (what Aggregator.AggregateRange invokes after
	// fallback recovery) and rerun to prove idempotence.
	require.NoError(t, s.AggregateUsageHourly(ctx, start, end))
	require.NoError(t, s.AggregateUsageHourly(ctx, start, end))

	points, err = s.UsageTimeseries(ctx, usage.TimeseriesQuery{Start: start, End: end, Interval: "hour"})
	require.NoError(t, err)
	require.Len(t, points, 1)
	assert.Equal(t, oldHour, points[0].Bucket.UTC(), "hour bucket must stay UTC-aligned under a non-UTC session")
	assert.Equal(t, summary.Total.Requests, points[0].Requests, "timeseries must agree with summary after backfill")
	assert.Equal(t, int64(1), points[0].Errors)

	dayPoints, err := s.UsageTimeseries(ctx, usage.TimeseriesQuery{
		Start: oldHour.Truncate(24 * time.Hour), End: oldHour.Truncate(24 * time.Hour).Add(24 * time.Hour), Interval: "day",
	})
	require.NoError(t, err)
	require.Len(t, dayPoints, 1)
	assert.Equal(t, oldHour.Truncate(24*time.Hour), dayPoints[0].Bucket.UTC(), "day bucket must stay midnight-aligned UTC")
	assert.Equal(t, int64(2), dayPoints[0].Requests)
}

func TestUsageTimeseries_HybridBuckets(t *testing.T) {
	db := newTestSchema(t)
	s := NewStore(db)
	ctx := context.Background()

	currentHour := time.Now().UTC().Truncate(time.Hour)
	prevHour := currentHour.Add(-time.Hour)

	require.NoError(t, s.InsertUsageLogs(ctx, []usage.Record{
		usageTestRecord("t1", 1, 10, "gpt-4o", prevHour.Add(time.Minute), 200, "done", 10, 5, 100),
		usageTestRecord("t2", 1, 10, "gpt-4o", currentHour.Add(time.Minute), 200, "done", 20, 10, 200),
	}))
	require.NoError(t, s.AggregateUsageHourly(ctx, currentHour.Add(-2*time.Hour), currentHour))

	points, err := s.UsageTimeseries(ctx, usage.TimeseriesQuery{
		Start: prevHour, End: currentHour.Add(time.Hour), Interval: "hour",
	})
	require.NoError(t, err)
	require.Len(t, points, 2)
	assert.Equal(t, prevHour, points[0].Bucket.UTC())
	assert.Equal(t, int64(1), points[0].Requests)
	assert.Equal(t, currentHour, points[1].Bucket.UTC())
	assert.Equal(t, int64(1), points[1].Requests, "current hour must come from usage_logs")
	assert.Equal(t, int64(20), points[1].PromptTokens)

	// Model filter applies to both sources.
	points, err = s.UsageTimeseries(ctx, usage.TimeseriesQuery{
		Start: prevHour, End: currentHour.Add(time.Hour), Interval: "hour", Model: "other",
	})
	require.NoError(t, err)
	assert.Empty(t, points)

	// Day interval merges completed hours from usage_hourly and the current
	// day's live rows into one bucket per UTC day.
	yesterday := currentHour.Add(-24 * time.Hour)
	require.NoError(t, s.InsertUsageLogs(ctx, []usage.Record{
		usageTestRecord("d1", 1, 10, "gpt-4o", yesterday.Add(time.Minute), 200, "done", 3, 2, 10),
	}))
	require.NoError(t, s.AggregateUsageHourly(ctx, yesterday.Truncate(time.Hour), yesterday.Truncate(time.Hour).Add(time.Hour)))
	dayStart := currentHour.Truncate(24 * time.Hour).Add(-24 * time.Hour)
	// Restrict to yesterday so today's rows from earlier cases do not leak in.
	points, err = s.UsageTimeseries(ctx, usage.TimeseriesQuery{
		Start: dayStart, End: dayStart.Add(24 * time.Hour), Interval: "day",
	})
	require.NoError(t, err)
	require.NotEmpty(t, points)
	var dayTotal int64
	for _, p := range points {
		assert.Equal(t, p.Bucket.UTC().Truncate(24*time.Hour), p.Bucket.UTC(), "day buckets must be midnight-aligned")
		dayTotal += p.Requests
	}
	assert.Equal(t, int64(1), dayTotal)

	_, err = s.UsageTimeseries(ctx, usage.TimeseriesQuery{Start: prevHour, End: currentHour, Interval: "week"})
	assert.ErrorIs(t, err, usage.ErrInvalidInterval)
}

func TestUsageTimeseries_UserScopeFallsBackToDetail(t *testing.T) {
	db := newTestSchema(t)
	s := NewStore(db)
	ctx := context.Background()

	currentHour := time.Now().UTC().Truncate(time.Hour)
	prevHour := currentHour.Add(-time.Hour)

	// A shared channel used by two users in the completed hour: the hourly
	// table cannot answer per-user questions, so the query must use detail.
	require.NoError(t, s.InsertUsageLogs(ctx, []usage.Record{
		usageTestRecord("u1", 1, 10, "gpt-4o", prevHour.Add(time.Minute), 200, "done", 10, 5, 100),
		usageTestRecord("u2", 2, 10, "gpt-4o", prevHour.Add(2*time.Minute), 200, "done", 30, 15, 100),
	}))
	require.NoError(t, s.AggregateUsageHourly(ctx, currentHour.Add(-2*time.Hour), currentHour))

	points, err := s.UsageTimeseries(ctx, usage.TimeseriesQuery{
		Start: prevHour, End: currentHour, Interval: "hour", ScopeUserID: 1,
	})
	require.NoError(t, err)
	require.Len(t, points, 1)
	assert.Equal(t, int64(1), points[0].Requests, "must not include the other user's traffic")
	assert.Equal(t, int64(10), points[0].PromptTokens)

	// Exclusive channel: hourly fast path stays correct for its owner.
	require.NoError(t, s.InsertUsageLogs(ctx, []usage.Record{
		usageTestRecord("u3", 3, 30, "gpt-4o", prevHour.Add(3*time.Minute), 200, "done", 7, 3, 100),
	}))
	require.NoError(t, s.AggregateUsageHourly(ctx, currentHour.Add(-2*time.Hour), currentHour))
	points, err = s.UsageTimeseries(ctx, usage.TimeseriesQuery{
		Start: prevHour, End: currentHour, Interval: "hour", ScopeUserID: 3, ChannelID: 30,
	})
	require.NoError(t, err)
	require.Len(t, points, 1)
	assert.Equal(t, int64(1), points[0].Requests)
	assert.Equal(t, int64(7), points[0].PromptTokens)
}

func TestUsageSnapshotSources(t *testing.T) {
	db := newTestSchema(t)
	s := NewStore(db)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)

	require.NoError(t, s.InsertUsageLogs(ctx, []usage.Record{
		usageTestRecord("p1", 1, 10, "gpt-4o", now, 200, "done", 10, 5, 100),
		usageTestRecord("p2", 2, 10, "gpt-4o-mini", now, 500, "", 1, 1, 100),
		usageTestRecord("p3", 1, 20, "gpt-4o", now, 200, "client_gone", 10, 5, 100),
	}))

	rows, err := s.UsageByChannelModel(ctx, now.Add(-time.Minute), now.Add(time.Minute))
	require.NoError(t, err)
	require.Len(t, rows, 3)
	var totalTokens int64
	for _, row := range rows {
		if row.ChannelID == 10 {
			totalTokens += row.Tokens
		}
	}
	assert.Equal(t, int64(17), totalTokens)

	stats, err := s.ChannelUsageStats(ctx, now.Add(-time.Minute))
	require.NoError(t, err)
	byChannel := map[int64]usage.ChannelStats{}
	for _, st := range stats {
		byChannel[st.ChannelID] = st
	}
	assert.Equal(t, int64(2), byChannel[10].Requests)
	assert.Equal(t, int64(1), byChannel[10].Errors)
	assert.Equal(t, int64(1), byChannel[20].Requests)
	assert.Equal(t, int64(0), byChannel[20].Errors, "client_gone is not an error")
}

func TestUsagePartitions_EnsureAndDrop(t *testing.T) {
	db := newTestSchema(t)
	s := NewStore(db)
	ctx := context.Background()
	now := time.Now().UTC()

	require.NoError(t, s.EnsureUsagePartitions(ctx, now, 3))
	require.NoError(t, s.EnsureUsagePartitions(ctx, now, 3)) // idempotent

	partitionExists := func(name string) bool {
		var n int64
		require.NoError(t, db.QueryRowContext(ctx,
			`SELECT count(*) FROM pg_class WHERE relname = $1`, name).Scan(&n))
		return n > 0
	}
	thisMonth := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
	assert.True(t, partitionExists("usage_logs_"+thisMonth.Format("2006_01")))
	assert.True(t, partitionExists("usage_logs_"+thisMonth.AddDate(0, 2, 0).Format("2006_01")))

	// An old partition with data is dropped only when wholly before cutoff.
	oldMonth := thisMonth.AddDate(0, -4, 0)
	oldName := "usage_logs_" + oldMonth.Format("2006_01")
	require.NoError(t, s.EnsureUsagePartitions(ctx, oldMonth, 1))
	require.NoError(t, s.InsertUsageLogs(ctx, []usage.Record{
		usageTestRecord("old-row", 1, 1, "m", oldMonth.AddDate(0, 0, 5), 200, "done", 1, 1, 1),
	}))

	cutoff := thisMonth.AddDate(0, 0, -90)
	dropped, err := s.DropUsagePartitionsBefore(ctx, cutoff)
	require.NoError(t, err)
	assert.Contains(t, dropped, oldName)
	assert.False(t, partitionExists(oldName))
	assert.True(t, partitionExists("usage_logs_"+thisMonth.Format("2006_01")), "current month survives")
	assert.True(t, partitionExists("usage_logs_default"), "DEFAULT partition must never be dropped")

	var count int64
	require.NoError(t, db.QueryRowContext(ctx, `SELECT count(*) FROM usage_logs WHERE request_id = 'old-row'`).Scan(&count))
	assert.Zero(t, count)
}

// TestUsageLogs_RetryAfterCommitIsIdempotent simulates "the INSERT committed
// but the response was lost": the retry path replays the same batch and must
// not double-count, on both insert paths.
func TestUsageLogs_RetryAfterCommitIsIdempotent(t *testing.T) {
	db := newTestSchema(t)
	s := NewStore(db)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)

	batch := []usage.Record{
		usageTestRecord("retry-1", 1, 10, "gpt-4o", now, 200, "done", 10, 5, 100),
		usageTestRecord("retry-2", 1, 10, "gpt-4o", now.Add(time.Second), 500, "", 1, 1, 200),
	}
	require.NoError(t, s.InsertUsageLogs(ctx, batch))
	require.NoError(t, s.InsertUsageLogs(ctx, batch)) // retry after lost response

	var count int64
	require.NoError(t, db.QueryRowContext(ctx, `SELECT count(*) FROM usage_logs`).Scan(&count))
	assert.Equal(t, int64(2), count)

	inserted, err := s.InsertUsageLogsMissing(ctx, batch)
	require.NoError(t, err)
	assert.Zero(t, inserted)
	require.NoError(t, db.QueryRowContext(ctx, `SELECT count(*) FROM usage_logs`).Scan(&count))
	assert.Equal(t, int64(2), count)
}

// TestUsageLogsMissing_DedupKeysOnConflictPair: the in-batch dedup key must
// match the DB conflict pair (request_id, created_at). Rows sharing request_id
// but differing in created_at are distinct and must both be inserted; only
// exact repeats of the pair collapse.
func TestUsageLogsMissing_DedupKeysOnConflictPair(t *testing.T) {
	db := newTestSchema(t)
	s := NewStore(db)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)

	batch := []usage.Record{
		usageTestRecord("same-id", 1, 10, "gpt-4o", now, 200, "done", 10, 5, 100),
		usageTestRecord("same-id", 1, 10, "gpt-4o", now.Add(time.Second), 200, "done", 10, 5, 100),
		usageTestRecord("same-id", 1, 10, "gpt-4o", now, 200, "done", 10, 5, 100), // exact repeat of the first
	}
	inserted, err := s.InsertUsageLogsMissing(ctx, batch)
	require.NoError(t, err)
	assert.Equal(t, 2, inserted)

	var count int64
	require.NoError(t, db.QueryRowContext(ctx, `SELECT count(*) FROM usage_logs`).Scan(&count))
	assert.Equal(t, int64(2), count)
}

// TestUsageLogs_ConcurrentRecoveryDeduplicates replays the same fallback batch
// from many goroutines at once. The old check-then-insert path raced here;
// ON CONFLICT must keep both the table and the reported counts exact.
func TestUsageLogs_ConcurrentRecoveryDeduplicates(t *testing.T) {
	db := newTestSchema(t)
	s := NewStore(db)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)

	records := []usage.Record{
		usageTestRecord("conc-1", 1, 10, "gpt-4o", now, 200, "done", 10, 5, 100),
		usageTestRecord("conc-2", 1, 10, "gpt-4o", now.Add(time.Second), 200, "done", 10, 5, 100),
		usageTestRecord("conc-3", 1, 10, "gpt-4o", now.Add(2*time.Second), 200, "done", 10, 5, 100),
	}
	require.NoError(t, s.InsertUsageLogs(ctx, records[:1])) // one already committed

	// newTestSchema pins the pool to one connection, which would serialize the
	// replays. Open a multi-connection pool scoped to the same schema so the
	// inserts truly interleave.
	var schema string
	require.NoError(t, db.QueryRowContext(ctx, `SELECT current_schema()`).Scan(&schema))
	multi, err := sql.Open("pgx", scopedPoolDSN(t, testDSN(t), schema))
	require.NoError(t, err)
	defer multi.Close()
	multi.SetMaxOpenConns(8)
	ms := NewStore(multi)

	const workers = 8
	var wg sync.WaitGroup
	results := make(chan int, workers)
	errs := make(chan error, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			n, err := ms.InsertUsageLogsMissing(ctx, records)
			if err != nil {
				errs <- err
				return
			}
			results <- n
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}
	close(results)
	total := 0
	for n := range results {
		total += n
	}
	assert.Equal(t, 2, total, "each missing row must be counted once across concurrent replays")

	var count int64
	require.NoError(t, db.QueryRowContext(ctx, `SELECT count(*) FROM usage_logs`).Scan(&count))
	assert.Equal(t, int64(3), count)
}

// TestUsageTimeseries_UserScopeNullChannelNoLeak guards the regression where
// the scope check skipped NULL-channel rows while the hourly upsert folds them
// into channel_id = 0: another user's channel-less traffic then leaked into a
// scoped user's historical buckets. The check must group NULL channels the
// same way the upsert does.
func TestUsageTimeseries_UserScopeNullChannelNoLeak(t *testing.T) {
	db := newTestSchema(t)
	s := NewStore(db)
	ctx := context.Background()

	currentHour := time.Now().UTC().Truncate(time.Hour)
	prevHour := currentHour.Add(-time.Hour)
	olderHour := currentHour.Add(-2 * time.Hour)

	require.NoError(t, s.InsertUsageLogs(ctx, []usage.Record{
		usageTestRecord("nc1", 1, 10, "gpt-4o", prevHour.Add(time.Minute), 200, "done", 10, 5, 100),
		usageTestRecord("nc2", 2, 0, "gpt-4o", prevHour.Add(2*time.Minute), 200, "done", 30, 15, 100), // NULL channel
		usageTestRecord("nc3", 3, 0, "gpt-4o", olderHour.Add(time.Minute), 200, "done", 7, 3, 100),    // NULL channel, exclusive hour
	}))
	require.NoError(t, s.AggregateUsageHourly(ctx, currentHour.Add(-2*time.Hour), currentHour))

	// User 1 shares the prevHour range with user 2's NULL-channel row. The
	// folded channel-0 bucket holds user 2's traffic, so the query must fall
	// back to detail and return only user 1's single request.
	points, err := s.UsageTimeseries(ctx, usage.TimeseriesQuery{
		Start: prevHour, End: currentHour, Interval: "hour", ScopeUserID: 1,
	})
	require.NoError(t, err)
	require.Len(t, points, 1)
	assert.Equal(t, int64(1), points[0].Requests, "must not leak the other user's NULL-channel traffic")
	assert.Equal(t, int64(10), points[0].PromptTokens)

	// User 3's own NULL-channel traffic in an hour nobody else used must still
	// be served by the hourly fast path. Delete the detail row after aggregating
	// so only usage_hourly can answer — proving the fast path is taken and counts
	// the folded channel-0 bucket rather than silently dropping it.
	_, err = db.ExecContext(ctx, `DELETE FROM usage_logs WHERE request_id = 'nc3'`)
	require.NoError(t, err)
	points, err = s.UsageTimeseries(ctx, usage.TimeseriesQuery{
		Start: olderHour, End: olderHour.Add(time.Hour), Interval: "hour", ScopeUserID: 3,
	})
	require.NoError(t, err)
	require.Len(t, points, 1)
	assert.Equal(t, int64(1), points[0].Requests, "own NULL-channel traffic must survive the fast path")
	assert.Equal(t, int64(7), points[0].PromptTokens)
}

// TestUsageHourly_GapStartDetectsMissingAndStale covers the permanent-hole
// regression: when aggregation fails longer than the rolling lookback (or
// across a restart), older hourly buckets go missing or stale. UsageHourlyGapStart
// must report the oldest disagreeing bucket so the aggregator can heal it, and
// return false once detail and hourly agree again.
func TestUsageHourly_GapStartDetectsMissingAndStale(t *testing.T) {
	db := newTestSchema(t)
	s := NewStore(db)
	ctx := context.Background()

	currentHour := time.Now().UTC().Truncate(time.Hour)
	h4 := currentHour.Add(-4 * time.Hour)
	h3 := currentHour.Add(-3 * time.Hour)
	h1 := currentHour.Add(-time.Hour)

	require.NoError(t, s.InsertUsageLogs(ctx, []usage.Record{
		usageTestRecord("gap4", 1, 10, "gpt-4o", h4.Add(time.Minute), 200, "done", 10, 5, 100),
		usageTestRecord("gap3", 1, 10, "gpt-4o", h3.Add(time.Minute), 200, "done", 10, 5, 100),
		usageTestRecord("gap1", 1, 10, "gpt-4o", h1.Add(time.Minute), 200, "done", 10, 5, 100),
	}))

	// Only the newest hour was aggregated; h3/h4 lie outside the 2h lookback
	// and would stay missing forever without startup catch-up.
	require.NoError(t, s.AggregateUsageHourly(ctx, h1, currentHour))

	gap, found, err := s.UsageHourlyGapStart(ctx, currentHour)
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, h4, gap.UTC(), "oldest missing bucket must be reported")

	// Healing the reported range (what the seeded aggregator does) fills both
	// holes; the overwrite upsert makes re-running safe.
	require.NoError(t, s.AggregateUsageHourly(ctx, gap, currentHour))
	_, found, err = s.UsageHourlyGapStart(ctx, currentHour)
	require.NoError(t, err)
	assert.False(t, found, "no gaps remain after healing")

	// A late record for an already-aggregated hour leaves the bucket stale
	// (undercounted). The count mismatch must be detected even though the
	// bucket exists, then healed by re-aggregation.
	require.NoError(t, s.InsertUsageLogs(ctx, []usage.Record{
		usageTestRecord("gap1-late", 1, 10, "gpt-4o", h1.Add(2*time.Minute), 200, "done", 1, 1, 50),
	}))
	gap, found, err = s.UsageHourlyGapStart(ctx, currentHour)
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, h1, gap.UTC(), "stale (undercounted) bucket must be detected")
	require.NoError(t, s.AggregateUsageHourly(ctx, gap, currentHour))
	_, found, err = s.UsageHourlyGapStart(ctx, currentHour)
	require.NoError(t, err)
	assert.False(t, found)
}

// scopedPoolDSN appends a search_path option so every pooled connection sees
// the test schema, in both URL and key/value DSN forms.
func scopedPoolDSN(t *testing.T, dsn, schema string) string {
	t.Helper()
	if strings.HasPrefix(dsn, "postgres://") || strings.HasPrefix(dsn, "postgresql://") {
		u, err := url.Parse(dsn)
		require.NoError(t, err)
		q := u.Query()
		q.Set("options", "-c search_path="+schema)
		// pgx does not decode '+' back to space in query values.
		u.RawQuery = strings.ReplaceAll(q.Encode(), "+", "%20")
		return u.String()
	}
	return dsn + " options='-c search_path=" + schema + "'"
}

// TestUsageDefaultPartition_ExpiredRowsDeleted: rows outside every month
// partition land in usage_logs_default, which is never dropped; retain_days
// must still expire them row by row at the same cutoff.
func TestUsageDefaultPartition_ExpiredRowsDeleted(t *testing.T) {
	db := newTestSchema(t)
	s := NewStore(db)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)

	// Migrations create only the DEFAULT partition, so both rows land there.
	old := now.AddDate(0, -5, 0)
	require.NoError(t, s.InsertUsageLogs(ctx, []usage.Record{
		usageTestRecord("def-old", 1, 1, "m", old, 200, "done", 1, 1, 1),
		usageTestRecord("def-new", 1, 1, "m", now, 200, "done", 1, 1, 1),
	}))
	var inDefault int64
	require.NoError(t, db.QueryRowContext(ctx, `SELECT count(*) FROM usage_logs_default`).Scan(&inDefault))
	require.Equal(t, int64(2), inDefault)

	deleted, err := s.DeleteExpiredDefaultUsageLogs(ctx, now.AddDate(0, 0, -90))
	require.NoError(t, err)
	assert.Equal(t, int64(1), deleted)

	require.NoError(t, db.QueryRowContext(ctx, `SELECT count(*) FROM usage_logs_default`).Scan(&inDefault))
	assert.Equal(t, int64(1), inDefault)
	var kept int64
	require.NoError(t, db.QueryRowContext(ctx, `SELECT count(*) FROM usage_logs WHERE request_id = 'def-new'`).Scan(&kept))
	assert.Equal(t, int64(1), kept)
}

func TestDeleteExpiredUsageHourly(t *testing.T) {
	db := newTestSchema(t)
	s := NewStore(db)
	ctx := context.Background()

	currentHour := time.Now().UTC().Truncate(time.Hour)
	old := currentHour.Add(-200 * 24 * time.Hour)
	recent := currentHour.Add(-2 * time.Hour)

	require.NoError(t, s.InsertUsageLogs(ctx, []usage.Record{
		usageTestRecord("hourly-old", 1, 10, "gpt-4o", old.Add(time.Minute), 200, "done", 10, 5, 100),
		usageTestRecord("hourly-recent", 1, 10, "gpt-4o", recent.Add(time.Minute), 200, "done", 10, 5, 100),
	}))
	require.NoError(t, s.AggregateUsageHourly(ctx, old, recent.Add(time.Hour)))

	var before int64
	require.NoError(t, db.QueryRowContext(ctx, `SELECT count(*) FROM usage_hourly`).Scan(&before))
	require.Equal(t, int64(2), before)

	// Cutoff between the two buckets removes only the old one.
	cutoff := currentHour.AddDate(0, 0, -90)
	deleted, err := s.DeleteExpiredUsageHourly(ctx, cutoff)
	require.NoError(t, err)
	assert.Equal(t, int64(1), deleted)

	var remaining int64
	require.NoError(t, db.QueryRowContext(ctx, `SELECT count(*) FROM usage_hourly WHERE bucket >= $1`, cutoff.UTC()).Scan(&remaining))
	assert.Equal(t, int64(1), remaining, "the recent bucket must survive")

	// With the source rows also gone, gap detection must not resurrect the
	// deleted bucket. usage_logs for the old hour is deleted here to mirror
	// what the partition drop does before the hourly prune runs.
	_, err = s.DeleteExpiredDefaultUsageLogs(ctx, cutoff)
	require.NoError(t, err)

	_, found, err := s.UsageHourlyGapStart(ctx, currentHour)
	require.NoError(t, err)
	assert.False(t, found, "a pruned hourly bucket whose rows are also gone is not a gap")
}

// TestDeleteExpiredUsageHourly_KeepsCutoffMonth pins the cleanup granularity:
// usage_logs partitions are dropped a whole month at a time, so a bucket in
// the cutoff month whose rows live in a surviving partition must be kept.
// Before the month-aligned fix this case deleted the bucket, and gap detection
// then re-aggregated the month on the next startup.
func TestDeleteExpiredUsageHourly_KeepsCutoffMonth(t *testing.T) {
	db := newTestSchema(t)
	s := NewStore(db)
	ctx := context.Background()

	// Give the cutoff month a real partition so its rows do not land in
	// DEFAULT (where per-row retention uses the day-level cutoff).
	cutoff := time.Date(2026, 9, 6, 0, 0, 0, 0, time.UTC)
	require.NoError(t, s.EnsureUsagePartitions(ctx, cutoff, 1))

	earlier := time.Date(2026, 9, 1, 10, 0, 0, 0, time.UTC) // same month, before cutoff
	require.NoError(t, s.InsertUsageLogs(ctx, []usage.Record{
		usageTestRecord("cutoff-month", 1, 1, "m", earlier, 200, "done", 1, 1, 1),
	}))
	require.NoError(t, s.AggregateUsageHourly(ctx, earlier, earlier.Add(time.Hour)))

	// Run the same three steps Cleanup performs, in order.
	_, err := s.DropUsagePartitionsBefore(ctx, cutoff)
	require.NoError(t, err)
	_, err = s.DeleteExpiredDefaultUsageLogs(ctx, cutoff)
	require.NoError(t, err)
	deleted, err := s.DeleteExpiredUsageHourly(ctx, cutoff)
	require.NoError(t, err)
	assert.Zero(t, deleted, "a bucket in the cutoff month belongs to a surviving partition")

	var hourly int
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT count(*) FROM usage_hourly WHERE bucket = $1`, earlier.Truncate(time.Hour)).Scan(&hourly))
	assert.Equal(t, 1, hourly, "the bucket must survive cleanup")

	_, found, err := s.UsageHourlyGapStart(ctx, earlier.Add(2*time.Hour))
	require.NoError(t, err)
	assert.False(t, found, "no gap may be reported for a retained bucket")
}

// TestDeleteExpiredUsageHourly_NonUTCSessionTimezone verifies that the month
// alignment stays in UTC even when the PostgreSQL session TimeZone is not UTC.
// Two-argument date_trunc('month', timestamptz) would truncate in the session
// zone and leave buckets behind in dropped UTC monthly partitions.
func TestDeleteExpiredUsageHourly_NonUTCSessionTimezone(t *testing.T) {
	db := newTestSchema(t)
	s := NewStore(db)
	ctx := context.Background()

	// Switch the session timezone to UTC+8.
	_, err := db.ExecContext(ctx, `SET TIME ZONE 'Asia/Shanghai'`)
	require.NoError(t, err)

	// 2026-08-31 20:00Z is 2026-09-01 04:00+08 in Asia/Shanghai, so a session-
	// zone truncation of 2026-09-06Z would spare it even though the UTC
	// August partition (upper bound 2026-09-01Z) is dropped.
	lateAugUTC := time.Date(2026, 8, 31, 20, 0, 0, 0, time.UTC)
	earlySepUTC := time.Date(2026, 9, 1, 2, 0, 0, 0, time.UTC)
	cutoff := time.Date(2026, 9, 6, 0, 0, 0, 0, time.UTC)

	require.NoError(t, s.EnsureUsagePartitions(ctx, lateAugUTC, 2))
	require.NoError(t, s.InsertUsageLogs(ctx, []usage.Record{
		usageTestRecord("tz-aug", 1, 1, "m", lateAugUTC, 200, "done", 1, 1, 1),
		usageTestRecord("tz-sep", 1, 1, "m", earlySepUTC, 200, "done", 1, 1, 1),
	}))
	require.NoError(t, s.AggregateUsageHourly(ctx, lateAugUTC, earlySepUTC.Add(time.Hour)))

	dropped, err := s.DropUsagePartitionsBefore(ctx, cutoff)
	require.NoError(t, err)
	assert.Contains(t, dropped, "usage_logs_2026_08")

	deleted, err := s.DeleteExpiredUsageHourly(ctx, cutoff)
	require.NoError(t, err)
	assert.Equal(t, int64(1), deleted, "only the UTC August bucket should be removed")

	var augCount, sepCount int
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT count(*) FROM usage_hourly WHERE bucket = $1`, lateAugUTC).Scan(&augCount))
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT count(*) FROM usage_hourly WHERE bucket = $1`, earlySepUTC).Scan(&sepCount))
	assert.Equal(t, 0, augCount, "late-August UTC bucket belongs to the dropped partition")
	assert.Equal(t, 1, sepCount, "early-September UTC bucket belongs to the surviving partition")
}
