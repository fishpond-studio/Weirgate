package postgres

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"github.com/fishpond-studio/Weirgate/internal/usage"
)

// usageErrorPredicate is the single source of truth for the error semantics:
// HTTP >= 400 or a stream that ended in error/incomplete. client_gone is not
// an error even though its transport-level status is 499.
const usageErrorPredicate = `(end_reason IS DISTINCT FROM 'client_gone' AND (status_code >= 400 OR end_reason IN ('error', 'incomplete')))`

const usageInsertColumns = `(request_id, user_id, token_id, channel_id, entry_protocol, kind,
  model, upstream_model, is_stream, prompt_tokens, completion_tokens,
  cache_read_tokens, cache_write_tokens,
  status_code, error_code, end_reason, latency_ms, first_token_ms,
  retry_count, upstream_error, created_at)`

const usageInsertFieldCount = 21

// usageInsertArgs flattens records into one argument list, mapping optional
// fields to NULL so averages are not skewed by zero placeholders.
func usageInsertArgs(records []usage.Record, startParam int) ([]any, string) {
	args := make([]any, 0, len(records)*usageInsertFieldCount)
	var rows []string
	for i, rec := range records {
		base := startParam + i*usageInsertFieldCount
		placeholders := make([]string, usageInsertFieldCount)
		for j := range placeholders {
			placeholders[j] = fmt.Sprintf("$%d", base+j)
		}
		rows = append(rows, "("+strings.Join(placeholders, ",")+")")

		var firstToken any
		if rec.IsStream {
			firstToken = rec.FirstTokenMs
		}
		args = append(args,
			rec.RequestID, rec.UserID, nullInt64(rec.TokenID), nullInt64(rec.ChannelID),
			rec.EntryProtocol, rec.Kind, rec.Model, nullString(rec.UpstreamModel),
			rec.IsStream, rec.PromptTokens, rec.CompletionTokens,
			rec.CacheReadTokens, rec.CacheWriteTokens,
			rec.StatusCode, nullString(rec.ErrorCode), nullString(rec.EndReason),
			rec.LatencyMs, firstToken, rec.RetryCount, nullString(rec.UpstreamError),
			rec.CreatedAt.UTC(),
		)
	}
	return args, strings.Join(rows, ",")
}

// usageConflictClause makes writes idempotent against the unique index from
// migration 0003: a retry after "committed but the response timed out", or a
// concurrent fallback replay, must not double-count.
const usageConflictClause = ` ON CONFLICT (request_id, created_at) DO NOTHING`

// InsertUsageLogs writes a batch of usage records in one statement. Re-inserting
// an already-committed batch is a no-op, so insertWithRetry is safe to retry.
func (s *Store) InsertUsageLogs(ctx context.Context, records []usage.Record) error {
	if len(records) == 0 {
		return nil
	}
	args, rows := usageInsertArgs(records, 1)
	q := `INSERT INTO usage_logs ` + usageInsertColumns + ` VALUES ` + rows + usageConflictClause
	if _, err := s.db.ExecContext(ctx, q, args...); err != nil {
		return fmt.Errorf("insert usage logs: %w", err)
	}
	return nil
}

