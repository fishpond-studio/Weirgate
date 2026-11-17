package rules

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/fishpond-studio/Weirgate/internal/channel"
	"github.com/redis/go-redis/v9"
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
	probeState, err := cm.EvaluateCooldown(1, []cooldownRuleConfig{{raw: cfg}}, 42, probeAt)
	require.NoError(t, err)
	require.False(t, probeState.CoolingDown)
	require.True(t, probeState.IsProbe, "first request after cooldown must be admitted as probe")

	// The probe is aborted by the client. It must not count as success or failure,
	// but it MUST release the probe slot.
	require.NoError(t, cm.ReportOutcomeForProbe(1, cfg, Outcome{EndReason: "client_gone"}, probeAt, 42))

	// A later request must be admitted again as a fresh probe.
	later := probeAt.Add(24 * time.Hour)
	next, err := cm.EvaluateCooldown(1, []cooldownRuleConfig{{raw: cfg}}, 43, later)
	require.NoError(t, err)
	assert.False(t, next.CoolingDown, "channel must not stay blocked after a canceled probe")
	assert.True(t, next.IsProbe, "a new probe must be admitted after the canceled one")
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
	defer func() { _ = rdb.Close() }()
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
	defer func() { _ = rdb.Close() }()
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

// ---------------------------------------------------------------------------
// Round 2 (PR #6): findings from the second review pass.
// ---------------------------------------------------------------------------

// [P1] Several cooldown rules on one channel must not fight over the single
// half-open probe. A request that is admitted as the probe must actually run.
func TestRound2_MultipleCooldownRulesShareOneProbe(t *testing.T) {
	t.Parallel()

	base := time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC)
	now := base
	engine := NewEngine(Config{Now: func() time.Time { return now }})

	cfg := []byte(`{"consecutive_failures": 1, "cooldown_seconds": 60}`)
	ch := &channel.Channel{
		ID: 800,
		Rules: []channel.Rule{
			{ID: 1, Type: channel.RuleCooldown, Config: cfg, Enabled: true},
			{ID: 2, Type: channel.RuleCooldown, Config: cfg, Enabled: true},
		},
	}

	// Open the circuit through a real failed attempt.
	require.True(t, engine.Check(context.Background(), ch, RequestMeta{}).Allowed)
	engine.ReportWithRules(ch, Outcome{StatusCode: 500, EndReason: "error"})

	d := engine.Check(context.Background(), ch, RequestMeta{})
	require.False(t, d.Allowed, "circuit must be open after a failure")

	// Cooldown elapses: exactly one probe must be admitted, even with two rules.
	now = base.Add(61 * time.Second)
	probe := engine.Check(context.Background(), ch, RequestMeta{})
	assert.True(t, probe.Allowed, "duplicate cooldown rules must not reject the probe request")
	assert.Equal(t, 0, len(probe.Leases))

	// A concurrent request is still blocked while the probe is in flight.
	assert.False(t, engine.Check(context.Background(), ch, RequestMeta{}).Allowed)

	// The probe fails: circuit reopens.
	engine.ReportWithRules(ch, Outcome{StatusCode: 500, EndReason: "error"})
	assert.False(t, engine.Check(context.Background(), ch, RequestMeta{}).Allowed)
}

// [P2] Merging concurrency rules must preserve the queue action.
func TestRound2_MergedConcurrencyKeepsQueueAction(t *testing.T) {
	t.Parallel()

	engine := NewEngine(Config{Now: func() time.Time { return time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC) }})
	ch := &channel.Channel{
		ID: 801,
		Rules: []channel.Rule{
			{ID: 1, Type: channel.RuleConcurrency, Config: []byte(`{"limit": 1, "action": "queue", "queue_timeout_seconds": 1}`), Enabled: true},
		},
	}

	first := engine.Check(context.Background(), ch, RequestMeta{})
	require.True(t, first.Allowed)
	require.Len(t, first.Leases, 1)

	// The second request must wait for the slot instead of being rejected at once.
	go func() {
		time.Sleep(100 * time.Millisecond)
		for _, l := range first.Leases {
			l.Release()
		}
	}()

	start := time.Now()
	second := engine.Check(context.Background(), ch, RequestMeta{})
	elapsed := time.Since(start)

	assert.True(t, second.Allowed, "a queue rule must wait for the slot, not skip immediately")
	assert.Greater(t, elapsed, 50*time.Millisecond, "the request must actually wait for the slot")
	for _, l := range second.Leases {
		l.Release()
	}
}

