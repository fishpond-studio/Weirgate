package redisstore

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/redis/go-redis/v9"
)

// DailyQuota enforces per-token daily token budgets with a Redis counter.
//
// The counter key embeds the UTC date, so a new day starts from zero without
// any scheduled reset, and the key expires two days later so abandoned tokens
// do not accumulate keys. The counter is incremented once per request with the
// tokens the request actually consumed; it is a budget check, not an exact
// ledger — usage_logs remains the source of truth for accounting.
type DailyQuota struct {
	client *Client
	// now is injectable so the day boundary and TTL are testable.
	now func() time.Time
}

// NewDailyQuota builds a DailyQuota.
func NewDailyQuota(client *Client) *DailyQuota {
	return &DailyQuota{client: client, now: time.Now}
}

func (q *DailyQuota) key(tokenID int64, day string) string {
	return fmt.Sprintf("tokenquota:%d:%s", tokenID, day)
}

// Remaining reports how much of the token's daily budget is left. A limit of
// 0 means unlimited and is reported as unlimited=true. A missing counter is a
// full budget. An error means Redis was unavailable and the caller decides
// whether to fail open.
func (q *DailyQuota) Remaining(ctx context.Context, tokenID int64, limit int64) (used int64, remaining int64, unlimited bool, err error) {
	if limit <= 0 {
		return 0, 0, true, nil
	}
	day := q.now().UTC().Format("2006-01-02")
	raw, err := q.client.Get(ctx, q.key(tokenID, day)).Result()
	if err != nil {
		// redis.Nil is "no usage yet": a fresh budget, not an error.
		if errors.Is(err, redis.Nil) {
			return 0, limit, false, nil
		}
		return 0, 0, false, err
	}
	used, err = strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return 0, 0, false, fmt.Errorf("parse daily quota counter: %w", err)
	}
	remaining = limit - used
	if remaining < 0 {
		remaining = 0
	}
	return used, remaining, false, nil
}

// Exhausted reports whether the token has already met or exceeded its daily
// budget. Unlimited tokens (limit 0) are never exhausted.
func (q *DailyQuota) Exhausted(ctx context.Context, tokenID int64, limit int64) (bool, error) {
	if limit <= 0 {
		return false, nil
	}
	_, remaining, _, err := q.Remaining(ctx, tokenID, limit)
	if err != nil {
		return false, err
	}
	return remaining <= 0, nil
}

// Add records tokens spent by a request. Callers skip unlimited budgets
// (limit <= 0) before calling Add; Add itself is a no-op when tokens <= 0 (a
// request that reported no usage should not grow the counter). The TTL is set on the first write of the day and covers the rest
// of the day plus one day of slack, so a late request cannot expire a counter
// that is still in use.
func (q *DailyQuota) Add(ctx context.Context, tokenID int64, tokens int64) error {
	if tokens <= 0 {
		return nil
	}
	now := q.now().UTC()
	day := now.Format("2006-01-02")
	key := q.key(tokenID, day)

	pipe := q.client.TxPipeline()
	pipe.IncrBy(ctx, key, tokens)
	nextDay := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC).AddDate(0, 0, 2)
	pipe.ExpireAt(ctx, key, nextDay)
	if _, err := pipe.Exec(ctx); err != nil {
		return fmt.Errorf("add daily quota: %w", err)
	}
	return nil
}
