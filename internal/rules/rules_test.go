package rules

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/fishpond-studio/Weirgate/internal/channel"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type stubMetrics struct {
	mu           sync.Mutex
	filterEvents []string
	cooldownOpen float64
	inflight     map[string]int
}

func newStubMetrics() *stubMetrics {
	return &stubMetrics{inflight: make(map[string]int)}
}

func (s *stubMetrics) RecordRuleFilter(ruleType, action string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.filterEvents = append(s.filterEvents, ruleType+":"+action)
}

func (s *stubMetrics) SetCooldownOpen(count float64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cooldownOpen = count
}

func (s *stubMetrics) IncrConcurrencyInflight(ch string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.inflight[ch]++
}

func (s *stubMetrics) DecrConcurrencyInflight(ch string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.inflight[ch]--
}

// ---------------------------------------------------------------------------
// 1. time_window
// ---------------------------------------------------------------------------

func TestTimeWindow_RegularAndOvernight(t *testing.T) {
	t.Parallel()

	// 2026-11-06 is Friday.
	// 03:30 in UTC is 11:30 in Asia/Shanghai.
	now := time.Date(2026, 11, 6, 3, 30, 0, 0, time.UTC)

	// Window 11:00 - 12:00 in Asia/Shanghai -> hit
	cfg1 := []byte(`{
		"windows": [{"days":["fri"], "start":"11:00", "end":"12:00"}],
		"timezone": "Asia/Shanghai",
		"action": "skip"
	}`)
	hit, action, err := evalTimeWindow(cfg1, now)
	require.NoError(t, err)
	assert.True(t, hit)
	assert.Equal(t, "skip", action)

	// Window 12:00 - 13:00 in Asia/Shanghai -> miss
	cfg2 := []byte(`{
		"windows": [{"days":["fri"], "start":"12:00", "end":"13:00"}],
		"timezone": "Asia/Shanghai",
		"action": "reject"
	}`)
	hit, _, err = evalTimeWindow(cfg2, now)
	require.NoError(t, err)
	assert.False(t, hit)

	// Overnight window: 23:00 - 04:00 in UTC -> 03:30 hits!
	cfg3 := []byte(`{
		"windows": [{"start":"23:00", "end":"04:00"}],
		"timezone": "UTC",
		"action": "reject"
	}`)
	hit, action, err = evalTimeWindow(cfg3, now)
	require.NoError(t, err)
	assert.True(t, hit)
	assert.Equal(t, "reject", action)

	// Day mismatch: Saturday only -> miss
	cfg4 := []byte(`{
		"windows": [{"days":["sat"], "start":"00:00", "end":"23:59"}],
		"timezone": "UTC"
	}`)
	hit, _, err = evalTimeWindow(cfg4, now)
	require.NoError(t, err)
	assert.False(t, hit)

	// Bad configs
	_, _, err = evalTimeWindow([]byte(`{bad json`), now)
	assert.Error(t, err)

	_, _, err = evalTimeWindow([]byte(`{"timezone": "Invalid/Tz"}`), now)
	assert.Error(t, err)

	// Window with unparseable clock
	hit, _, err = evalTimeWindow([]byte(`{"windows":[{"start":"bad","end":"12:00"}]}`), now)
	require.NoError(t, err)
	assert.False(t, hit)

	hit, _, err = evalTimeWindow([]byte(`{"windows":[{"start":"10:00","end":"bad"}]}`), now)
	require.NoError(t, err)
	assert.False(t, hit)

	// parseClockMinutes edge cases
	_, err = parseClockMinutes("single")
	assert.Error(t, err)
	_, err = parseClockMinutes("hh:mm")
	assert.Error(t, err)
	_, err = parseClockMinutes("10:mm")
	assert.Error(t, err)
}

// ---------------------------------------------------------------------------
// 2. reject
// ---------------------------------------------------------------------------

