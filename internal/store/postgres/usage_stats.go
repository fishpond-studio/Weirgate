package postgres

import (
	"context"
	"fmt"
	"time"

	"github.com/fishpond-studio/Weirgate/internal/usage"
)

const personalAggSelect = `count(*),
  coalesce(sum(prompt_tokens), 0),
  coalesce(sum(completion_tokens), 0),
  count(*) FILTER (WHERE ` + usageErrorPredicate + `),
  coalesce(avg(latency_ms), 0)`

// UsagePersonalTotals returns one user's last-24h and lifetime aggregates.
func (s *Store) UsagePersonalTotals(ctx context.Context, userID int64, now time.Time) (*usage.PersonalTotals, error) {
	result := &usage.PersonalTotals{}
	scan := func(item *usage.SummaryItem, row interface{ Scan(dest ...any) error }) error {
		return row.Scan(&item.Requests, &item.PromptTokens, &item.CompletionTokens,
			&item.Errors, &item.AvgLatencyMs)
	}

	err := scan(&result.Last24h, s.db.QueryRowContext(ctx,
		`SELECT `+personalAggSelect+` FROM usage_logs WHERE user_id = $1 AND created_at >= $2`,
		userID, now.UTC().Add(-24*time.Hour)))
	if err != nil {
		return nil, fmt.Errorf("usage personal totals 24h: %w", err)
	}
	err = scan(&result.AllTime, s.db.QueryRowContext(ctx,
		`SELECT `+personalAggSelect+` FROM usage_logs WHERE user_id = $1`, userID))
	if err != nil {
		return nil, fmt.Errorf("usage personal totals all time: %w", err)
	}
	return result, nil
}

// ModelStats aggregates per-model traffic since the given instant.
func (s *Store) ModelStats(ctx context.Context, since time.Time) ([]usage.ModelStat, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT model, count(*),
  count(*) FILTER (WHERE `+usageErrorPredicate+`),
  coalesce(avg(latency_ms), 0),
  coalesce(sum(completion_tokens), 0),
  coalesce(sum(latency_ms), 0)
FROM usage_logs
WHERE created_at >= $1
GROUP BY model
ORDER BY count(*) DESC, model ASC`, since.UTC())
	if err != nil {
		return nil, fmt.Errorf("model stats: %w", err)
	}
	defer func() { _ = rows.Close() }()

	items := make([]usage.ModelStat, 0)
	for rows.Next() {
		var item usage.ModelStat
		if err := rows.Scan(&item.Model, &item.Requests, &item.Errors,
			&item.AvgLatencyMs, &item.CompletionTokens, &item.LatencySumMs); err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return items, nil
}