// [P2] A live lease must never be evicted by age: a long-running stream can
// legitimately exceed any safety TTL.
func TestRound2_LongRunningLeaseIsNotEvicted(t *testing.T) {
	t.Parallel()

	limiter := NewConcurrencyLimiter(nil, nil, nil)
	cfg := []byte(`{"limit": 1, "action": "reject"}`)

	ok1, lease1, err := limiter.Acquire(context.Background(), 802, cfg)
	require.NoError(t, err)
	require.True(t, ok1)
	require.NotNil(t, lease1)

	// A lease acquired an hour ago is still live: nothing may evict it by age.
	// Reach into the ledger to age it without waiting in real time.
	limiter.localMu.Lock()
	for id := range limiter.local[802] {
		limiter.local[802][id] = time.Now().Add(-time.Hour)
	}
	limiter.localMu.Unlock()

	ok2, lease2, err := limiter.Acquire(context.Background(), 802, cfg)
	require.NoError(t, err)
	assert.False(t, ok2, "a lease that is still running must keep occupying the slot")
	if ok2 {
		lease2.Release()
	}
	lease1.Release()
}

// [P2] A cancellation from a request that is not the probe must not release the
// probe slot.
func TestRound2_NonProbeCancellationKeepsProbe(t *testing.T) {
	t.Parallel()

	base := time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC)
	cm := NewCooldownManager(nil, nil, nil)
	cfg := []byte(`{"consecutive_failures": 1, "cooldown_seconds": 60}`)

	// Open the circuit.
	require.NoError(t, cm.ReportOutcome(803, cfg, Outcome{StatusCode: 500, EndReason: "error"}, base))

	// A probe is admitted after the cooldown.
	probeAt := base.Add(61 * time.Second)
	_, admitted, err := cm.IsCoolingDown(803, cfg, probeAt)
	require.NoError(t, err)
	require.True(t, admitted)

	// Some other in-flight request (not the probe) is canceled. It must not
	// release the probe owned by a different request.
	require.NoError(t, cm.ReportOutcomeForProbe(803, cfg, Outcome{EndReason: "client_gone"}, probeAt, 999))

	// The probe must still be the only admitted request.
	cooling, admitted2, err := cm.IsCoolingDown(803, cfg, probeAt)
	require.NoError(t, err)
	assert.True(t, cooling, "a non-probe cancellation must not free the probe slot")
	assert.False(t, admitted2)
}

// ---------------------------------------------------------------------------
// Round 3 (PR #6): findings from the third review pass.
// ---------------------------------------------------------------------------

// [P2 #2] Merging cooldown rules must evaluate every rule's trigger condition,
// not just the first one's config.
func TestRound3_MergedCooldownRulesEvaluateAllTriggers(t *testing.T) {
	t.Parallel()

	base := time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC)
	now := base
	engine := NewEngine(Config{Now: func() time.Time { return now }})

	// First rule is very tolerant, second trips after a single failure.
	ch := &channel.Channel{
		ID: 810,
		Rules: []channel.Rule{
			{ID: 1, Type: channel.RuleCooldown, Config: []byte(`{"consecutive_failures": 10, "cooldown_seconds": 60}`), Enabled: true},
			{ID: 2, Type: channel.RuleCooldown, Config: []byte(`{"consecutive_failures": 1, "cooldown_seconds": 60}`), Enabled: true},
		},
	}

	require.True(t, engine.Check(context.Background(), ch, RequestMeta{}).Allowed)
	// Report through the same path relay uses: a single report per attempt that
	// must be judged against every enabled cooldown rule.
	engine.Report(ch.ID, Outcome{StatusCode: 500, EndReason: "error"})

	assert.False(t, engine.Check(context.Background(), ch, RequestMeta{}).Allowed,
		"the second rule trips after one failure; it must not be ignored")
}