func TestReject_ImmediateAndExpiry(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC)

	// No until: always active
	cfg1 := []byte(`{"status_code": 503, "message": "manual maintenance"}`)
	hit, status, msg, err := evalReject(cfg1, now)
	require.NoError(t, err)
	assert.True(t, hit)
	assert.Equal(t, 503, status)
	assert.Equal(t, "manual maintenance", msg)

	// Until in the future: active
	future := now.Add(time.Hour).Format(time.RFC3339)
	cfg2 := []byte(fmt.Sprintf(`{"until": %q}`, future))
	hit, status, msg, err = evalReject(cfg2, now)
	require.NoError(t, err)
	assert.True(t, hit)
	assert.Equal(t, 503, status)
	assert.Equal(t, "channel temporarily disabled by operator", msg)

	// Until in the past: expired (not hit)
	past := now.Add(-time.Hour).Format(time.RFC3339)
	cfg3 := []byte(fmt.Sprintf(`{"until": %q}`, past))
	hit, _, _, err = evalReject(cfg3, now)
	require.NoError(t, err)
	assert.False(t, hit)

	// Bad json
	_, _, _, err = evalReject([]byte(`{bad`), now)
	assert.Error(t, err)
}

// ---------------------------------------------------------------------------
// 3. context_limit
// ---------------------------------------------------------------------------

func TestContextLimit_Checks(t *testing.T) {
	t.Parallel()

	cfg := []byte(`{"max_context_tokens": 10000, "max_output_tokens": 2000}`)

	// Normal: prompt 4000 + maxOutput 2000 = 6000 <= 10000 -> not hit
	hit, total, limit, err := evalContextLimit(cfg, RequestMeta{
		EstimatedPromptTokens: 4000,
		MaxOutputTokens:       2000,
	})
	require.NoError(t, err)
	assert.False(t, hit)
	assert.Equal(t, 6000, total)
	assert.Equal(t, 10000, limit)

	// Exceeded: prompt 9000 + maxOutput 2000 = 11000 > 10000 -> hit!
	hit, total, _, err = evalContextLimit(cfg, RequestMeta{
		EstimatedPromptTokens: 9000,
		MaxOutputTokens:       2000,
	})
	require.NoError(t, err)
	assert.True(t, hit)
	assert.Equal(t, 11000, total)

	// Raw JSON size alone must never drive the estimate: without a parsed
	// prompt estimate the check stays conservative and lets the request through.
	hit, _, _, err = evalContextLimit(cfg, RequestMeta{
		RawBodyBytes: 20000,
	})
	require.NoError(t, err)
	assert.False(t, hit, "raw body bytes must not be treated as prompt tokens")

	// Disabled limit (max_context_tokens <= 0)
	hit, _, _, err = evalContextLimit([]byte(`{"max_context_tokens": 0}`), RequestMeta{})
	require.NoError(t, err)
	assert.False(t, hit)

	// Default output tokens fallback
	hit, total, _, err = evalContextLimit([]byte(`{"max_context_tokens": 5000}`), RequestMeta{EstimatedPromptTokens: 1000})
	require.NoError(t, err)
	assert.Equal(t, 1000+4096, total) // default 4096 output tokens
	assert.True(t, hit)

	// Bad json
	_, _, _, err = evalContextLimit([]byte(`{bad`), RequestMeta{})
	assert.Error(t, err)
}

// ---------------------------------------------------------------------------
// 4. usage_percent
// ---------------------------------------------------------------------------

