package postgres

import (
	"context"
	"database/sql"
	"fmt"
	"sort"
	"time"

	"github.com/fishpond-studio/Weirgate/internal/usage"
)

// usageGroupColumns whitelists group_by values to fixed column expressions,
// so client input never reaches SQL text.
var usageGroupColumns = map[string]string{
	"model":          "model",
	"channel":        "coalesce(channel_id, 0)::text",
	"user":           "user_id::text",
	"entry_protocol": "entry_protocol",
	"kind":           "kind",
}

// UsageSummary returns overall totals and per-group aggregates from the
// detail table. Ranges are capped at 31 days by the handler.
func (s *Store) UsageSummary(ctx context.Context, q usage.SummaryQuery) (*usage.SummaryResult, error) {
	col, ok := usageGroupColumns[q.GroupBy]
	if !ok {
		return nil, usage.ErrInvalidGroupBy
	}

	const aggSelect = `count(*),
  coalesce(sum(prompt_tokens), 0),
  coalesce(sum(completion_tokens), 0),
  coalesce(sum(cache_read_tokens), 0),
  coalesce(sum(cache_write_tokens), 0),
  count(*) FILTER (WHERE ` + usageErrorPredicate + `),
  coalesce(avg(latency_ms), 0)`

	result := &usage.SummaryResult{}
	err := s.db.QueryRowContext(ctx, `
SELECT `+aggSelect+`
FROM usage_logs
WHERE created_at >= $1 AND created_at < $2 AND ($3 = 0 OR user_id = $3)`,
		q.Start.UTC(), q.End.UTC(), q.ScopeUserID,
	).Scan(&result.Total.Requests, &result.Total.PromptTokens, &result.Total.CompletionTokens,
		&result.Total.CacheReadTokens, &result.Total.CacheWriteTokens,
		&result.Total.Errors, &result.Total.AvgLatencyMs)
	if err != nil {
		return nil, fmt.Errorf("usage summary total: %w", err)
	}

	groupQuery := fmt.Sprintf(`
SELECT %s AS key, %s
FROM usage_logs
WHERE created_at >= $1 AND created_at < $2 AND ($3 = 0 OR user_id = $3)
GROUP BY %s
ORDER BY count(*) DESC, key ASC
LIMIT 100`, col, aggSelect, col)

	rows, err := s.db.QueryContext(ctx, groupQuery, q.Start.UTC(), q.End.UTC(), q.ScopeUserID)
	if err != nil {
		return nil, fmt.Errorf("usage summary groups: %w", err)
	}
	defer func() { _ = rows.Close() }()

	result.Items = make([]usage.SummaryItem, 0)
	for rows.Next() {
		var item usage.SummaryItem
		if err := rows.Scan(&item.Key, &item.Requests, &item.PromptTokens, &item.CompletionTokens,
			&item.CacheReadTokens, &item.CacheWriteTokens, &item.Errors, &item.AvgLatencyMs); err != nil {
			return nil, err
		}
		result.Items = append(result.Items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return result, nil
}

// UsageTimeseries serves completed buckets from usage_hourly and the current
// (incomplete) bucket from usage_logs, merging both by bucket.
func (s *Store) UsageTimeseries(ctx context.Context, q usage.TimeseriesQuery) ([]usage.TimeseriesPoint, error) {
	var trunc time.Duration
	switch q.Interval {
	case "hour":
		trunc = time.Hour
	case "day":
		trunc = 24 * time.Hour
	default:
		return nil, usage.ErrInvalidInterval
	}

	now := time.Now().UTC()
	currentBucket := now.Truncate(trunc)
	// Buckets stay midnight-aligned UTC via the three-argument date_trunc;
	// a session SET timezone would leak into the pool (pgx stdlib does not
	// reset GUCs on connection reuse).

	type accum struct {
		requests, prompt, completion, errors, latencySum, latencyCount int64
	}
	merged := make(map[time.Time]*accum)
	add := func(bucket time.Time, requests, prompt, completion, errors, latencySum, latencyCount int64) {
		bucket = bucket.UTC()
		item := merged[bucket]
		if item == nil {
			item = &accum{}
			merged[bucket] = item
		}
		item.requests += requests
		item.prompt += prompt
		item.completion += completion
		item.errors += errors
		item.latencySum += latencySum
		item.latencyCount += latencyCount
	}

	// Historical part: [start, min(end, currentBucket)) from usage_hourly.
	//
	// usage_hourly carries no user dimension. For a user-scoped query the
	// historical part is only exact when every channel in range was used by
	// that user alone; otherwise fall back to the detail table for the whole
	// range. Shared channels are the common case, so correctness wins over
	// the pre-aggregation fast path here.
	//
	// NULL-channel rows are folded into channel_id = 0 by the hourly upsert,
	// so the check must group them the same way (coalesce to 0) instead of
	// skipping them; otherwise another user's channel-less traffic would leak
	// into this user's historical buckets.
	histEnd := q.End
	if histEnd.After(currentBucket) {
		histEnd = currentBucket
	}
	useHourly := q.ScopeUserID == 0
	if q.ScopeUserID != 0 && q.Start.Before(histEnd) {
		var shared int64
		err := s.db.QueryRowContext(ctx, `
SELECT count(*) FROM (
  SELECT coalesce(channel_id, 0) AS ch FROM usage_logs
  WHERE created_at >= $1 AND created_at < $2
    AND ($3 = '' OR model = $3)
    AND ($4 = 0 OR channel_id = $4)
  GROUP BY 1
  HAVING count(DISTINCT user_id) > 1 OR bool_or(user_id <> $5)
) mixed`, q.Start.UTC(), histEnd.UTC(), q.Model, q.ChannelID, q.ScopeUserID).Scan(&shared)
		if err != nil {
			return nil, fmt.Errorf("usage timeseries scope check: %w", err)
		}
		useHourly = shared == 0
	}
	if !useHourly {
		histEnd = q.Start
	}
	if q.Start.Before(histEnd) {
		hourlyTrunc := "hour"
		if q.Interval == "day" {
			hourlyTrunc = "day"
		}
		histQuery := fmt.Sprintf(`
SELECT date_trunc('%s', bucket, 'UTC') AS b,
  coalesce(sum(requests), 0), coalesce(sum(prompt_tokens), 0), coalesce(sum(completion_tokens), 0),
  coalesce(sum(errors), 0), coalesce(sum(latency_sum_ms), 0), coalesce(sum(latency_count), 0)
FROM usage_hourly
WHERE bucket >= $1 AND bucket < $2
  AND ($3 = '' OR model = $3)
  AND ($4 = 0 OR channel_id = $4)
GROUP BY 1`, hourlyTrunc)
		if err := collectTimeseriesRows(ctx, s.db, histQuery,
			[]any{q.Start.UTC(), histEnd.UTC(), q.Model, q.ChannelID}, add); err != nil {
			return nil, fmt.Errorf("usage timeseries hourly: %w", err)
		}
	}

	// Current bucket: [max(start, currentBucket), end) from usage_logs.
	liveStart := q.Start
	if useHourly && liveStart.Before(currentBucket) {
		liveStart = currentBucket
	}
	if liveStart.Before(q.End) {
		liveQuery := fmt.Sprintf(`
SELECT date_trunc('%s', created_at, 'UTC') AS b,
  count(*), coalesce(sum(prompt_tokens), 0), coalesce(sum(completion_tokens), 0),
  count(*) FILTER (WHERE %s), coalesce(sum(latency_ms), 0), count(latency_ms)
FROM usage_logs
WHERE created_at >= $1 AND created_at < $2
  AND ($3 = '' OR model = $3)
  AND ($4 = 0 OR channel_id = $4)
  AND ($5 = 0 OR user_id = $5)
GROUP BY 1`, q.Interval, usageErrorPredicate)
		if err := collectTimeseriesRows(ctx, s.db, liveQuery,
			[]any{liveStart.UTC(), q.End.UTC(), q.Model, q.ChannelID, q.ScopeUserID}, add); err != nil {
			return nil, fmt.Errorf("usage timeseries live: %w", err)
		}
	}

	out := make([]usage.TimeseriesPoint, 0, len(merged))
	for bucket, item := range merged {
		point := usage.TimeseriesPoint{
			Bucket:           bucket,
			Requests:         item.requests,
			PromptTokens:     item.prompt,
			CompletionTokens: item.completion,
			Errors:           item.errors,
		}
		if item.latencyCount > 0 {
			point.AvgLatencyMs = float64(item.latencySum) / float64(item.latencyCount)
		}
		out = append(out, point)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Bucket.Before(out[j].Bucket) })
	return out, nil
}

// collectTimeseriesRows runs one bucketed aggregate query and feeds each row
// into add.
func collectTimeseriesRows(
	ctx context.Context, db *sql.DB, q string, args []any,
	add func(bucket time.Time, requests, prompt, completion, errors, latencySum, latencyCount int64),
) error {
	rows, err := db.QueryContext(ctx, q, args...)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var bucket time.Time
		var requests, prompt, completion, errors, latencySum, latencyCount int64
		if err := rows.Scan(&bucket, &requests, &prompt, &completion, &errors, &latencySum, &latencyCount); err != nil {
			return err
		}
		add(bucket, requests, prompt, completion, errors, latencySum, latencyCount)
	}
	return rows.Err()
}