// [P2 #3] Only the probe's own success/failure may change half-open state.
func TestRound3_NonProbeOutcomeDoesNotChangeProbeState(t *testing.T) {
	t.Parallel()

	base := time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC)
	cm := NewCooldownManager(nil, nil, nil)
	cfg := []byte(`{"consecutive_failures": 1, "cooldown_seconds": 60}`)

	// Open the circuit.
	require.NoError(t, cm.ReportOutcomeForProbe(811, cfg, Outcome{StatusCode: 500, EndReason: "error"}, base, 1))

	// C is admitted as the probe after the cooldown.
	probeAt := base.Add(61 * time.Second)
	st, err := cm.EvaluateCooldown(811, []cooldownRuleConfig{{raw: cfg}}, 100, probeAt)
	require.NoError(t, err)
	require.True(t, st.IsProbe)

	// An older request B (not the probe) succeeds. It must not close C's probe.
	require.NoError(t, cm.ReportOutcomeForProbe(811, cfg, Outcome{StatusCode: 200, EndReason: "done"}, probeAt, 99))

	// C is still the probe: another request stays blocked.
	other, err := cm.EvaluateCooldown(811, []cooldownRuleConfig{{raw: cfg}}, 101, probeAt)
	require.NoError(t, err)
	assert.True(t, other.CoolingDown, "a non-probe success must not close the circuit")

	// A non-probe failure must not reopen or steal the probe either.
	require.NoError(t, cm.ReportOutcomeForProbe(811, cfg, Outcome{StatusCode: 500, EndReason: "error"}, probeAt, 99))
	other, err = cm.EvaluateCooldown(811, []cooldownRuleConfig{{raw: cfg}}, 102, probeAt)
	require.NoError(t, err)
	assert.True(t, other.CoolingDown, "a non-probe failure must not disturb the probe")

	// The probe itself finishing still works.
	require.NoError(t, cm.ReportOutcomeForProbe(811, cfg, Outcome{StatusCode: 200, EndReason: "done"}, probeAt, 100))
	after, err := cm.EvaluateCooldown(811, []cooldownRuleConfig{{raw: cfg}}, 103, probeAt)
	require.NoError(t, err)
	assert.False(t, after.CoolingDown, "the probe's own success closes the circuit")
}

// [P2 #4] Several context rules must all be checked against the single budget
// that forwarding will use.
func TestRound3_MultipleContextRulesUseFinalBudget(t *testing.T) {
	t.Parallel()

	engine := NewEngine(Config{Now: func() time.Time { return time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC) }})
	ch := &channel.Channel{
		ID: 812,
		Rules: []channel.Rule{
			{ID: 1, Type: channel.RuleContextLimit, Config: []byte(`{"max_context_tokens": 128, "max_output_tokens": 64}`), Enabled: true},
			{ID: 2, Type: channel.RuleContextLimit, Config: []byte(`{"max_context_tokens": 20000, "max_output_tokens": 8192}`), Enabled: true},
		},
	}

	// prompt 5 + final budget 8192 = 8197 > 128: the first rule must reject.
	d := engine.Check(context.Background(), ch, RequestMeta{EstimatedPromptTokens: 5})
	assert.False(t, d.Allowed, "the final budget must be checked against every context rule")
	assert.True(t, d.HardReject)
}

// [P2 #5, superseded by Round 4 #5] An acquisition must never revive a member
// whose own lease has expired.
//
// The score now holds the member's expiry time, so a stale member is pruned on
// the next acquisition instead of blocking the channel until the key TTL.
func TestRound3_RejectedAcquireDoesNotRefreshLeakedMember(t *testing.T) {
	rdb := getTestRedis(t)
	defer func() { _ = rdb.Close() }()
	ctx := context.Background()

	chID := int64(99904)
	key := fmt.Sprintf("rule:conc:%d", chID)
	rdb.Del(ctx, key)
	defer rdb.Del(ctx, key)

	// A member left behind by a crashed process, already past its expiry.
	require.NoError(t, rdb.ZAdd(ctx, key, redis.Z{Score: float64(time.Now().Add(-time.Hour).UnixNano()), Member: "999"}).Err())
	require.NoError(t, rdb.Expire(ctx, key, time.Second).Err())

	limiter := NewConcurrencyLimiter(rdb, nil, nil)
	ok, lease, err := limiter.Acquire(ctx, chID, []byte(`{"limit": 1, "action": "reject"}`))
	require.NoError(t, err)
	assert.True(t, ok, "an expired member must not keep occupying the slot")
	if ok {
		lease.Release()
	}

	ttl := rdb.TTL(ctx, key).Val()
	assert.Less(t, ttl, 5*time.Second, "a rejected acquisition must not refresh the leaked member's key")
}