func TestUsagePercent_EvaluationAndFailOpen(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC)
	provider := NewMemoryUsageProvider()

	cfg := []byte(`{
		"basis": "channel_total",
		"period": "day",
		"timezone": "Asia/Shanghai",
		"threshold_percent": 80.0,
		"baseline": 1000,
		"action": "skip"
	}`)

	// Case A: No snapshot available yet -> fail-open
	hit, _, stale, err := evalUsagePercent(cfg, provider, 1, "gpt-4o", now, 5*time.Minute)
	require.NoError(t, err)
	assert.False(t, hit, "must fail-open when snapshot missing")
	assert.False(t, stale)

	// Case B: Usage 700 / 1000 = 70% < 80% -> not hit
	provider.SetUsage(1, "gpt-4o", "channel_total", "day", "tokens", "Asia/Shanghai", 700, now)
	hit, _, _, err = evalUsagePercent(cfg, provider, 1, "gpt-4o", now, 5*time.Minute)
	require.NoError(t, err)
	assert.False(t, hit)

	// Case C: Usage 850 / 1000 = 85% >= 80% -> hit!
	provider.SetUsage(1, "gpt-4o", "channel_total", "day", "tokens", "Asia/Shanghai", 850, now)
	hit, action, _, err := evalUsagePercent(cfg, provider, 1, "gpt-4o", now, 5*time.Minute)
	require.NoError(t, err)
	assert.True(t, hit)
	assert.Equal(t, "skip", action)

	// Case D: Snapshot is stale (> 5 minutes old) -> fail-open with stale=true
	oldTime := now.Add(-10 * time.Minute)
	provider.SetUsage(1, "gpt-4o", "channel_total", "day", "tokens", "Asia/Shanghai", 950, oldTime)
	hit, _, stale, err = evalUsagePercent(cfg, provider, 1, "gpt-4o", now, 5*time.Minute)
	require.NoError(t, err)
	assert.False(t, hit, "stale snapshot must fail-open")
	assert.True(t, stale, "must signal stale snapshot for warning logs")

	// Case E: Provider is nil -> fail-open
	hit, _, _, err = evalUsagePercent(cfg, nil, 1, "gpt-4o", now, 5*time.Minute)
	require.NoError(t, err)
	assert.False(t, hit)

	// Case F: Baseline <= 0 -> not hit
	noBaselineCfg := []byte(`{"basis":"channel_total","period":"day","baseline":0,"threshold_percent":80}`)
	hit, _, _, err = evalUsagePercent(noBaselineCfg, provider, 1, "gpt-4o", now, 5*time.Minute)
	require.NoError(t, err)
	assert.False(t, hit)

	// Case G: Bad json
	_, _, _, err = evalUsagePercent([]byte(`{bad`), provider, 1, "gpt-4o", now, 5*time.Minute)
	assert.Error(t, err)

	// Test NoopUsageProvider
	var noop NoopUsageProvider
	u, _, ok := noop.ChannelUsage(1, "", "", "", "", "", now)
	assert.False(t, ok)
	assert.Equal(t, int64(0), u)
}

func TestUsagePercent_MetricRequests(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC)
	provider := NewMemoryUsageProvider()
	cfg := []byte(`{
		"basis": "channel_total",
		"period": "day",
		"metric": "requests",
		"timezone": "Asia/Shanghai",
		"threshold_percent": 80,
		"baseline": 100
	}`)

	// A tokens snapshot must not satisfy a requests-metric rule.
	provider.SetUsage(1, "", "channel_total", "day", "tokens", "Asia/Shanghai", 5000, now)
	hit, _, _, err := evalUsagePercent(cfg, provider, 1, "gpt-4o", now, 5*time.Minute)
	require.NoError(t, err)
	assert.False(t, hit, "missing requests snapshot fails open")

	provider.SetUsage(1, "", "channel_total", "day", "requests", "Asia/Shanghai", 85, now)
	hit, _, _, err = evalUsagePercent(cfg, provider, 1, "gpt-4o", now, 5*time.Minute)
	require.NoError(t, err)
	assert.True(t, hit, "85/100 requests >= 80% must trigger")
}

