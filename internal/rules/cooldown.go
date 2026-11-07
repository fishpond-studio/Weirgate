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
	halfOpenInFlight    bool
	samples             []sample
}

// CooldownManager manages circuit-breaker cooldown state across channels.
type CooldownManager struct {
	rdb       *redis.Client
	metrics   Metrics
	logger    *slog.Logger
	mu        sync.RWMutex
	states    map[int64]*channelCooldownState
	configs   map[int64][]byte
	openCount atomic.Int64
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
		configs: make(map[int64][]byte),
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

// IsCoolingDown checks whether channelID is blocked by cooldown or admitted for half-open probe.
func (cm *CooldownManager) IsCoolingDown(channelID int64, raw []byte, now time.Time) (coolingDown bool, admittedProbe bool, err error) {
	if len(raw) > 0 {
		cm.mu.Lock()
		cm.configs[channelID] = append([]byte(nil), raw...)
		cm.mu.Unlock()
	}

	var cfg cooldownConfig
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &cfg); err != nil {
			return false, false, fmt.Errorf("decode cooldown config: %w", err)
		}
	}

	st := cm.getChannelState(channelID)
	st.mu.Lock()
	defer st.mu.Unlock()

	// Sync from Redis if in closed state locally but might have been opened externally
	if st.state == stateClosed && cm.rdb != nil {
		cm.syncFromRedis(channelID, st, now)
	}

	switch st.state {
	case stateClosed:
		return false, false, nil

	case stateOpen:
		if now.Before(st.cooldownUntil) {
			// Still strictly in cooldown
			return true, false, nil
		}
		// Cooldown elapsed: transition to half-open and admit the first probe request
		st.state = stateHalfOpen
		st.halfOpenInFlight = true
		cm.openCount.Add(-1)
		cm.syncOpenGauge()
		return false, true, nil

	case stateHalfOpen:
		if !st.halfOpenInFlight {
			st.halfOpenInFlight = true
			return false, true, nil
		}
		// A probe is already in flight, others must be skipped
		return true, false, nil
	}

	return false, false, nil
}

// ReportOutcome updates circuit state based on the result of an upstream attempt.
func (cm *CooldownManager) ReportOutcome(channelID int64, raw []byte, outcome Outcome, now time.Time) error {
	// Client cancellation is neither a success nor a failure, but it still ends
	// the attempt: a half-open probe that was cancelled must free the probe slot
	// so the channel is not blocked forever.
	if outcome.EndReason == "client_gone" {
		st := cm.getChannelState(channelID)
		st.mu.Lock()
		defer st.mu.Unlock()
		if st.state == stateHalfOpen && st.halfOpenInFlight {
			st.halfOpenInFlight = false
		}
		return nil
	}

	if len(raw) == 0 || string(raw) == "{}" {
		cm.mu.RLock()
		cached := cm.configs[channelID]
		cm.mu.RUnlock()
		if len(cached) > 0 {
			raw = cached
		}
	}

	var cfg cooldownConfig
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &cfg); err != nil {
			return fmt.Errorf("decode cooldown config: %w", err)
		}
	}

	failed := outcome.EndReason == "error" || outcome.EndReason == "incomplete" || outcome.StatusCode >= 500

	st := cm.getChannelState(channelID)
	st.mu.Lock()
	defer st.mu.Unlock()

	switch st.state {
	case stateHalfOpen:
		if !failed {
			// Half-open probe succeeded: close circuit and reset
			st.state = stateClosed
			st.consecutiveFailures = 0
			st.currentDuration = 0
			st.halfOpenInFlight = false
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
			st.halfOpenInFlight = false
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
			st.halfOpenInFlight = false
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