// ---------------------------------------------------------------------------
// Round 4 (PR #6): findings from the fourth review pass.
// ---------------------------------------------------------------------------

// [P2 #1] Merging cooldown rules field-by-field is not equivalent to "any rule
// trips". Each rule must be evaluated with its own window and thresholds.
func TestRound4_CooldownRulesEvaluatedIndependently(t *testing.T) {
	t.Parallel()

	base := time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC)
	now := base
	engine := NewEngine(Config{Now: func() time.Time { return now }})

	// A: rate 0.1 but needs 100 samples. B: rate 0.9 but needs 2 samples.
	// One success and one failure trips neither rule, and must not trip the merge.
	ch := &channel.Channel{
		ID: 820,
		Rules: []channel.Rule{
			{ID: 1, Type: channel.RuleCooldown, Config: []byte(`{"failure_rate": 0.1, "min_requests": 100, "window_seconds": 60, "cooldown_seconds": 60}`), Enabled: true},
			{ID: 2, Type: channel.RuleCooldown, Config: []byte(`{"failure_rate": 0.9, "min_requests": 2, "window_seconds": 60, "cooldown_seconds": 60}`), Enabled: true},
		},
	}

	require.True(t, engine.Check(context.Background(), ch, RequestMeta{}).Allowed)
	engine.Report(ch.ID, Outcome{StatusCode: 200, EndReason: "done"})
	engine.Report(ch.ID, Outcome{StatusCode: 500, EndReason: "error"})

	assert.True(t, engine.Check(context.Background(), ch, RequestMeta{}).Allowed,
		"neither rule trips on 1/2, so the merged result must not trip either")
}

func TestRound4_CooldownShortWindowStillTrips(t *testing.T) {
	t.Parallel()

	base := time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC)
	now := base
	engine := NewEngine(Config{Now: func() time.Time { return now }})

	// A: 10s window. B: 60s window. Ten successes then two failures within 50s:
	// A sees 2/2 = 100% and trips; the merged 60s window would dilute it to 2/12.
	ch := &channel.Channel{
		ID: 821,
		Rules: []channel.Rule{
			{ID: 1, Type: channel.RuleCooldown, Config: []byte(`{"failure_rate": 0.5, "min_requests": 2, "window_seconds": 10, "cooldown_seconds": 60}`), Enabled: true},
			{ID: 2, Type: channel.RuleCooldown, Config: []byte(`{"failure_rate": 0.9, "min_requests": 2, "window_seconds": 60, "cooldown_seconds": 60}`), Enabled: true},
		},
	}

	require.True(t, engine.Check(context.Background(), ch, RequestMeta{}).Allowed)
	for i := 0; i < 10; i++ {
		engine.Report(ch.ID, Outcome{StatusCode: 200, EndReason: "done"})
	}
	now = base.Add(50 * time.Second)
	engine.Report(ch.ID, Outcome{StatusCode: 500, EndReason: "error"})
	engine.Report(ch.ID, Outcome{StatusCode: 500, EndReason: "error"})

	assert.False(t, engine.Check(context.Background(), ch, RequestMeta{}).Allowed,
		"the 10s rule sees 2/2 failures and must trip even though the 60s rule does not")
}