func TestCooldown_IsCircuitOpenReadOnly(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC)
	cm := NewCooldownManager(nil, newStubMetrics(), nil)
	cfg := []byte(`{"consecutive_failures": 1, "cooldown_seconds": 60}`)

	// Unknown channel: closed, and the read must not create state.
	assert.False(t, cm.IsCircuitOpen(500, now))

	require.NoError(t, cm.ReportOutcome(500, cfg, Outcome{StatusCode: 502, EndReason: "error"}, now))
	assert.True(t, cm.IsCircuitOpen(500, now), "open circuit must report open")
	assert.True(t, cm.IsCircuitOpen(500, now.Add(30*time.Second)))

	// After expiry the read must NOT claim the half-open probe: a subsequent
	// admission check still gets the probe for itself.
	atHalfOpen := now.Add(61 * time.Second)
	assert.False(t, cm.IsCircuitOpen(500, atHalfOpen), "expired circuit is not open")
	coolingDown, admittedProbe, err := cm.IsCoolingDown(500, cfg, atHalfOpen)
	require.NoError(t, err)
	assert.False(t, coolingDown)
	assert.True(t, admittedProbe, "read-only check must leave the probe unclaimed")
}

// ---------------------------------------------------------------------------
// 5. concurrency
// ---------------------------------------------------------------------------

func TestConcurrency_LocalFallbackAndQueue(t *testing.T) {
	t.Parallel()

	m := newStubMetrics()
	limiter := NewConcurrencyLimiter(nil, m, nil)

	cfg := []byte(`{"limit": 2, "action": "queue", "queue_timeout_seconds": 1}`)
	ctx := context.Background()

	// Slot 1: ok
	allowed1, lease1, err := limiter.Acquire(ctx, 10, cfg)
	require.NoError(t, err)
	assert.True(t, allowed1)
	require.NotNil(t, lease1)
	assert.Equal(t, 1, m.inflight["10"])

	// Slot 2: ok
	allowed2, lease2, err := limiter.Acquire(ctx, 10, cfg)
	require.NoError(t, err)
	assert.True(t, allowed2)
	require.NotNil(t, lease2)
	assert.Equal(t, 2, m.inflight["10"])

	// Slot 3: with action=reject -> immediate reject
	rejectCfg := []byte(`{"limit": 2, "action": "reject"}`)
	allowed3, lease3, err := limiter.Acquire(ctx, 10, rejectCfg)
	require.NoError(t, err)
	assert.False(t, allowed3)
	assert.Nil(t, lease3)

	// Slot 3 with queue: release slot 1 after 50ms in another goroutine
	go func() {
		time.Sleep(60 * time.Millisecond)
		lease1.Release()
	}()

	allowedQueued, leaseQueued, err := limiter.Acquire(ctx, 10, cfg)
	require.NoError(t, err)
	assert.True(t, allowedQueued, "must acquire slot after queue polling")
	require.NotNil(t, leaseQueued)

	// Context cancel during queue polling
	cancelCtx, cancel := context.WithCancel(context.Background())
	cancel()
	_, _, err = limiter.acquireWithQueue(cancelCtx, 10, 1, 1*time.Second)
	assert.Error(t, err)

	// Limit <= 0
	allowed, lease, err := limiter.Acquire(ctx, 10, []byte(`{"limit": 0}`))
	require.NoError(t, err)
	assert.True(t, allowed)
	assert.Nil(t, lease)

	// Bad json
	_, _, err = limiter.Acquire(ctx, 10, []byte(`{bad`))
	assert.Error(t, err)

	// Release remaining leases
	lease2.Release()
	leaseQueued.Release()
	lease2.Release()
	assert.Equal(t, 0, m.inflight["10"])
}

// ---------------------------------------------------------------------------
// 6. cooldown
// ---------------------------------------------------------------------------

