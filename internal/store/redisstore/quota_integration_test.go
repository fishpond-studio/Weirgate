package redisstore

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func testClient(t *testing.T) *Client {
	t.Helper()
	addr := os.Getenv("WEIRGATE_TEST_REDIS_ADDR")
	if addr == "" {
		t.Skip("WEIRGATE_TEST_REDIS_ADDR not set")
	}
	client, err := Open(context.Background(), addr, "", 15)
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.Close() })
	return client
}

func TestDailyQuota_CountsWithinDay(t *testing.T) {
	q := NewDailyQuota(testClient(t))
	ctx := context.Background()
	tokenID := time.Now().UnixNano() // unique per run
	defer q.client.Del(ctx, q.key(tokenID, q.now().UTC().Format("2006-01-02")))

	limit := int64(1000)

	_, remaining, unlimited, err := q.Remaining(ctx, tokenID, limit)
	require.NoError(t, err)
	assert.False(t, unlimited)
	assert.Equal(t, limit, remaining, "a fresh day starts with the full budget")

	require.NoError(t, q.Add(ctx, tokenID, 300))
	used, remaining, _, err := q.Remaining(ctx, tokenID, limit)
	require.NoError(t, err)
	assert.Equal(t, int64(300), used)
	assert.Equal(t, int64(700), remaining)

	exhausted, err := q.Exhausted(ctx, tokenID, limit)
	require.NoError(t, err)
	assert.False(t, exhausted)

	require.NoError(t, q.Add(ctx, tokenID, 700))
	exhausted, err = q.Exhausted(ctx, tokenID, limit)
	require.NoError(t, err)
	assert.True(t, exhausted, "spending to the limit exhausts the budget")

	_, remaining, _, err = q.Remaining(ctx, tokenID, limit)
	require.NoError(t, err)
	assert.Zero(t, remaining, "remaining must clamp at zero, never go negative")
}

func TestDailyQuota_UnlimitedNeverExhausted(t *testing.T) {
	q := NewDailyQuota(testClient(t))
	ctx := context.Background()
	tokenID := time.Now().UnixNano()

	_, _, unlimited, err := q.Remaining(ctx, tokenID, 0)
	require.NoError(t, err)
	assert.True(t, unlimited)

	exhausted, err := q.Exhausted(ctx, tokenID, 0)
	require.NoError(t, err)
	assert.False(t, exhausted)

	// Add is a no-op without tokens, and never errors on an unlimited id.
	require.NoError(t, q.Add(ctx, tokenID, 0))
}

func TestDailyQuota_NewDayStartsFresh(t *testing.T) {
	client := testClient(t)
	q := NewDailyQuota(client)
	ctx := context.Background()
	tokenID := time.Now().UnixNano()

	day1 := time.Date(2030, 1, 1, 23, 0, 0, 0, time.UTC)
	day2 := day1.Add(2 * time.Hour) // crosses midnight UTC
	q.now = func() time.Time { return day1 }
	defer client.Del(ctx, q.key(tokenID, "2030-01-01"))
	defer client.Del(ctx, q.key(tokenID, "2030-01-02"))

	require.NoError(t, q.Add(ctx, tokenID, 100))
	day2q := NewDailyQuota(client)
	day2q.now = func() time.Time { return day2 }

	used, remaining, _, err := day2q.Remaining(ctx, tokenID, 500)
	require.NoError(t, err)
	assert.Zero(t, used, "the next UTC day reads a fresh counter")
	assert.Equal(t, int64(500), remaining)
}

func TestDailyQuota_CounterExpires(t *testing.T) {
	client := testClient(t)
	q := NewDailyQuota(client) // real clock: ExpireAt is an absolute time Redis compares to its own
	ctx := context.Background()
	tokenID := time.Now().UnixNano()
	key := q.key(tokenID, q.now().UTC().Format("2006-01-02"))
	defer client.Del(ctx, key)

	require.NoError(t, q.Add(ctx, tokenID, 5))
	ttl, err := client.TTL(ctx, key).Result()
	require.NoError(t, err)
	assert.Greater(t, ttl, time.Duration(0), "the counter must carry a TTL so abandoned keys expire")
	// Expiry is two UTC days after the day boundary, so at most ~48h out.
	assert.LessOrEqual(t, ttl, 48*time.Hour)
}
