package rules

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/redis/go-redis/v9"
)

type cooldownConfig struct {
	ConsecutiveFailures int     `json:"consecutive_failures"`
	FailureRate         float64 `json:"failure_rate"`
	MinRequests         int     `json:"min_requests"`
	WindowSeconds       int     `json:"window_seconds"`
	CooldownSeconds     int     `json:"cooldown_seconds"`
	MaxCooldownSeconds  int     `json:"max_cooldown_seconds"`
}

func (c cooldownConfig) window() time.Duration {
	if c.WindowSeconds <= 0 {
		return 60 * time.Second
	}
	return time.Duration(c.WindowSeconds) * time.Second
}

func (c cooldownConfig) baseCooldown() time.Duration {
	if c.CooldownSeconds <= 0 {
		return 300 * time.Second
	}
	return time.Duration(c.CooldownSeconds) * time.Second
}

func (c cooldownConfig) maxCooldown() time.Duration {
	if c.MaxCooldownSeconds <= 0 {
		return 600 * time.Second
	}
	return time.Duration(c.MaxCooldownSeconds) * time.Second
}

type circuitState int

const (
	stateClosed circuitState = iota
	stateOpen
	stateHalfOpen
)

type sample struct {
	at     time.Time
	failed bool
}

// channelCooldownState is the per-channel circuit state.
//
// A channel may carry several cooldown rules. Each rule keeps its own
// consecutive-failure counter and sample window, because merging them
// field-by-field is not equivalent to "any rule trips": a rule with a low rate
// but a high sample floor and a rule with a high rate but a low floor would
// otherwise fire when neither would on its own.
type channelCooldownState struct {
	mu sync.Mutex
	// rules tracks the per-rule evidence, keyed by the rule's raw config so two
	// rules with different thresholds never share counters.
	rules map[string]*ruleEvidence

	state           circuitState
	cooldownUntil   time.Time
	currentDuration time.Duration
	// probeID identifies the request currently admitted as the half-open probe.
	// Zero means no probe is in flight. Binding to a request identity keeps an
	// unrelated cancellation from releasing someone else's probe.
	probeID uint64
	// trippedCooldown remembers the rule that opened the circuit so the
	// half-open failure backoff follows that rule's cooldown settings. It is
	// cleared when the circuit closes.
	trippedCooldown *cooldownConfig
}

type ruleEvidence struct {
	consecutiveFailures int
	samples             []sample
}

// CooldownManager manages circuit-breaker cooldown state across channels.
type CooldownManager struct {
	rdb         *redis.Client
	metrics     Metrics
	logger      *slog.Logger
	mu          sync.RWMutex
	states      map[int64]*channelCooldownState
	configs     map[int64][]cooldownConfig
	openCount   atomic.Int64
	nextProbeID atomic.Uint64
}

// NewCooldownManager builds a CooldownManager.
func NewCooldownManager(rdb *redis.Client, m Metrics, logger *slog.Logger) *CooldownManager {
	if logger == nil {
		logger = slog.Default()
	}
	return &CooldownManager{
		rdb:     rdb,
		metrics: m,
		logger:  logger,
		states:  make(map[int64]*channelCooldownState),
		configs: make(map[int64][]cooldownConfig),
	}
}

func (cm *CooldownManager) getChannelState(channelID int64) *channelCooldownState {
	cm.mu.RLock()
	st, ok := cm.states[channelID]
	cm.mu.RUnlock()
	if ok {
		return st
	}

	cm.mu.Lock()
	defer cm.mu.Unlock()
	if st, ok := cm.states[channelID]; ok {
		return st
	}
	st = &channelCooldownState{rules: make(map[string]*ruleEvidence)}
	cm.states[channelID] = st
	return st
}

// cooldownRuleConfig is one cooldown rule's raw config.
type cooldownRuleConfig struct {
	raw []byte
}

func (r cooldownRuleConfig) parse() (cooldownConfig, error) {
	var cfg cooldownConfig
	if len(r.raw) > 0 {
		if err := json.Unmarshal(r.raw, &cfg); err != nil {
			return cfg, fmt.Errorf("decode cooldown config: %w", err)
		}
	}
	return cfg, nil
}

