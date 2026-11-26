package postgres

import (
	"context"
	"fmt"
	"time"

	"github.com/fishpond-studio/Weirgate/internal/usage"
)

const analysisAggSelect = `count(*),
  coalesce(sum(prompt_tokens), 0),
  coalesce(sum(completion_tokens), 0),
  coalesce(sum(cache_read_tokens), 0),
  coalesce(sum(cache_write_tokens), 0),
  count(*) FILTER (WHERE ` + usageErrorPredicate + `),
  coalesce(sum(latency_ms), 0),
  count(latency_ms)`

// UsageAnalysis aggregates [start, end) from the detail table: overall totals
// plus per-model rows, with latency sums for throughput derivation.
func (s *Store) UsageAnalysis(ctx context.Context, start, end time.Time) (*usage.AnalysisResult, error) {
	result := &usage.AnalysisResult{}
	err := s.db.QueryRowContext(ctx, `
SELECT `+analysisAggSelect+`
FROM usage_logs
WHERE created_at >= $1 AND created_at < $2`,
		start.UTC(), end.UTC(),
	).Scan(&result.Total.Requests, &result.Total.PromptTokens, &result.Total.CompletionTokens,
		&result.Total.CacheReadTokens, &result.Total.CacheWriteTokens, &result.Total.Errors,
		&result.Total.LatencySumMs, &result.Total.LatencyCount)
	if err != nil {
		return nil, fmt.Errorf("usage analysis total: %w", err)
	}

	rows, err := s.db.QueryContext(ctx, `
SELECT model, `+analysisAggSelect+`
FROM usage_logs
WHERE created_at >= $1 AND created_at < $2
GROUP BY model
ORDER BY count(*) DESC, model ASC
LIMIT 100`, start.UTC(), end.UTC())
	if err != nil {
		return nil, fmt.Errorf("usage analysis groups: %w", err)
	}
	defer func() { _ = rows.Close() }()

	result.Items = make([]usage.AnalysisRow, 0)
	for rows.Next() {
		var row usage.AnalysisRow
		if err := rows.Scan(&row.Key, &row.Requests, &row.PromptTokens, &row.CompletionTokens,
			&row.CacheReadTokens, &row.CacheWriteTokens, &row.Errors,
			&row.LatencySumMs, &row.LatencyCount); err != nil {
			return nil, err
		}
		result.Items = append(result.Items, row)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return result, nil
}

// UsageRanking returns the top token consumers by model or by user, ordered
// by total (prompt + completion) tokens descending.
func (s *Store) UsageRanking(ctx context.Context, start, end time.Time, kind string) ([]usage.RankingRow, error) {
	var q string
	switch kind {
	case "model":
		q = `
SELECT model, '', count(*),
  coalesce(sum(prompt_tokens), 0), coalesce(sum(completion_tokens), 0),
  count(*) FILTER (WHERE ` + usageErrorPredicate + `)
FROM usage_logs
WHERE created_at >= $1 AND created_at < $2
GROUP BY model
ORDER BY coalesce(sum(prompt_tokens), 0) + coalesce(sum(completion_tokens), 0) DESC, model ASC
LIMIT 50`
	case "user":
		q = `
SELECT l.user_id::text, COALESCE(u.name, ''), count(*),
  coalesce(sum(l.prompt_tokens), 0), coalesce(sum(l.completion_tokens), 0),
  count(*) FILTER (WHERE ` + usageErrorPredicate + `)
FROM usage_logs l
LEFT JOIN users u ON u.id = l.user_id
WHERE l.created_at >= $1 AND l.created_at < $2
GROUP BY l.user_id, u.name
ORDER BY coalesce(sum(l.prompt_tokens), 0) + coalesce(sum(l.completion_tokens), 0) DESC, l.user_id ASC
LIMIT 50`
	default:
		return nil, fmt.Errorf("invalid ranking kind %q", kind)
	}

	rows, err := s.db.QueryContext(ctx, q, start.UTC(), end.UTC())
	if err != nil {
		return nil, fmt.Errorf("usage ranking: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := make([]usage.RankingRow, 0)
	for rows.Next() {
		var row usage.RankingRow
		if err := rows.Scan(&row.Key, &row.Name, &row.Requests,
			&row.PromptTokens, &row.CompletionTokens, &row.Errors); err != nil {
			return nil, err
		}
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}