// [P2 #2] After the probe is canceled the half-open slot is idle; an older
// request's outcome must not close or reopen the circuit.
func TestRound4_IdleHalfOpenIgnoresOldOutcomes(t *testing.T) {
	t.Parallel()

	base := time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC)
	cm := NewCooldownManager(nil, nil, nil)
	cfg := []byte(`{"consecutive_failures": 1, "cooldown_seconds": 60}`)

	require.NoError(t, cm.ReportOutcomeForProbe(822, cfg, Outcome{StatusCode: 500, EndReason: "error"}, base, 1))

	// C is admitted as the probe, then canceled: the slot is idle again.
	probeAt := base.Add(61 * time.Second)
	st, err := cm.EvaluateCooldown(822, []cooldownRuleConfig{{raw: cfg}}, 100, probeAt)
	require.NoError(t, err)
	require.True(t, st.IsProbe)
	require.NoError(t, cm.ReportOutcomeForProbe(822, cfg, Outcome{EndReason: "client_gone"}, probeAt, 100))

	// An older ordinary request B (probeID 0, the production path through
	// engine.Report) succeeds. It must not close the circuit.
	require.NoError(t, cm.ReportOutcomeForProbe(822, cfg, Outcome{StatusCode: 200, EndReason: "done"}, probeAt, 0))
	idle, err := cm.EvaluateCooldown(822, []cooldownRuleConfig{{raw: cfg}}, 101, probeAt)
	require.NoError(t, err)
	assert.True(t, idle.IsProbe, "the idle slot must admit a fresh probe rather than be closed by an old success")

	// Reset: cancel this probe too, then an old failure must not reopen it.
	require.NoError(t, cm.ReportOutcomeForProbe(822, cfg, Outcome{EndReason: "client_gone"}, probeAt, 101))
	require.NoError(t, cm.ReportOutcomeForProbe(822, cfg, Outcome{StatusCode: 500, EndReason: "error"}, probeAt, 0))
	again, err := cm.EvaluateCooldown(822, []cooldownRuleConfig{{raw: cfg}}, 102, probeAt)
	require.NoError(t, err)
	assert.True(t, again.IsProbe, "an old failure must not reopen the circuit while the slot is idle")
}

// [Round 5] Ordinary in-flight requests report with probeID 0. While a probe
// owns the half-open slot they must not decide the circuit, and after the probe
// is canceled they must still not decide the idle circuit; only a real probe
// may close or reopen it.
func TestRound5_OrdinaryOutcomesCannotDecideHalfOpenCircuit(t *testing.T) {
	t.Parallel()

	base := time.Date(2026, 11, 12, 9, 0, 0, 0, time.UTC)
	cm := NewCooldownManager(nil, nil, nil)
	cfg := []byte(`{"consecutive_failures": 1, "cooldown_seconds": 60}`)
	rules := []cooldownRuleConfig{{raw: cfg}}

	require.NoError(t, cm.ReportOutcomeForProbe(823, cfg, Outcome{StatusCode: 500, EndReason: "error"}, base, 1))

	// While the probe owns the slot, an ordinary outcome must be ignored.
	probeAt := base.Add(61 * time.Second)
	st, err := cm.EvaluateCooldown(823, rules, 7, probeAt)
	require.NoError(t, err)
	require.True(t, st.IsProbe)
	require.NoError(t, cm.ReportOutcomeForProbe(823, cfg, Outcome{StatusCode: 200, EndReason: "done"}, probeAt, 0))
	open, err := cm.EvaluateCooldown(823, rules, 8, probeAt)
	require.NoError(t, err)
	assert.True(t, open.CoolingDown, "an ordinary success must not close the circuit while a probe owns the slot")

	// A canceled probe frees the slot; an ordinary failure arriving afterwards
	// must still not decide the idle circuit.
	require.NoError(t, cm.ReportOutcomeForProbe(823, cfg, Outcome{EndReason: "client_gone"}, probeAt, 7))
	require.NoError(t, cm.ReportOutcomeForProbe(823, cfg, Outcome{StatusCode: 500, EndReason: "error"}, probeAt, 0))
	idle, err := cm.EvaluateCooldown(823, rules, 9, probeAt)
	require.NoError(t, err)
	assert.True(t, idle.IsProbe, "an ordinary failure must not reopen the circuit while the slot is idle")

	// The real probe still closes the circuit.
	require.NoError(t, cm.ReportOutcomeForProbe(823, cfg, Outcome{StatusCode: 200, EndReason: "done"}, probeAt, 9))
	closed, err := cm.EvaluateCooldown(823, rules, 10, probeAt)
	require.NoError(t, err)
	assert.False(t, closed.CoolingDown)
	assert.False(t, closed.IsProbe)
}