func TestCooldown_ConsecutiveFailuresAndHalfOpen(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC)
	m := newStubMetrics()
	cm := NewCooldownManager(nil, m, nil)

	cfg := []byte(`{
		"consecutive_failures": 3,
		"cooldown_seconds": 60,
		"max_cooldown_seconds": 240
	}`)

	// 1. Initially closed
	coolingDown, _, err := cm.IsCoolingDown(100, cfg, now)
	require.NoError(t, err)
	assert.False(t, coolingDown)

	// 2. Client gone does not count as failure
	err = cm.ReportOutcome(100, cfg, Outcome{EndReason: "client_gone"}, now)
	require.NoError(t, err)

	// 3. Two failures: not triggered yet
	err = cm.ReportOutcome(100, cfg, Outcome{EndReason: "error"}, now)
	require.NoError(t, err)
	err = cm.ReportOutcome(100, cfg, Outcome{EndReason: "incomplete"}, now)
	require.NoError(t, err)

	coolingDown, _, err = cm.IsCoolingDown(100, cfg, now)
	require.NoError(t, err)
	assert.False(t, coolingDown)

	// 4. Third failure: triggers cooldown (Open for 60s)
	err = cm.ReportOutcome(100, cfg, Outcome{StatusCode: 502, EndReason: "error"}, now)
	require.NoError(t, err)

	coolingDown, _, err = cm.IsCoolingDown(100, cfg, now)
	require.NoError(t, err)
	assert.True(t, coolingDown, "circuit must be open after 3 consecutive failures")
	assert.Equal(t, 1.0, m.cooldownOpen)

	// 5. Before 60s elapsed: still in cooldown
	coolingDown, _, err = cm.IsCoolingDown(100, cfg, now.Add(30*time.Second))
	require.NoError(t, err)
	assert.True(t, coolingDown)

	// 6. At 61s: Half-Open! First probe request is admitted
	atHalfOpen := now.Add(61 * time.Second)
	probeA, err := cm.EvaluateCooldown(100, []cooldownRuleConfig{{raw: cfg}}, 11, atHalfOpen)
	require.NoError(t, err)
	assert.False(t, probeA.CoolingDown)
	assert.True(t, probeA.IsProbe, "first probe request must be admitted")

	// 7. Concurrent second request while probe in flight: must be blocked
	probeB, err := cm.EvaluateCooldown(100, []cooldownRuleConfig{{raw: cfg}}, 12, atHalfOpen)
	require.NoError(t, err)
	assert.True(t, probeB.CoolingDown, "second concurrent request during probe must be blocked")
	assert.False(t, probeB.IsProbe)

	// 8. Probe fails: exponential backoff doubles cooldown (60s -> 120s)
	err = cm.ReportOutcomeForProbe(100, cfg, Outcome{StatusCode: 500, EndReason: "error"}, atHalfOpen, 11)
	require.NoError(t, err)

	coolingDown, _, err = cm.IsCoolingDown(100, cfg, atHalfOpen.Add(90*time.Second))
	require.NoError(t, err)
	assert.True(t, coolingDown, "circuit must be back open for 120s")

	// 9. After 120s: probe succeeds -> circuit closed!
	atNextProbe := atHalfOpen.Add(121 * time.Second)
	probeC, err := cm.EvaluateCooldown(100, []cooldownRuleConfig{{raw: cfg}}, 13, atNextProbe)
	require.NoError(t, err)
	assert.True(t, probeC.IsProbe)

	err = cm.ReportOutcomeForProbe(100, cfg, Outcome{StatusCode: 200, EndReason: "done"}, atNextProbe, 13)
	require.NoError(t, err)

	coolingDown, _, err = cm.IsCoolingDown(100, cfg, atNextProbe)
	require.NoError(t, err)
	assert.False(t, coolingDown, "circuit must be closed after successful probe")

	// Bad json
	_, _, err = cm.IsCoolingDown(100, []byte(`{bad`), now)
	assert.Error(t, err)
	err = cm.ReportOutcomeForProbe(100, []byte(`{bad`), Outcome{}, now, 14)
	assert.Error(t, err)
}

