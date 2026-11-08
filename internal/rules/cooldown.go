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

type channelCooldownState struct {
	mu                  sync.Mutex
	state               circuitState
	consecutiveFailures int
	cooldownUntil       time.Time
	currentDuration     time.Duration
	// probeID identifies the request currently admitted as the half-open probe.
	// Zero means no probe is in flight. Binding to a request identity keeps an
	// unrelated cancellation from releasing someone else's probe.
	probeID uint64
	samples []sample
}

// CooldownManager manages circuit-breaker cooldown state across channels.
type CooldownManager struct {
	rdb         *redis.Client
	metrics     Metrics
	logger      *slog.Logger
	mu          sync.RWMutex
	states      map[int64]*channelCooldownState
	configs     map[int64][][]byte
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
		configs: make(map[int64][][]byte),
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
	st = &channelCooldownState{}
	cm.states[channelID] = st
	return st
}

// cooldownRuleConfig is one cooldown rule's raw config plus its parsed form.
type cooldownRuleConfig struct {
	raw []byte
	cfg cooldownConfig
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
	for _, r := range rules {
		if _, err := r.parse(); err != nil {
			return ProbeState{}, err
		}
	}
	cm.mu.Lock()
	rawCopy := make([][]byte, 0, len(rules))
	for _, r := range rules {
		rawCopy = append(rawCopy, append([]byte(nil), r.raw...))
	}
	cm.configs[channelID] = rawCopy
	cm.mu.Unlock()

	st := cm.getChannelState(channelID)
	st.mu.Lock()
	defer st.mu.Unlock()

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
		switch {
		case st.probeID == 0:
			st.probeID = probeID
			return ProbeState{IsProbe: true}, nil
		case st.probeID == probeID:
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
		out := make([]cooldownConfig, 0, len(cached))
		for _, r := range cached {
			var cfg cooldownConfig
			if len(r) > 0 {
				if err := json.Unmarshal(r, &cfg); err != nil {
					return nil, fmt.Errorf("decode cooldown config: %w", err)
				}
			}
			out = append(out, cfg)
		}
		return out, nil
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

// strictestCooldown merges several cooldown configs into the one that trips
// first: the lowest failure thresholds and the longest cooldown window win.
func strictestCooldown(configs []cooldownConfig) cooldownConfig {
	if len(configs) == 0 {
		return cooldownConfig{}
	}
	merged := configs[0]
	for _, cfg := range configs[1:] {
		if cfg.ConsecutiveFailures > 0 && (merged.ConsecutiveFailures == 0 || cfg.ConsecutiveFailures < merged.ConsecutiveFailures) {
			merged.ConsecutiveFailures = cfg.ConsecutiveFailures
		}
		if cfg.FailureRate > 0 && (merged.FailureRate == 0 || cfg.FailureRate < merged.FailureRate) {
			merged.FailureRate = cfg.FailureRate
		}
		if cfg.MinRequests > 0 && (merged.MinRequests == 0 || cfg.MinRequests < merged.MinRequests) {
			merged.MinRequests = cfg.MinRequests
		}
		if cfg.WindowSeconds > 0 && (merged.WindowSeconds == 0 || cfg.WindowSeconds > merged.WindowSeconds) {
			merged.WindowSeconds = cfg.WindowSeconds
		}
		if cfg.CooldownSeconds > 0 && (merged.CooldownSeconds == 0 || cfg.CooldownSeconds > merged.CooldownSeconds) {
			merged.CooldownSeconds = cfg.CooldownSeconds
		}
		if cfg.MaxCooldownSeconds > 0 && (merged.MaxCooldownSeconds == 0 || cfg.MaxCooldownSeconds > merged.MaxCooldownSeconds) {
			merged.MaxCooldownSeconds = cfg.MaxCooldownSeconds
		}
	}
	return merged
}

// ReportOutcome updates circuit state based on the result of an upstream attempt.
func (cm *CooldownManager) ReportOutcome(channelID int64, raw []byte, outcome Outcome, now time.Time) error {
	return cm.ReportOutcomeForProbe(channelID, raw, outcome, now, 0)
}

// ReportOutcomeForProbe reports an outcome attributed to probeID. Only the
// request that owns the half-open probe may release it.
func (cm *CooldownManager) ReportOutcomeForProbe(channelID int64, raw []byte, outcome Outcome, now time.Time, probeID uint64) error {
	// Client cancellation is neither a success nor a failure, but it still ends
	// the attempt: a half-open probe that was cancelled must free the probe slot
	// so the channel is not blocked forever. Only the owning request may do so.
	if outcome.EndReason == "client_gone" {
		st := cm.getChannelState(channelID)
		st.mu.Lock()
		defer st.mu.Unlock()
		if st.state == stateHalfOpen && st.probeID != 0 && st.probeID == probeID {
			st.probeID = 0
		}
		return nil
	}

	if len(raw) == 0 || string(raw) == "{}" {
		cm.mu.RLock()
		cached := cm.configs[channelID]
		cm.mu.RUnlock()
		if len(cached) > 0 {
			raw = cached[0]
		}
	}

	// Every enabled cooldown rule on the channel contributes trigger conditions.
	// Using only one of them would silently ignore the others.
	configs, err := cm.reportConfigs(channelID, raw)
	if err != nil {
		return err
	}
	cfg := strictestCooldown(configs)

	failed := outcome.EndReason == "error" || outcome.EndReason == "incomplete" || outcome.StatusCode >= 500

	st := cm.getChannelState(channelID)
	st.mu.Lock()
	defer st.mu.Unlock()

	// A half-open probe is owned by the request that was admitted as the probe.
	// Any other request's outcome must not close or reopen the circuit.
	if st.state == stateHalfOpen && st.probeID != 0 && st.probeID != probeID {
		return nil
	}

	switch st.state {
	case stateHalfOpen:
		if !failed {
			// Half-open probe succeeded: close circuit and reset
			st.state = stateClosed
			st.consecutiveFailures = 0
			st.currentDuration = 0
			st.probeID = 0
			st.samples = nil
			cm.deleteFromRedis(channelID)
			cm.logger.Info("channel circuit closed after successful probe", "channel_id", channelID)
		} else {
			// Half-open probe failed: reopen with exponential backoff
			maxCool := time.Duration(cfg.MaxCooldownSeconds) * time.Second
			if maxCool <= 0 {
				maxCool = 600 * time.Second
			}

			nextDur := st.currentDuration * 2
			if nextDur <= 0 {
				nextDur = time.Duration(cfg.CooldownSeconds) * time.Second
			}
			if nextDur > maxCool {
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
		}

	case stateClosed:
		windowSec := cfg.WindowSeconds
		if windowSec <= 0 {
			windowSec = 60
		}
		window := time.Duration(windowSec) * time.Second

		// Record sample in sliding window
		st.samples = append(st.samples, sample{at: now, failed: failed})
		// Prune old samples
		cutoff := now.Add(-window)
		pruned := st.samples[:0]
		failCount := 0
		for _, s := range st.samples {
			if s.at.After(cutoff) {
				pruned = append(pruned, s)
				if s.failed {
					failCount++
				}
			}
		}
		st.samples = pruned

		if !failed {
			st.consecutiveFailures = 0
			return nil
		}
		st.consecutiveFailures++

		// Check trigger conditions
		triggered := false
		if cfg.ConsecutiveFailures > 0 && st.consecutiveFailures >= cfg.ConsecutiveFailures {
			triggered = true
		}
		if !triggered && cfg.FailureRate > 0 && len(st.samples) >= cfg.MinRequests {
			rate := float64(failCount) / float64(len(st.samples))
			if rate >= cfg.FailureRate {
				triggered = true
			}
		}

		if triggered {
			coolSec := cfg.CooldownSeconds
			if coolSec <= 0 {
				coolSec = 300
			}
			dur := time.Duration(coolSec) * time.Second

			st.state = stateOpen
			st.currentDuration = dur
			st.cooldownUntil = now.Add(dur)
			st.probeID = 0
			cm.openCount.Add(1)
			cm.syncOpenGauge()
			cm.saveToRedis(channelID, st.cooldownUntil, dur)
			cm.logger.Warn("channel circuit opened",
				"channel_id", channelID,
				"consecutive_failures", st.consecutiveFailures,
				"cooldown_seconds", dur.Seconds())
		}
	}

	return nil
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