// ProbeState is the cooldown verdict for one channel, evaluated once per
// request so several cooldown rules on the same channel share one decision and
// one probe slot.
type ProbeState struct {
	CoolingDown bool
	IsProbe     bool
}

// EvaluateCooldown evaluates every cooldown rule on a channel in one pass.
//
// The rules share a single circuit state keyed by channel, so they must be
// judged together: evaluating them one by one would let the first rule claim the
// half-open probe and the second rule reject the very same request.
// probeID identifies the request; it is recorded when this request is admitted
// as the half-open probe.
func (cm *CooldownManager) EvaluateCooldown(channelID int64, rules []cooldownRuleConfig, probeID uint64, now time.Time) (ProbeState, error) {
	if len(rules) == 0 {
		return ProbeState{}, nil
	}
	parsed := make([]cooldownConfig, 0, len(rules))
	for _, r := range rules {
		cfg, err := r.parse()
		if err != nil {
			return ProbeState{}, err
		}
		parsed = append(parsed, cfg)
	}
	cm.mu.Lock()
	cm.configs[channelID] = parsed
	cm.mu.Unlock()

	st := cm.getChannelState(channelID)
	st.mu.Lock()
	defer st.mu.Unlock()

	// Evidence for rules that are no longer configured would otherwise linger
	// until the next circuit close; drop it as soon as the config change is
	// observed so stale thresholds cannot accumulate.
	liveKeys := make(map[string]struct{}, len(parsed))
	for _, cfg := range parsed {
		liveKeys[cooldownRuleKey(cfg)] = struct{}{}
	}
	for key := range st.rules {
		if _, ok := liveKeys[key]; !ok {
			delete(st.rules, key)
		}
	}

	if st.state == stateClosed && cm.rdb != nil {
		cm.syncFromRedis(channelID, st, now)
	}

	switch st.state {
	case stateClosed:
		return ProbeState{}, nil

	case stateOpen:
		if now.Before(st.cooldownUntil) {
			return ProbeState{CoolingDown: true}, nil
		}
		st.state = stateHalfOpen
		st.probeID = probeID
		cm.openCount.Add(-1)
		cm.syncOpenGauge()
		return ProbeState{IsProbe: true}, nil

	case stateHalfOpen:
		switch st.probeID {
		case 0:
			st.probeID = probeID
			return ProbeState{IsProbe: true}, nil
		case probeID:
			// The same request re-evaluated against another cooldown rule.
			return ProbeState{IsProbe: true}, nil
		default:
			return ProbeState{CoolingDown: true}, nil
		}
	}

	return ProbeState{}, nil
}

// IsCoolingDown checks whether channelID is blocked by cooldown or admitted for half-open probe.
//
// It uses a fresh probe identity per call, so repeated calls behave like
// distinct requests.
func (cm *CooldownManager) IsCoolingDown(channelID int64, raw []byte, now time.Time) (coolingDown bool, admittedProbe bool, err error) {
	state, err := cm.EvaluateCooldown(channelID, []cooldownRuleConfig{{raw: raw}}, cm.nextProbeID.Add(1), now)
	if err != nil {
		return false, false, err
	}
	return state.CoolingDown, state.IsProbe, nil
}

// IsCircuitOpen reports whether the channel's circuit is currently open,
// without mutating state or claiming a half-open probe. It is a read-only
// view for observability (the health snapshot), not an admission check.
func (cm *CooldownManager) IsCircuitOpen(channelID int64, now time.Time) bool {
	cm.mu.RLock()
	st, ok := cm.states[channelID]
	cm.mu.RUnlock()
	if ok {
		st.mu.Lock()
		open := st.state == stateOpen && now.Before(st.cooldownUntil)
		closed := st.state == stateClosed
		st.mu.Unlock()
		if open {
			return true
		}
		if !closed {
			return false
		}
	}
	if cm.rdb == nil {
		return false
	}
	key := fmt.Sprintf("rule:cooldown:%d", channelID)
	val, err := cm.rdb.Get(context.Background(), key).Bytes()
	if err != nil || len(val) == 0 {
		return false
	}
	var data redisCooldownData
	return json.Unmarshal(val, &data) == nil && now.Before(data.CooldownUntil)
}

