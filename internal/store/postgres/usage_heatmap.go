package postgres

import (
	"context"
	"fmt"

	"github.com/fishpond-studio/Weirgate/internal/usage"
)

// UsageHeatmap aggregates usage_logs into UTC day cells over the query range.
// Only days with traffic are returned; the caller fills the empty cells.
func (s *Store) UsageHeatmap(ctx context.Context, q usage.HeatmapQuery) ([]usage.HeatmapDay, error) {
	query := `
SELECT to_char(date_trunc('day', created_at, 'UTC'), 'YYYY-MM-DD'),
  count(*),
  coalesce(sum(prompt_tokens + completion_tokens), 0)
FROM usage_logs
WHERE created_at >= $1 AND created_at < $2`
	args := []any{q.Start.UTC(), q.End.UTC()}
	if q.ScopeUserID > 0 {
		query += ` AND user_id = $3`
		args = append(args, q.ScopeUserID)
	}
	query += ` GROUP BY 1 ORDER BY 1`

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("usage heatmap: %w", err)
	}
	defer func() { _ = rows.Close() }()

	items := make([]usage.HeatmapDay, 0)
	for rows.Next() {
		var day usage.HeatmapDay
		if err := rows.Scan(&day.Date, &day.Requests, &day.Tokens); err != nil {
			return nil, err
		}
		items = append(items, day)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return items, nil
}
