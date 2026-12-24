package postgres

import (
	"context"
	"fmt"
	"regexp"
	"time"
)

// usagePartitionName matches runtime-managed monthly partitions only; the
// DEFAULT partition and anything else must never be dropped.
var usagePartitionName = regexp.MustCompile(`^usage_logs_(\d{4})_(\d{2})$`)

// EnsureUsagePartitions creates the month containing now plus months-1 future
// months, idempotently. The DEFAULT partition from migration 0002 keeps
// writes safe even if this has not run yet.
func (s *Store) EnsureUsagePartitions(ctx context.Context, now time.Time, months int) error {
	if months < 1 {
		months = 1
	}
	first := time.Date(now.UTC().Year(), now.UTC().Month(), 1, 0, 0, 0, 0, time.UTC)
	for i := 0; i < months; i++ {
		start := first.AddDate(0, i, 0)
		end := start.AddDate(0, 1, 0)
		name := fmt.Sprintf("usage_logs_%s", start.Format("2006_01"))
		q := fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s PARTITION OF usage_logs
FOR VALUES FROM ('%s') TO ('%s')`,
			name, start.Format(time.RFC3339), end.Format(time.RFC3339))
		if _, err := s.db.ExecContext(ctx, q); err != nil {
			return fmt.Errorf("ensure partition %s: %w", name, err)
		}
	}
	return nil
}

// DropUsagePartitionsBefore drops whole-month partitions whose upper bound is
// at or before cutoff. Only names matching usage_logs_YYYY_MM are eligible.
func (s *Store) DropUsagePartitionsBefore(ctx context.Context, cutoff time.Time) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT c.relname
FROM pg_inherits i
JOIN pg_class c ON c.oid = i.inhrelid
JOIN pg_class p ON p.oid = i.inhparent
WHERE p.relname = 'usage_logs'`)
	if err != nil {
		return nil, fmt.Errorf("list usage partitions: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var candidates []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		m := usagePartitionName.FindStringSubmatch(name)
		if m == nil {
			continue
		}
		monthStart, err := time.Parse("2006_01", m[1]+"_"+m[2])
		if err != nil {
			continue
		}
		monthEnd := monthStart.AddDate(0, 1, 0)
		if !monthEnd.After(cutoff.UTC()) {
			candidates = append(candidates, name)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	var dropped []string
	for _, name := range candidates {
		if _, err := s.db.ExecContext(ctx, `DROP TABLE IF EXISTS `+name); err != nil {
			return dropped, fmt.Errorf("drop partition %s: %w", name, err)
		}
		dropped = append(dropped, name)
	}
	return dropped, nil
}

// DeleteExpiredDefaultUsageLogs removes rows older than cutoff from the
// DEFAULT partition. Whole-month DROP cannot reach it: records that landed in
// DEFAULT (old dates, or a month whose partition did not exist yet) would
// otherwise outlive retain_days forever.
func (s *Store) DeleteExpiredDefaultUsageLogs(ctx context.Context, cutoff time.Time) (int64, error) {
	res, err := s.db.ExecContext(ctx, `DELETE FROM usage_logs_default WHERE created_at < $1`, cutoff.UTC())
	if err != nil {
		return 0, fmt.Errorf("delete expired default usage logs: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("delete expired default usage logs rows affected: %w", err)
	}
	return n, nil
}

// DeleteExpiredUsageHourly removes pre-aggregated buckets whose whole month
// lies before cutoff.
//
// The cutoff is deliberately aligned to the month, not the day: the source
// usage_logs partitions are dropped a whole month at a time (a partition goes
// only when its upper bound is at or before cutoff), so a bucket in the
// cutoff month whose rows still exist must be kept. Deleting by hour would
// remove a bucket whose month partition survives, and UsageHourlyGapStart —
// which re-aggregates any hour present in usage_logs but missing from
// usage_hourly — would then recompute that month on the next startup, either
// every restart or only after the gap check happens to run second.
//
// The cutoff is aligned to the first instant of the UTC month in Go rather than
// via two-argument date_trunc('month', timestamptz) in SQL, which depends on
// the session TimeZone and would diverge from the UTC monthly partitions in
// non-UTC sessions.
func (s *Store) DeleteExpiredUsageHourly(ctx context.Context, cutoff time.Time) (int64, error) {
	c := cutoff.UTC()
	monthStart := time.Date(c.Year(), c.Month(), 1, 0, 0, 0, 0, time.UTC)
	res, err := s.db.ExecContext(ctx,
		`DELETE FROM usage_hourly WHERE bucket < $1`,
		monthStart)
	if err != nil {
		return 0, fmt.Errorf("delete expired usage hourly: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("delete expired usage hourly rows affected: %w", err)
	}
	return n, nil
}
