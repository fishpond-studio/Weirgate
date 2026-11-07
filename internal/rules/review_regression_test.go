package rules

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/fishpond-studio/Weirgate/internal/channel"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// ---------------------------------------------------------------------------
// Review #1 (P1): a half-open probe that ends with client_gone must release the
// probe slot, otherwise the channel stays blocked forever with no way to report
// again.
// ---------------------------------------------------------------------------

func TestReview_HalfOpenProbeClientGoneReleasesSlot(t *testing.T) {
	t.Parallel()

	base := time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC)
	cm := NewCooldownManager(nil, nil, nil)
	cfg := []byte(`{"consecutive_failures": 1, "cooldown_seconds": 60}`)

	// Open the circuit.
	require.NoError(t, cm.ReportOutcome(1, cfg, Outcome{StatusCode: 500, EndReason: "error"}, base))
	cooling, _, err := cm.IsCoolingDown(1, cfg, base)
	require.NoError(t, err)
	require.True(t, cooling)

	// Cooldown elapses; the first probe is admitted.
	probeAt := base.Add(61 * time.Second)
	cooling, admitted, err := cm.IsCoolingDown(1, cfg, probeAt)
	require.NoError(t, err)
	require.False(t, cooling)
	require.True(t, admitted, "first request after cooldown must be admitted as probe")

	// The probe is aborted by the client. It must not count as success or failure,
	// but it MUST release the probe slot.
	require.NoError(t, cm.ReportOutcome(1, cfg, Outcome{EndReason: "client_gone"}, probeAt))

	// A later request must be admitted again as a fresh probe.
	later := probeAt.Add(24 * time.Hour)
	cooling, admitted, err = cm.IsCoolingDown(1, cfg, later)
	require.NoError(t, err)
	assert.False(t, cooling, "channel must not stay blocked after a cancelled probe")
	assert.True(t, admitted, "a new probe must be admitted after the cancelled one")
}

// ---------------------------------------------------------------------------
// Review #6: an overnight window must match `days` against the day the window
// started, not "today".
// ---------------------------------------------------------------------------

func TestReview_OvernightWindowMatchesStartDay(t *testing.T) {
	t.Parallel()

	// 2026-11-06 is a Friday, 2026-11-07 is a Saturday (all times UTC).
	cfg := []byte(`{
		"windows": [{"days":["fri"], "start":"23:00", "end":"02:00"}],
		"timezone": "UTC",
		"action": "skip"
	}`)

	friday2330 := time.Date(2026, 11, 6, 23, 30, 0, 0, time.UTC)
	hit, _, err := evalTimeWindow(cfg, friday2330)
	require.NoError(t, err)
	assert.True(t, hit, "Friday 23:30 is inside fri 23:00-02:00")

	// Saturday 01:00 is the tail of Friday's window: it must still match.
	saturday0100 := time.Date(2026, 11, 7, 1, 0, 0, 0, time.UTC)
	hit, _, err = evalTimeWindow(cfg, saturday0100)
	require.NoError(t, err)
	assert.True(t, hit, "Saturday 01:00 belongs to the Friday-starting overnight window")

	// Friday 01:00 belongs to Thursday's window, which is not configured.
	friday0100 := time.Date(2026, 11, 6, 1, 0, 0, 0, time.UTC)
	hit, _, err = evalTimeWindow(cfg, friday0100)
	require.NoError(t, err)
	assert.False(t, hit, "Friday 01:00 belongs to Thursday's window, not Friday's")
}

// ---------------------------------------------------------------------------
// Review #4 + #5: context_limit must respect an unspecified output budget, must
// not add an output budget to requests that generate no output, and must not
// estimate prompt tokens from raw JSON bytes.
// ---------------------------------------------------------------------------

func TestReview_ContextLimitUnspecifiedOutputUsesChannelDefault(t *testing.T) {
	t.Parallel()

	cfg := []byte(`{"max_context_tokens": 2048, "max_output_tokens": 64}`)

	// User did not specify max_tokens: the channel default (64) applies, so a
	// short prompt must pass.
	hit, total, _, err := evalContextLimit(cfg, RequestMeta{
		EstimatedPromptTokens: 100,
		MaxOutputTokensSet:    false,
	})
	require.NoError(t, err)
	assert.False(t, hit, "short chat without max_tokens must not be rejected")
	assert.Equal(t, 164, total, "unspecified output must fall back to the channel default of 64")

	// Embeddings generate no output at all: no output budget may be added.
	hit, total, _, err = evalContextLimit(cfg, RequestMeta{
		Capability:            CapabilityEmbeddings,
		EstimatedPromptTokens: 100,
	})
	require.NoError(t, err)
	assert.False(t, hit, "short embedding request must not be rejected")
	assert.Equal(t, 100, total, "embeddings must not reserve an output budget")
}