// ReportOutcome updates circuit state based on the result of an upstream attempt.
func (cm *CooldownManager) ReportOutcome(channelID int64, raw []byte, outcome Outcome, now time.Time) error {
	return cm.ReportOutcomeForProbe(channelID, raw, outcome, now, 0)
}

// ReportOutcomeForProbe reports an outcome attributed to probeID. Only the
// request that owns the half-open probe may change the circuit state.
func (cm *CooldownManager) ReportOutcomeForProbe(channelID int64, raw []byte, outcome Outcome, now time.Time, probeID uint64) error {
	st := cm.getChannelState(channelID)
	st.mu.Lock()
	defer st.mu.Unlock()

	// Client cancellation is neither a success nor a failure, but it still ends
	// the attempt: a half-open probe that was canceled must free the probe slot
	// so the channel is not blocked forever. Only the owning request may do so.
	if outcome.EndReason == "client_gone" {
		if st.state == stateHalfOpen && st.probeID != 0 && st.probeID == probeID {
			st.probeID = 0
		}
		return nil
	}

	// In the half-open state only the request that owns the probe may close or
	// reopen the circuit. Reports without a probe identity (probeID 0, e.g. via
	// ReportOutcome) must stay blocked even when the slot is idle after a
	// canceled probe: only a real probe may decide the circuit.
	if st.state == stateHalfOpen && (probeID == 0 || st.probeID != probeID) {
		return nil
	}

	configs, err := cm.reportConfigs(channelID, raw)
	if err != nil {
		return err
	}
	if len(configs) == 0 {
		return nil
	}

	failed := outcome.EndReason == "error" || outcome.EndReason == "incomplete" || outcome.StatusCode >= 500

	switch st.state {
	case stateHalfOpen:
		if !failed {
			// Half-open probe succeeded: close circuit and reset every rule.
			st.state = stateClosed
			st.rules = make(map[string]*ruleEvidence)
			st.currentDuration = 0
			st.probeID = 0
			st.trippedCooldown = nil
			cm.deleteFromRedis(channelID)
			cm.logger.Info("channel circuit closed after successful probe", "channel_id", channelID)
			return nil
		}

		// Half-open probe failed: reopen with exponential backoff following the
		// rule that opened the circuit, not the first configured rule.
		backoff := configs[0]
		if st.trippedCooldown != nil {
			backoff = *st.trippedCooldown
		}
		nextDur := st.currentDuration * 2
		if nextDur <= 0 {
			nextDur = backoff.baseCooldown()
		}
		if maxCool := backoff.maxCooldown(); nextDur > maxCool {
			nextDur = maxCool
		}
		st.state = stateOpen
		st.currentDuration = nextDur
		st.cooldownUntil = now.Add(nextDur)
		st.probeID = 0
		cm.openCount.Add(1)
		cm.syncOpenGauge()
		cm.saveToRedis(channelID, st.cooldownUntil, nextDur)
		cm.logger.Warn("channel probe failed, reopening circuit with backoff",
			"channel_id", channelID, "cooldown_seconds", nextDur.Seconds())
		return nil

	case stateClosed:
		// Each rule keeps its own counters and window, so a rule trips only when
		// its own condition is met.
		var tripped *cooldownConfig
		for i := range configs {
			cfg := &configs[i]
			if cm.recordSample(st, *cfg, failed, now) {
				tripped = cfg
				break
			}
		}
		if tripped == nil {
			return nil
		}

		st.trippedCooldown = tripped
		dur := tripped.baseCooldown()
		if maxCool := tripped.maxCooldown(); dur > maxCool {
			dur = maxCool
		}
		st.state = stateOpen
		st.currentDuration = dur
		st.cooldownUntil = now.Add(dur)
		st.probeID = 0
		cm.openCount.Add(1)
		cm.syncOpenGauge()
		cm.saveToRedis(channelID, st.cooldownUntil, dur)
		cm.logger.Warn("channel circuit opened",
			"channel_id", channelID,
			"consecutive_failures", tripped.ConsecutiveFailures,
			"failure_rate", tripped.FailureRate,
			"cooldown_seconds", dur.Seconds())
	}

	return nil
}