// UsageLogs returns one page of detail rows plus the total count under the
// same filter.
func (s *Store) UsageLogs(ctx context.Context, f usage.LogFilter) ([]usage.Log, int64, error) {
	where := `created_at >= $1 AND created_at < $2 AND ($3 = 0 OR user_id = $3)
  AND ($4 = '' OR request_id = $4)
  AND ($5 = '' OR model = $5)
  AND ($6 = 0 OR channel_id = $6)`
	switch f.Status {
	case "", "all":
	case "error":
		where += ` AND ` + usageErrorPredicate
	case "success":
		where += ` AND NOT ` + usageErrorPredicate
	default:
		return nil, 0, fmt.Errorf("invalid status filter %q", f.Status)
	}
	args := []any{f.Start.UTC(), f.End.UTC(), f.ScopeUserID, f.RequestID, f.Model, f.ChannelID}

	var total int64
	if err := s.db.QueryRowContext(ctx,
		`SELECT count(*) FROM usage_logs WHERE `+where, args...,
	).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("count usage logs: %w", err)
	}

	page := f.Page
	if page < 1 {
		page = 1
	}
	size := f.PageSize
	if size < 1 {
		size = 100
	}
	listArgs := append(append([]any{}, args...), size, (page-1)*size)
	rows, err := s.db.QueryContext(ctx, `
SELECT id, request_id, user_id, token_id, channel_id, entry_protocol, kind, model, upstream_model,
       is_stream, prompt_tokens, completion_tokens, cache_read_tokens, cache_write_tokens,
       status_code, error_code, end_reason, latency_ms, first_token_ms, retry_count, upstream_error, created_at
FROM usage_logs
WHERE `+where+`
ORDER BY created_at DESC, id DESC
LIMIT $7 OFFSET $8`, listArgs...)
	if err != nil {
		return nil, 0, fmt.Errorf("query usage logs: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := make([]usage.Log, 0)
	for rows.Next() {
		row, err := scanUsageLog(rows.Scan)
		if err != nil {
			return nil, 0, err
		}
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	return out, total, nil
}