func TestReview_ContextLimitIgnoresJSONWhitespace(t *testing.T) {
	t.Parallel()

	cfg := []byte(`{"max_context_tokens": 1000, "max_output_tokens": 64}`)

	// A semantically tiny request must not be rejected merely because its JSON
	// encoding is large (whitespace, escapes, base64 images). Only the parsed
	// estimate matters: 2 prompt + 64 output = 66, well under 1000.
	hit, total, _, err := evalContextLimit(cfg, RequestMeta{
		EstimatedPromptTokens: 2,
		RawBodyBytes:          22 * 1024,
	})
	require.NoError(t, err)
	assert.False(t, hit, "prompt size must come from parsed content, not raw JSON bytes")
	assert.Equal(t, 66, total)
}

// ---------------------------------------------------------------------------
// Review #7: several concurrency rules on one channel must not each consume a
// slot; the request holds one slot and every limit is checked against it.
// ---------------------------------------------------------------------------

func TestReview_MultipleConcurrencyRulesShareOneSlot(t *testing.T) {
	t.Parallel()

	engine := NewEngine(Config{Now: func() time.Time { return time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC) }})
	ch := &channel.Channel{
		ID: 700,
		Rules: []channel.Rule{
			{ID: 1, Type: channel.RuleConcurrency, Config: []byte(`{"limit": 1, "action": "reject"}`), Enabled: true},
			{ID: 2, Type: channel.RuleConcurrency, Config: []byte(`{"limit": 1, "action": "reject"}`), Enabled: true},
		},
	}

	d := engine.Check(context.Background(), ch, RequestMeta{})
	require.True(t, d.Allowed, "an idle channel must admit its first request even with duplicate rules")

	// The request holds exactly one slot, so a second request must be rejected.
	d2 := engine.Check(context.Background(), ch, RequestMeta{})
	assert.False(t, d2.Allowed)

	for _, l := range d.Leases {
		l.Release()
	}
	d3 := engine.Check(context.Background(), ch, RequestMeta{})
	assert.True(t, d3.Allowed, "slot must be reusable after release")
	for _, l := range d3.Leases {
		l.Release()
	}
}

// ---------------------------------------------------------------------------
// Review #2 + #3: concurrency accounting must survive a Redis key expiry and a
// mid-flight Redis failure.
// ---------------------------------------------------------------------------

func TestReview_ConcurrencySurvivesRedisExpiry(t *testing.T) {
	rdb := getTestRedis(t)
	defer rdb.Close()
	ctx := context.Background()

	chID := int64(99902)
	key := fmt.Sprintf("rule:conc:%d", chID)
	rdb.Del(ctx, key)
	defer rdb.Del(ctx, key)

	limiter := NewConcurrencyLimiter(rdb, nil, nil)
	cfg := []byte(`{"limit": 1, "action": "reject"}`)

	okA, leaseA, err := limiter.Acquire(ctx, chID, cfg)
	require.NoError(t, err)
	require.True(t, okA)
	require.NotNil(t, leaseA)

	// Simulate the counter key expiring while A is still running. The in-process
	// ledger is authoritative, so A still occupies the only slot.
	require.NoError(t, rdb.Del(ctx, key).Err())

	okB, leaseB, err := limiter.Acquire(ctx, chID, cfg)
	require.NoError(t, err)
	assert.False(t, okB, "a live lease must keep the slot occupied even after the Redis key expires")
	if okB {
		leaseB.Release()
	}

	// Once A finishes, the slot is free again and can be reused.
	leaseA.Release()

	okC, leaseC, err := limiter.Acquire(ctx, chID, cfg)
	require.NoError(t, err)
	require.True(t, okC, "the slot must be reusable after the live lease is released")
	require.NotNil(t, leaseC)
	leaseC.Release()
}

func TestReview_ConcurrencyFallbackCountsInflightRedisLeases(t *testing.T) {
	rdb := getTestRedis(t)
	defer rdb.Close()
	ctx := context.Background()

	chID := int64(99903)
	key := fmt.Sprintf("rule:conc:%d", chID)
	rdb.Del(ctx, key)
	defer rdb.Del(ctx, key)

	limiter := NewConcurrencyLimiter(rdb, nil, nil)
	cfg := []byte(`{"limit": 1, "action": "reject"}`)

	okA, leaseA, err := limiter.Acquire(ctx, chID, cfg)
	require.NoError(t, err)
	require.True(t, okA)
	require.NotNil(t, leaseA)

	// Redis goes away mid-flight.
	require.NoError(t, rdb.Close())

	okB, leaseB, err := limiter.Acquire(ctx, chID, cfg)
	require.NoError(t, err)
	assert.False(t, okB, "the in-flight Redis lease must still count after falling back to local")
	if okB {
		leaseB.Release()
	}
	leaseA.Release()
}