func TestCooldown_FailureRateTrigger(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC)
	cm := NewCooldownManager(nil, nil, nil)

	cfg := []byte(`{
		"failure_rate": 0.5,
		"min_requests": 4,
		"window_seconds": 60,
		"cooldown_seconds": 300
	}`)

	// 3 successes, 1 failure -> 1/4 = 25% < 50% -> not cooling down
	_ = cm.ReportOutcome(200, cfg, Outcome{EndReason: "done"}, now)
	_ = cm.ReportOutcome(200, cfg, Outcome{EndReason: "done"}, now)
	_ = cm.ReportOutcome(200, cfg, Outcome{EndReason: "done"}, now)
	_ = cm.ReportOutcome(200, cfg, Outcome{EndReason: "error"}, now)

	coolingDown, _, err := cm.IsCoolingDown(200, cfg, now)
	require.NoError(t, err)
	assert.False(t, coolingDown)

	// Another failure -> 2 failures / 5 total = 40% < 50%
	_ = cm.ReportOutcome(200, cfg, Outcome{EndReason: "error"}, now)
	coolingDown, _, err = cm.IsCoolingDown(200, cfg, now)
	require.NoError(t, err)
	assert.False(t, coolingDown)

	// Another failure -> 3 failures / 6 total = 50% >= 50% -> Triggered!
	_ = cm.ReportOutcome(200, cfg, Outcome{EndReason: "error"}, now)
	coolingDown, _, err = cm.IsCoolingDown(200, cfg, now)
	require.NoError(t, err)
	assert.True(t, coolingDown, "circuit must open when failure rate >= 50% on 6 requests")
}

// ---------------------------------------------------------------------------
// 7. engine integration & evaluation order
// ---------------------------------------------------------------------------