// recordSample records one outcome for a single rule and reports whether that
// rule's own trigger condition is now met.
func (cm *CooldownManager) recordSample(st *channelCooldownState, cfg cooldownConfig, failed bool, now time.Time) bool {
	key := cooldownRuleKey(cfg)
	ev, ok := st.rules[key]
	if !ok {
		ev = &ruleEvidence{}
		st.rules[key] = ev
	}

	window := cfg.window()
	ev.samples = append(ev.samples, sample{at: now, failed: failed})

	// Prune samples outside this rule's own window.
	cutoff := now.Add(-window)
	pruned := ev.samples[:0]
	failCount := 0
	for _, s := range ev.samples {
		if s.at.After(cutoff) {
			pruned = append(pruned, s)
			if s.failed {
				failCount++
			}
		}
	}
	ev.samples = pruned

	if !failed {
		ev.consecutiveFailures = 0
		return false
	}
	ev.consecutiveFailures++

	if cfg.ConsecutiveFailures > 0 && ev.consecutiveFailures >= cfg.ConsecutiveFailures {
		return true
	}
	if cfg.FailureRate > 0 && len(ev.samples) >= cfg.MinRequests {
		rate := float64(failCount) / float64(len(ev.samples))
		if rate >= cfg.FailureRate {
			return true
		}
	}
	return false
}

// cooldownRuleKey identifies a rule by its trigger thresholds, so two rules
// with different settings never share evidence.
func cooldownRuleKey(cfg cooldownConfig) string {
	return fmt.Sprintf("%d|%v|%d|%d", cfg.ConsecutiveFailures, cfg.FailureRate, cfg.MinRequests, cfg.WindowSeconds)
}

// reportConfigs resolves the cooldown configs an outcome must be judged against.
//
// It prefers every enabled rule recorded at admission; an explicit raw config
// from the caller is used when no rules were recorded.
func (cm *CooldownManager) reportConfigs(channelID int64, raw []byte) ([]cooldownConfig, error) {
	// Validate an explicit config even when recorded rules exist, so a malformed
	// caller value is reported instead of silently ignored.
	hasRaw := len(raw) > 0 && string(raw) != "{}"
	if hasRaw {
		var probe cooldownConfig
		if err := json.Unmarshal(raw, &probe); err != nil {
			return nil, fmt.Errorf("decode cooldown config: %w", err)
		}
	}

	cm.mu.RLock()
	cached := cm.configs[channelID]
	cm.mu.RUnlock()

	if len(cached) > 0 {
		return append([]cooldownConfig(nil), cached...), nil
	}
	if !hasRaw {
		return nil, nil
	}
	var cfg cooldownConfig
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return nil, fmt.Errorf("decode cooldown config: %w", err)
	}
	return []cooldownConfig{cfg}, nil
}

type redisCooldownData struct {
	CooldownUntil time.Time     `json:"cooldown_until"`
	Duration      time.Duration `json:"duration"`
}

func (cm *CooldownManager) saveToRedis(channelID int64, until time.Time, dur time.Duration) {
	if cm.rdb == nil {
		return
	}
	key := fmt.Sprintf("rule:cooldown:%d", channelID)
	data, err := json.Marshal(redisCooldownData{CooldownUntil: until, Duration: dur})
	if err != nil {
		return
	}
	_ = cm.rdb.Set(context.Background(), key, data, dur+time.Minute).Err()
}

func (cm *CooldownManager) deleteFromRedis(channelID int64) {
	if cm.rdb == nil {
		return
	}
	key := fmt.Sprintf("rule:cooldown:%d", channelID)
	_ = cm.rdb.Del(context.Background(), key).Err()
}

func (cm *CooldownManager) syncFromRedis(channelID int64, st *channelCooldownState, now time.Time) {
	key := fmt.Sprintf("rule:cooldown:%d", channelID)
	val, err := cm.rdb.Get(context.Background(), key).Bytes()
	if err != nil || len(val) == 0 {
		return
	}
	var data redisCooldownData
	if json.Unmarshal(val, &data) == nil {
		if now.Before(data.CooldownUntil) {
			st.state = stateOpen
			st.cooldownUntil = data.CooldownUntil
			st.currentDuration = data.Duration
		}
	}
}

func (cm *CooldownManager) syncOpenGauge() {
	if cm.metrics != nil {
		c := cm.openCount.Load()
		if c < 0 {
			c = 0
		}
		cm.metrics.SetCooldownOpen(float64(c))
	}
}
