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
  status_code, error_code, end_reason, latency_ms, first_token_ms,
  retry_count, upstream_error, created_at)`

// usageInsertArgs flattens records into one argument list, mapping optional
// fields to NULL so averages are not skewed by zero placeholders.
func usageInsertArgs(records []usage.Record, startParam int) ([]any, string) {
	args := make([]any, 0, len(records)*19)
	var rows []string
	for i, rec := range records {
		base := startParam + i*19
		placeholders := make([]string, 19)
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
			rec.StatusCode, nullString(rec.ErrorCode), nullString(rec.EndReason),
			rec.LatencyMs, firstToken, rec.RetryCount, nullString(rec.UpstreamError),
			rec.CreatedAt.UTC(),
		)
	}
	return args, strings.Join(rows, ",")
}

// InsertUsageLogs writes a batch of usage records in one statement.
func (s *Store) InsertUsageLogs(ctx context.Context, records []usage.Record) error {
	if len(records) == 0 {
		return nil
	}
	args, rows := usageInsertArgs(records, 1)
	q := `INSERT INTO usage_logs ` + usageInsertColumns + ` VALUES ` + rows
	if _, err := s.db.ExecContext(ctx, q, args...); err != nil {
		return fmt.Errorf("insert usage logs: %w", err)
	}
	return nil
}

// InsertUsageLogsMissing inserts only records whose request_id is not present
// in usage_logs, deduplicating both against the table and within the batch.
// It returns the number of rows actually inserted.
func (s *Store) InsertUsageLogsMissing(ctx context.Context, records []usage.Record) (int, error) {
	if len(records) == 0 {
		return 0, nil
	}

	seen := make(map[string]bool, len(records))
	unique := make([]usage.Record, 0, len(records))
	for _, rec := range records {
		if seen[rec.RequestID] {
			continue
		}
		seen[rec.RequestID] = true
		unique = append(unique, rec)
	}

	ids := make([]string, len(unique))
	idArgs := make([]any, len(unique))
	for i, rec := range unique {
		ids[i] = fmt.Sprintf("$%d", i+1)
		idArgs[i] = rec.RequestID
	}

	// Bound the existence check to the batch's time range so partition
	// pruning applies; request IDs are UUIDs, collisions across ranges are
	// not a practical concern.
	minCreated, maxCreated := unique[0].CreatedAt, unique[0].CreatedAt
	for _, rec := range unique[1:] {
		if rec.CreatedAt.Before(minCreated) {
			minCreated = rec.CreatedAt
		}
		if rec.CreatedAt.After(maxCreated) {
			maxCreated = rec.CreatedAt
		}
	}
	fromParam := len(unique) + 1
	toParam := len(unique) + 2
	idArgs = append(idArgs, minCreated.UTC().Add(-time.Hour), maxCreated.UTC().Add(time.Hour))

	existing := make(map[string]bool)
	q := fmt.Sprintf(`SELECT DISTINCT request_id FROM usage_logs
WHERE request_id IN (%s) AND created_at >= $%d AND created_at < $%d`,
		strings.Join(ids, ","), fromParam, toParam)
	if err := s.collectExistingRequestIDs(ctx, q, idArgs, existing); err != nil {
		return 0, err
	}

	missing := make([]usage.Record, 0, len(unique))
	for _, rec := range unique {
		if !existing[rec.RequestID] {
			missing = append(missing, rec)
		}
	}
	if err := s.InsertUsageLogs(ctx, missing); err != nil {
		return 0, err
	}
	return len(missing), nil
}

func (s *Store) collectExistingRequestIDs(ctx context.Context, q string, args []any, existing map[string]bool) error {
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return fmt.Errorf("check existing usage logs: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return err
		}
		existing[id] = true
	}
	return rows.Err()
}

// AggregateUsageHourly rolls [from, to) of usage_logs into usage_hourly with
// an overwrite upsert, so re-running the window corrects late data instead of
// double-counting.
func (s *Store) AggregateUsageHourly(ctx context.Context, from, to time.Time) error {
	// date_trunc on timestamptz follows the session timezone; pin UTC so
	// buckets are stable regardless of server settings.
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("aggregate usage hourly conn: %w", err)
	}
	defer func() { _ = conn.Close() }()
	if _, err := conn.ExecContext(ctx, `SET timezone = 'UTC'`); err != nil {
		return fmt.Errorf("aggregate usage hourly timezone: %w", err)
	}
	q := `
INSERT INTO usage_hourly (
  bucket, model, channel_id, entry_protocol, kind,
  requests, prompt_tokens, completion_tokens, errors, latency_sum_ms, latency_count
)
SELECT
  date_trunc('hour', created_at) AS bucket,
  model, coalesce(channel_id, 0), entry_protocol, kind,
  count(*),
  coalesce(sum(prompt_tokens), 0),
  coalesce(sum(completion_tokens), 0),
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
  errors            = EXCLUDED.errors,
  latency_sum_ms    = EXCLUDED.latency_sum_ms,
  latency_count     = EXCLUDED.latency_count`
	if _, err := conn.ExecContext(ctx, q, from.UTC(), to.UTC()); err != nil {
		return fmt.Errorf("aggregate usage hourly: %w", err)
	}
	return nil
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