// [Round 5] Without Redis the lease heartbeat must exit immediately instead of
// ticking into a nil client and panicking the whole process.
func TestRound5_HeartbeatWithoutRedisDoesNotPanic(t *testing.T) {
	t.Parallel()

	limiter := NewConcurrencyLimiter(nil, nil, nil)
	ok, lease, err := limiter.AcquireLimit(context.Background(), 5, 2, "reject", 0)
	require.NoError(t, err)
	require.True(t, ok)
	require.NotNil(t, lease)

	done := make(chan struct{})
	go func() {
		limiter.heartbeat(5, 1, make(chan struct{}))
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("heartbeat must return immediately when Redis is not configured")
	}

	lease.Release()
}

// [Round 5] Evidence for rules that are no longer configured must be pruned
// when the config change is observed, not kept until the next circuit close.
func TestRound5_CooldownEvidencePrunedOnConfigChange(t *testing.T) {
	t.Parallel()

	base := time.Date(2026, 11, 12, 10, 0, 0, 0, time.UTC)
	cm := NewCooldownManager(nil, nil, nil)
	chID := int64(824)

	ruleA := []cooldownRuleConfig{{raw: []byte(`{"consecutive_failures": 5, "cooldown_seconds": 60}`)}}
	ruleB := []cooldownRuleConfig{{raw: []byte(`{"consecutive_failures": 3, "cooldown_seconds": 30}`)}}

	// Populate evidence for rule A.
	_, err := cm.EvaluateCooldown(chID, ruleA, 1, base)
	require.NoError(t, err)
	require.NoError(t, cm.ReportOutcomeForProbe(chID, nil, Outcome{StatusCode: 500, EndReason: "error"}, base, 0))
	st := cm.getChannelState(chID)
	cfgA, err := ruleA[0].parse()
	require.NoError(t, err)
	_, ok := st.rules[cooldownRuleKey(cfgA)]
	require.True(t, ok)

	// Switching the channel's rules to B must remove A's evidence, and B's
	// counters must start fresh instead of inheriting stale evidence.
	_, err = cm.EvaluateCooldown(chID, ruleB, 2, base)
	require.NoError(t, err)
	st = cm.getChannelState(chID)
	cfgB, err := ruleB[0].parse()
	require.NoError(t, err)
	_, ok = st.rules[cooldownRuleKey(cfgA)]
	require.False(t, ok, "stale rule evidence must be pruned when the config changes")

	require.NoError(t, cm.ReportOutcomeForProbe(chID, nil, Outcome{StatusCode: 500, EndReason: "error"}, base, 0))
	require.NoError(t, cm.ReportOutcomeForProbe(chID, nil, Outcome{StatusCode: 500, EndReason: "error"}, base, 0))
	st = cm.getChannelState(chID)
	require.Equal(t, 2, st.rules[cooldownRuleKey(cfgB)].consecutiveFailures)
	require.Equal(t, stateClosed, st.state, "two failures must not trip a rule that needs three")

	// With both rules live a fresh outcome is judged against both; dropping A
	// again prunes only A and keeps B's evidence.
	_, err = cm.EvaluateCooldown(chID, []cooldownRuleConfig{ruleA[0], ruleB[0]}, 3, base)
	require.NoError(t, err)
	require.NoError(t, cm.ReportOutcomeForProbe(chID, nil, Outcome{StatusCode: 200, EndReason: "done"}, base, 0))
	st = cm.getChannelState(chID)
	require.Len(t, st.rules, 2, "both live rules must be tracked")
	require.Equal(t, 0, st.rules[cooldownRuleKey(cfgB)].consecutiveFailures,
		"a success resets the rule's counter but keeps its evidence")
	_, err = cm.EvaluateCooldown(chID, ruleB, 4, base)
	require.NoError(t, err)
	st = cm.getChannelState(chID)
	require.Len(t, st.rules, 1)
	_, ok = st.rules[cooldownRuleKey(cfgB)]
	require.True(t, ok)
	_, ok = st.rules[cooldownRuleKey(cfgA)]
	require.False(t, ok, "only the removed rule's evidence must be pruned")
}