// InsertUsageLogsMissing inserts records whose (request_id, created_at) is not
// already present, atomically via ON CONFLICT DO NOTHING so concurrent replays
// across instances cannot double-count. It returns the number of rows actually
// inserted.
func (s *Store) InsertUsageLogsMissing(ctx context.Context, records []usage.Record) (int, error) {
	if len(records) == 0 {
		return 0, nil
	}

	// ON CONFLICT does not resolve duplicates within a single INSERT statement,
	// so collapse repeats of the conflict key first. The key must match the
	// index exactly — (request_id, created_at), not request_id alone — or rows
	// that differ only in created_at would be silently dropped. Microsecond
	// precision mirrors PG timestamptz, so Go-side keys agree with the index.
	type conflictKey struct {
		requestID     string
		createdMicros int64
	}
	seen := make(map[conflictKey]bool, len(records))
	unique := make([]usage.Record, 0, len(records))
	for _, rec := range records {
		key := conflictKey{rec.RequestID, rec.CreatedAt.UnixMicro()}
		if seen[key] {
			continue
		}
		seen[key] = true
		unique = append(unique, rec)
	}

	args, rows := usageInsertArgs(unique, 1)
	q := `INSERT INTO usage_logs ` + usageInsertColumns + ` VALUES ` + rows + usageConflictClause
	res, err := s.db.ExecContext(ctx, q, args...)
	if err != nil {
		return 0, fmt.Errorf("insert usage logs missing: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("insert usage logs missing rows affected: %w", err)
	}
	return int(n), nil
}

// AggregateUsageHourly rolls [from, to) of usage_logs into usage_hourly with
// an overwrite upsert, so re-running the window corrects late data instead of
// double-counting.
func (s *Store) AggregateUsageHourly(ctx context.Context, from, to time.Time) error {
	// The three-argument date_trunc pins UTC inside the expression: a session
	// SET timezone would leak into the pool (pgx stdlib does not reset GUCs on
	// connection reuse).
	q := `
INSERT INTO usage_hourly (
  bucket, model, channel_id, entry_protocol, kind,
  requests, prompt_tokens, completion_tokens, cache_read_tokens, cache_write_tokens,
  errors, latency_sum_ms, latency_count
)
SELECT
  date_trunc('hour', created_at, 'UTC') AS bucket,
  model, coalesce(channel_id, 0), entry_protocol, kind,
  count(*),
  coalesce(sum(prompt_tokens), 0),
  coalesce(sum(completion_tokens), 0),
  coalesce(sum(cache_read_tokens), 0),
  coalesce(sum(cache_write_tokens), 0),
  count(*) FILTER (WHERE ` + usageErrorPredicate + `),
  coalesce(sum(latency_ms), 0),
  count(latency_ms)
FROM usage_logs
WHERE created_at >= $1 AND created_at < $2
GROUP BY 1, 2, 3, 4, 5
ON CONFLICT (bucket, model, channel_id, entry_protocol, kind) DO UPDATE SET
  requests          = EXCLUDED.requests,
  prompt_tokens     = EXCLUDED.prompt_tokens,
  completion_tokens = EXCLUDED.completion_tokens,
  cache_read_tokens = EXCLUDED.cache_read_tokens,
  cache_write_tokens = EXCLUDED.cache_write_tokens,
  errors            = EXCLUDED.errors,
  latency_sum_ms    = EXCLUDED.latency_sum_ms,
  latency_count     = EXCLUDED.latency_count`
	if _, err := s.db.ExecContext(ctx, q, from.UTC(), to.UTC()); err != nil {
		return fmt.Errorf("aggregate usage hourly: %w", err)
	}
	return nil
}

// UsageHourlyGapStart finds the oldest whole-hour bucket before `before`
// whose usage_hourly request total disagrees with usage_logs — either the
// bucket is missing entirely or it is stale because aggregation failed after
// late records arrived. The current (incomplete) hour is excluded by the
// caller passing the truncated hour as `before`. Read-only: it only locates
// the gap; the aggregator's overwrite upsert does the healing.
func (s *Store) UsageHourlyGapStart(ctx context.Context, before time.Time) (time.Time, bool, error) {
	var gap sql.NullTime
	err := s.db.QueryRowContext(ctx, `
SELECT min(l.h)
FROM (
  SELECT date_trunc('hour', created_at, 'UTC') AS h, count(*) AS c
  FROM usage_logs
  WHERE created_at < $1
  GROUP BY 1
) l
LEFT JOIN (
  SELECT bucket, sum(requests) AS r FROM usage_hourly GROUP BY bucket
) u ON u.bucket = l.h
WHERE u.bucket IS NULL OR u.r <> l.c`, before.UTC()).Scan(&gap)
	if err != nil {
		return time.Time{}, false, fmt.Errorf("usage hourly gap start: %w", err)
	}
	if !gap.Valid {
		return time.Time{}, false, nil
	}
	return gap.Time.UTC(), true, nil
}

// UsageByChannelModel aggregates requests and tokens per (channel, model)
// over [from, to) for the usage_percent snapshot.
func (s *Store) UsageByChannelModel(ctx context.Context, from, to time.Time) ([]usage.ChannelModelUsage, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT channel_id, model, count(*), coalesce(sum(prompt_tokens + completion_tokens), 0)
FROM usage_logs
WHERE created_at >= $1 AND created_at < $2 AND channel_id IS NOT NULL
GROUP BY channel_id, model`, from.UTC(), to.UTC())
	if err != nil {
		return nil, fmt.Errorf("usage by channel/model: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []usage.ChannelModelUsage
	for rows.Next() {
		var row usage.ChannelModelUsage
		if err := rows.Scan(&row.ChannelID, &row.Model, &row.Requests, &row.Tokens); err != nil {
			return nil, err
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

// ChannelUsageStats aggregates request/error counts per channel since a
// timestamp, for the health snapshot.
func (s *Store) ChannelUsageStats(ctx context.Context, since time.Time) ([]usage.ChannelStats, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT channel_id, count(*), count(*) FILTER (WHERE `+usageErrorPredicate+`)
FROM usage_logs
WHERE created_at >= $1 AND channel_id IS NOT NULL
GROUP BY channel_id`, since.UTC())
	if err != nil {
		return nil, fmt.Errorf("channel usage stats: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []usage.ChannelStats
	for rows.Next() {
		var row usage.ChannelStats
		if err := rows.Scan(&row.ChannelID, &row.Requests, &row.Errors); err != nil {
			return nil, err
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

func nullInt64(v int64) any {
	if v == 0 {
		return nil
	}
	return v
}

// scanUsageLog reads one detail row with its nullable columns.
func scanUsageLog(scan func(dest ...any) error) (usage.Log, error) {
	var row usage.Log
	var tokenID, channelID sql.NullInt64
	var upstreamModel, errorCode, endReason, upstreamError sql.NullString
	var latencyMs, firstTokenMs sql.NullInt32
	err := scan(
		&row.ID, &row.RequestID, &row.UserID, &tokenID, &channelID,
		&row.EntryProtocol, &row.Kind, &row.Model, &upstreamModel,
		&row.IsStream, &row.PromptTokens, &row.CompletionTokens,
		&row.CacheReadTokens, &row.CacheWriteTokens,
		&row.StatusCode, &errorCode, &endReason, &latencyMs, &firstTokenMs,
		&row.RetryCount, &upstreamError, &row.CreatedAt,
	)
	if err != nil {
		return usage.Log{}, err
	}
	if tokenID.Valid {
		row.TokenID = &tokenID.Int64
	}
	if channelID.Valid {
		row.ChannelID = &channelID.Int64
	}
	if upstreamModel.Valid {
		row.UpstreamModel = &upstreamModel.String
	}
	if errorCode.Valid {
		row.ErrorCode = &errorCode.String
	}
	if endReason.Valid {
		row.EndReason = &endReason.String
	}
	if upstreamError.Valid {
		row.UpstreamError = &upstreamError.String
	}
	if latencyMs.Valid {
		v := int(latencyMs.Int32)
		row.LatencyMs = &v
	}
	if firstTokenMs.Valid {
		v := int(firstTokenMs.Int32)
		row.FirstTokenMs = &v
	}
	return row, nil
}