func TestEngine_PriorityEvaluationOrderAndLeaseCleanup(t *testing.T) {
	t.Parallel()

	m := newStubMetrics()
	engine := NewEngine(Config{
		Metrics: m,
		Now: func() time.Time {
			return time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC)
		},
	})

	// Nil channel
	dNil := engine.Check(context.Background(), nil, RequestMeta{})
	assert.True(t, dNil.Allowed)

	// Channel with:
	// 1. Concurrency limit = 10
	// 2. Reject rule active
	// Evaluation order requires reject (pure memory) to be checked BEFORE concurrency!
	ch := &channel.Channel{
		ID: 300,
		Rules: []channel.Rule{
			{
				ID:      0,
				Type:    channel.RuleTimeWindow,
				Config:  []byte(`{bad json`), // Bad config must be ignored gracefully
				Enabled: true,
			},
			{
				ID:      1,
				Type:    channel.RuleConcurrency,
				Config:  []byte(`{"limit": 10}`),
				Enabled: true,
			},
			{
				ID:      2,
				Type:    channel.RuleReject,
				Config:  []byte(`{"status_code": 503, "message": "under maintenance"}`),
				Enabled: true,
			},
			{
				ID:      99,
				Type:    channel.RuleReject,
				Config:  []byte(`{"status_code": 503}`),
				Enabled: false, // Disabled rule ignored
			},
		},
	}

	d := engine.Check(context.Background(), ch, RequestMeta{})
	assert.False(t, d.Allowed)
	assert.Equal(t, 503, d.StatusCode)
	assert.Equal(t, "rule_rejected", d.ErrorCode)
	assert.Equal(t, "under maintenance", d.Message)
	assert.Equal(t, 0, m.inflight["300"], "concurrency lease must not be acquired when preceding reject rule triggers")

	// Hard reject: context_limit
	chContext := &channel.Channel{
		ID: 301,
		Rules: []channel.Rule{
			{
				ID:      3,
				Type:    channel.RuleContextLimit,
				Config:  []byte(`{"max_context_tokens": 1000}`),
				Enabled: true,
			},
		},
	}
	dHard := engine.Check(context.Background(), chContext, RequestMeta{
		EstimatedPromptTokens: 2000,
	})
	assert.False(t, dHard.Allowed)
	assert.True(t, dHard.HardReject)
	assert.Equal(t, 400, dHard.StatusCode)
	assert.Equal(t, "context_limit_exceeded", dHard.ErrorCode)

	// Time window reject action
	chTimeReject := &channel.Channel{
		ID: 302,
		Rules: []channel.Rule{
			{
				ID:      4,
				Type:    channel.RuleTimeWindow,
				Config:  []byte(`{"windows":[{"start":"00:00","end":"23:59"}],"timezone":"UTC","action":"reject"}`),
				Enabled: true,
			},
		},
	}
	dTime := engine.Check(context.Background(), chTimeReject, RequestMeta{})
	assert.False(t, dTime.Allowed)
	assert.Equal(t, 503, dTime.StatusCode)

	// Usage percent reject action
	uProvider := NewMemoryUsageProvider()
	now := time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC)
	uProvider.SetUsage(303, "gpt-4o", "channel_total", "day", "tokens", "Asia/Shanghai", 950, now)
	engineUsage := NewEngine(Config{UsageProvider: uProvider, Now: func() time.Time { return now }})
	chUsageReject := &channel.Channel{
		ID: 303,
		Rules: []channel.Rule{
			{
				ID:      5,
				Type:    channel.RuleUsagePercent,
				Config:  []byte(`{"basis":"channel_total","period":"day","baseline":1000,"threshold_percent":80,"action":"reject"}`),
				Enabled: true,
			},
		},
	}
	dUsage := engineUsage.Check(context.Background(), chUsageReject, RequestMeta{Model: "gpt-4o"})
	assert.False(t, dUsage.Allowed)
	assert.Equal(t, 503, dUsage.StatusCode)

	// Several concurrency rules on one channel share a single slot: the idle
	// channel admits the first request instead of rejecting itself.
	chMultiConc := &channel.Channel{
		ID: 304,
		Rules: []channel.Rule{
			{ID: 6, Type: channel.RuleConcurrency, Config: []byte(`{"limit": 1, "action": "reject"}`), Enabled: true},
			{ID: 7, Type: channel.RuleConcurrency, Config: []byte(`{"limit": 1, "action": "reject"}`), Enabled: true},
		},
	}
	dConc := engine.Check(context.Background(), chMultiConc, RequestMeta{})
	require.True(t, dConc.Allowed)
	require.Len(t, dConc.Leases, 1, "duplicate rules must consume exactly one slot")

	// A second request is rejected because the single slot is taken.
	dConc2 := engine.Check(context.Background(), chMultiConc, RequestMeta{})
	assert.False(t, dConc2.Allowed)
	assert.Empty(t, dConc2.Leases)

	for _, l := range dConc.Leases {
		l.Release()
	}

	// Cooldown active blocks and releases preceding leases
	chConcCooldown := &channel.Channel{
		ID: 305,
		Rules: []channel.Rule{
			{ID: 8, Type: channel.RuleConcurrency, Config: []byte(`{"limit": 10}`), Enabled: true},
			{ID: 9, Type: channel.RuleCooldown, Config: []byte(`{"consecutive_failures": 1, "cooldown_seconds": 60}`), Enabled: true},
		},
	}
	engine.ReportWithRules(chConcCooldown, Outcome{StatusCode: 500, EndReason: "error"})
	dBlocked := engine.Check(context.Background(), chConcCooldown, RequestMeta{})
	assert.False(t, dBlocked.Allowed)
	assert.Empty(t, dBlocked.Leases)
}

func TestEngine_ReportUpdatesCooldown(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC)
	engine := NewEngine(Config{
		Now: func() time.Time { return now },
	})

	ch := &channel.Channel{
		ID: 400,
		Rules: []channel.Rule{
			{
				ID:      1,
				Type:    channel.RuleCooldown,
				Config:  []byte(`{"consecutive_failures": 2, "cooldown_seconds": 60}`),
				Enabled: true,
			},
		},
	}

	// First check: allowed
	d := engine.Check(context.Background(), ch, RequestMeta{})
	assert.True(t, d.Allowed)

	// Two failures
	engine.Report(400, Outcome{StatusCode: 502, EndReason: "error"})
	engine.Report(400, Outcome{StatusCode: 502, EndReason: "error"})

	// Now check: must be cooling down
	d2 := engine.Check(context.Background(), ch, RequestMeta{})
	assert.False(t, d2.Allowed)
}
