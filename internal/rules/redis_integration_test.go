package rules

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/fishpond-studio/Weirgate/internal/channel"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func getTestRedis(t *testing.T) *redis.Client {
	t.Helper()
	addr := os.Getenv("WEIRGATE_TEST_REDIS_ADDR")
	if addr == "" {
		addr = "localhost:6379"
	}
	rdb := redis.NewClient(&redis.Options{Addr: addr})
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := rdb.Ping(ctx).Err(); err != nil {
		t.Skipf("skipping Redis test: %v", err)
	}
	return rdb
}

func TestRedis_ConcurrencyAndCooldownIntegration(t *testing.T) {
	rdb := getTestRedis(t)
	defer func() { _ = rdb.Close() }()
	ctx := context.Background()

	m := newStubMetrics()
	chID := int64(99901)
	rdbKey := "rule:conc:99901"
	rdb.Del(ctx, rdbKey)
	rdb.Del(ctx, "rule:cooldown:99901")
	defer func() {
		rdb.Del(ctx, rdbKey)
		rdb.Del(ctx, "rule:cooldown:99901")
	}()

	limiter := NewConcurrencyLimiter(rdb, m, nil)
	cfg := []byte(`{"limit": 2, "action": "queue", "queue_timeout_seconds": 1}`)

	// Slot 1
	allowed, lease1, err := limiter.Acquire(ctx, chID, cfg)
	require.NoError(t, err)
	assert.True(t, allowed)
	require.NotNil(t, lease1)

	// Slot 2
	allowed, lease2, err := limiter.Acquire(ctx, chID, cfg)
	require.NoError(t, err)
	assert.True(t, allowed)
	require.NotNil(t, lease2)

	// Slot 3 (reject)
	rejectCfg := []byte(`{"limit": 2, "action": "reject"}`)
	allowed, _, err = limiter.Acquire(ctx, chID, rejectCfg)
	require.NoError(t, err)
	assert.False(t, allowed)

	// Release lease 1
	lease1.Release()

	// Now Slot 3 can acquire
	allowed, lease3, err := limiter.Acquire(ctx, chID, cfg)
	require.NoError(t, err)
	assert.True(t, allowed)
	require.NotNil(t, lease3)

	lease2.Release()
	lease3.Release()

	// 2. Cooldown manager with real Redis
	cm := NewCooldownManager(rdb, m, nil)
	coolCfg := []byte(`{"consecutive_failures": 2, "cooldown_seconds": 60}`)
	now := time.Now()

	// Report 2 failures to open circuit
	_ = cm.ReportOutcome(chID, coolCfg, Outcome{StatusCode: 500, EndReason: "error"}, now)
	_ = cm.ReportOutcome(chID, coolCfg, Outcome{StatusCode: 500, EndReason: "error"}, now)

	// Check redis key
	val, err := rdb.Get(ctx, "rule:cooldown:99901").Result()
	require.NoError(t, err)
	assert.Contains(t, val, "cooldown_until")

	// Fresh manager instance syncing from Redis
	freshCM := NewCooldownManager(rdb, m, nil)
	cooling, _, err := freshCM.IsCoolingDown(chID, coolCfg, now)
	require.NoError(t, err)
	assert.True(t, cooling, "fresh manager must sync open circuit from Redis")

	// At 65s: probe is admitted (transitions state to half-open)
	probe, err := freshCM.EvaluateCooldown(chID, []cooldownRuleConfig{{raw: coolCfg}}, 77, now.Add(65*time.Second))
	require.NoError(t, err)
	assert.False(t, probe.CoolingDown)
	assert.True(t, probe.IsProbe)

	// Report successful probe -> closes circuit and deletes redis key
	_ = freshCM.ReportOutcomeForProbe(chID, coolCfg, Outcome{StatusCode: 200, EndReason: "done"}, now.Add(65*time.Second), 77)
	cooling, _, _ = freshCM.IsCoolingDown(chID, coolCfg, now.Add(65*time.Second))
	assert.False(t, cooling, "circuit must be closed after successful probe")
	assert.ErrorIs(t, rdb.Get(ctx, "rule:cooldown:99901").Err(), redis.Nil)

	// Engine ReportWithRules integration
	engine := NewEngine(Config{Redis: rdb})
	ch := &channel.Channel{
		ID: chID,
		Rules: []channel.Rule{
			{ID: 1, Type: channel.RuleCooldown, Config: coolCfg, Enabled: true},
		},
	}
	engine.ReportWithRules(ch, Outcome{StatusCode: 500, EndReason: "error"})
	engine.ReportWithRules(ch, Outcome{StatusCode: 500, EndReason: "error"})
	d := engine.Check(ctx, ch, RequestMeta{})
	assert.False(t, d.Allowed)
}