// [Round 5] The half-open failure backoff must follow the rule that tripped the
// circuit, not the first configured rule, and closing the circuit clears the
// remembered rule.
func TestRound5_HalfOpenBackoffUsesTrippedRule(t *testing.T) {
	t.Parallel()

	base := time.Date(2026, 11, 12, 11, 0, 0, 0, time.UTC)
	cm := NewCooldownManager(nil, nil, nil)
	chID := int64(825)
	rules := []cooldownRuleConfig{
		{raw: []byte(`{"consecutive_failures": 10, "cooldown_seconds": 5, "max_cooldown_seconds": 8}`)},
		{raw: []byte(`{"consecutive_failures": 1, "cooldown_seconds": 50, "max_cooldown_seconds": 1000}`)},
	}

	_, err := cm.EvaluateCooldown(chID, rules, 1, base)
	require.NoError(t, err)

	// One failure trips the second rule (the first needs 10): the circuit opens
	// with that rule's 50s cooldown.
	require.NoError(t, cm.ReportOutcomeForProbe(chID, nil, Outcome{StatusCode: 500, EndReason: "error"}, base, 0))
	st := cm.getChannelState(chID)
	require.Equal(t, stateOpen, st.state)
	require.Equal(t, 50*time.Second, st.currentDuration)

	// After the cooldown expires a probe is admitted and fails: the backoff
	// doubles the tripped rule's duration (100s), capped by that rule's max.
	probeAt := base.Add(51 * time.Second)
	ps, err := cm.EvaluateCooldown(chID, rules, 2, probeAt)
	require.NoError(t, err)
	require.True(t, ps.IsProbe)
	require.NoError(t, cm.ReportOutcomeForProbe(chID, nil, Outcome{StatusCode: 500, EndReason: "error"}, probeAt, 2))
	st = cm.getChannelState(chID)
	require.Equal(t, stateOpen, st.state)
	require.Equal(t, 100*time.Second, st.currentDuration)
	require.Equal(t, probeAt.Add(100*time.Second), st.cooldownUntil)

	// A successful probe closes the circuit and clears the remembered rule.
	successAt := probeAt.Add(101 * time.Second)
	ps, err = cm.EvaluateCooldown(chID, rules, 3, successAt)
	require.NoError(t, err)
	require.True(t, ps.IsProbe)
	require.NoError(t, cm.ReportOutcomeForProbe(chID, nil, Outcome{StatusCode: 200, EndReason: "done"}, successAt, 3))
	st = cm.getChannelState(chID)
	require.Equal(t, stateClosed, st.state)
	require.Nil(t, st.trippedCooldown, "closing the circuit must clear the remembered tripped rule")
}

// [P2 #5] A successful acquisition must not keep a leaked member alive forever.
func TestRound4_SuccessDoesNotRefreshLeakedMember(t *testing.T) {
	rdb := getTestRedis(t)
	defer func() { _ = rdb.Close() }()
	ctx := context.Background()

	chID := int64(99905)
	key := fmt.Sprintf("rule:conc:%d", chID)
	rdb.Del(ctx, key)
	defer rdb.Del(ctx, key)

	// One leaked member, limit 2: normal traffic can still use the other slot.
	require.NoError(t, rdb.ZAdd(ctx, key, redis.Z{Score: float64(time.Now().Add(-time.Hour).UnixNano()), Member: "999"}).Err())
	require.NoError(t, rdb.Expire(ctx, key, 150*time.Millisecond).Err())

	limiter := NewConcurrencyLimiter(rdb, nil, nil)
	cfg := []byte(`{"limit": 2, "action": "reject"}`)

	for i := 0; i < 3; i++ {
		ok, lease, err := limiter.Acquire(ctx, chID, cfg)
		require.NoError(t, err)
		require.True(t, ok)
		lease.Release()
		time.Sleep(80 * time.Millisecond)
	}

	// The leaked member must have expired with the key instead of being renewed.
	assert.Eventually(t, func() bool {
		n, err := rdb.ZCard(ctx, key).Result()
		return err == nil && n == 0
	}, 2*time.Second, 50*time.Millisecond, "a leaked member must not be kept alive by healthy traffic")
}
