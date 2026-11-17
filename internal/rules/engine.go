package rules

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/fishpond-studio/Weirgate/internal/channel"
	"github.com/redis/go-redis/v9"
)

// Config holds dependencies for building an Engine.
type Config struct {
	Redis         *redis.Client
	UsageProvider UsageProvider
	Metrics       Metrics
	Logger        *slog.Logger
	Now           func() time.Time
	StaleAfter    time.Duration
}

// Engine evaluates rules across channels and records attempt outcomes.
type Engine struct {
	usage       UsageProvider
	metrics     Metrics
	logger      *slog.Logger
	now         func() time.Time
	staleAfter  time.Duration
	concurrency *ConcurrencyLimiter
	cooldown    *CooldownManager
	nextProbeID atomic.Uint64
}

// NewEngine constructs a ready-to-use rule Engine.
func NewEngine(cfg Config) *Engine {
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	staleAfter := cfg.StaleAfter
	if staleAfter <= 0 {
		staleAfter = 5 * time.Minute
	}

	return &Engine{
		usage:       cfg.UsageProvider,
		metrics:     cfg.Metrics,
		logger:      logger,
		now:         nowFn,
		staleAfter:  staleAfter,
		concurrency: NewConcurrencyLimiter(cfg.Redis, cfg.Metrics, logger),
		cooldown:    NewCooldownManager(cfg.Redis, cfg.Metrics, logger),
	}
}

// Check evaluates rules for ch in the strict priority order:
// 1. time_window (pure memory)
// 2. reject (pure memory)
// 3. context_limit (pure memory, hard reject)
// 4. usage_percent (memory snapshot read)
// 5. concurrency (Redis INCR / queue / local fallback)
// 6. cooldown (circuit breaker check)
func (e *Engine) Check(ctx context.Context, ch *channel.Channel, meta RequestMeta) Decision {
	if ch == nil || len(ch.Rules) == 0 {
		return Decision{Allowed: true}
	}

	now := e.now()
	probeID := e.nextProbeID.Add(1)
	var leases []Lease
	isProbe := false

	releaseLeases := func() {
		for _, l := range leases {
			if l != nil {
				l.Release()
			}
		}
		leases = nil
	}

	// Group rules by type
	var (
		timeWindowRules   []channel.Rule
		rejectRules       []channel.Rule
		contextLimitRules []channel.Rule
		usagePercentRules []channel.Rule
		concurrencyRules  []channel.Rule
		cooldownRules     []channel.Rule
	)

	for _, r := range ch.Rules {
		if !r.Enabled {
			continue
		}
		switch r.Type {
		case channel.RuleTimeWindow:
			timeWindowRules = append(timeWindowRules, r)
		case channel.RuleReject:
			rejectRules = append(rejectRules, r)
		case channel.RuleContextLimit:
			contextLimitRules = append(contextLimitRules, r)
		case channel.RuleUsagePercent:
			usagePercentRules = append(usagePercentRules, r)
		case channel.RuleConcurrency:
			concurrencyRules = append(concurrencyRules, r)
		case channel.RuleCooldown:
			cooldownRules = append(cooldownRules, r)
		}
	}

	// 1. time_window
	for _, r := range timeWindowRules {
		hit, action, err := evalTimeWindow(r.Config, now)
		if err != nil {
			e.logger.Error("eval time_window failed", "channel_id", ch.ID, "rule_id", r.ID, "err", err)
			continue
		}
		if hit {
			e.recordFilter(string(r.Type), action)
			if action == "reject" {
				return Decision{
					Allowed:    false,
					StatusCode: 503,
					ErrorCode:  "rule_rejected",
					Message:    "channel inactive during scheduled time window",
				}
			}
			return Decision{Allowed: false}
		}
	}

	// 2. reject
	for _, r := range rejectRules {
		hit, status, msg, err := evalReject(r.Config, now)
		if err != nil {
			e.logger.Error("eval reject failed", "channel_id", ch.ID, "rule_id", r.ID, "err", err)
			continue
		}
		if hit {
			e.recordFilter(string(r.Type), "reject")
			return Decision{
				Allowed:    false,
				StatusCode: status,
				ErrorCode:  "rule_rejected",
				Message:    msg,
			}
		}
	}

	// 3. context_limit (Hard reject: returns 400 immediately, stopping retry loop)
	//
	// The output budget is resolved once here and returned in the decision, so
	// the forwarding path reuses exactly the value admission checked against.
	//
	// With several context rules the final budget is decided first, then every
	// rule's limit is checked against that same budget. Checking each rule with
	// its own max_output_tokens would let a large later rule mask an earlier,
	// tighter one.
	outputBudget := ResolveOutputBudget(meta, 0)
	for _, r := range contextLimitRules {
		var cfg contextLimitConfig
		if decodeErr := json.Unmarshal(r.Config, &cfg); decodeErr != nil {
			e.logger.Error("eval context_limit failed", "channel_id", ch.ID, "rule_id", r.ID, "err", decodeErr)
			continue
		}
		if cfg.MaxOutputTokens > 0 {
			outputBudget = ResolveOutputBudget(meta, cfg.MaxOutputTokens)
		}
	}
	checkMeta := meta
	checkMeta.MaxOutputTokens = outputBudget
	checkMeta.MaxOutputTokensSet = meta.Capability != CapabilityEmbeddings
	for _, r := range contextLimitRules {
		hit, total, limit, err := evalContextLimit(r.Config, checkMeta)
		if err != nil {
			e.logger.Error("eval context_limit failed", "channel_id", ch.ID, "rule_id", r.ID, "err", err)
			continue
		}
		if hit {
			e.recordFilter(string(r.Type), "reject")
			return Decision{
				Allowed:    false,
				HardReject: true,
				StatusCode: 400,
				ErrorCode:  "context_limit_exceeded",
				Message:    fmt.Sprintf("estimated context length (%d tokens) exceeds channel limit (%d)", total, limit),
			}
		}
	}

	// 4. usage_percent
	for _, r := range usagePercentRules {
		hit, action, stale, err := evalUsagePercent(r.Config, e.usage, ch.ID, meta.Model, now, e.staleAfter)
		if err != nil {
			e.logger.Error("eval usage_percent failed", "channel_id", ch.ID, "rule_id", r.ID, "err", err)
			continue
		}
		if stale {
			e.logger.Warn("usage_percent snapshot stale, failing open", "channel_id", ch.ID, "rule_id", r.ID)
		}
		if hit {
			e.recordFilter(string(r.Type), action)
			if action == "reject" {
				return Decision{
					Allowed:    false,
					StatusCode: 503,
					ErrorCode:  "rule_rejected",
					Message:    "channel quota threshold reached",
				}
			}
			return Decision{Allowed: false}
		}
	}

	// 5. concurrency (Acquire lease last among admission checks)
	//
	// A channel may carry several concurrency rules. The request holds exactly
	// one slot; every limit is checked against that same slot, otherwise an idle
	// channel with two limit=1 rules could never admit a single request.
	if len(concurrencyRules) > 0 {
		limit, action, queueTimeout, err := strictestConcurrency(concurrencyRules)
		switch {
		case err != nil:
			e.logger.Error("decode concurrency config failed", "channel_id", ch.ID, "err", err)
		default:
			allowed, lease, acqErr := e.concurrency.AcquireLimit(ctx, ch.ID, limit, action, queueTimeout)
			switch {
			case acqErr != nil:
				e.logger.Error("eval concurrency failed", "channel_id", ch.ID, "err", acqErr)
			case !allowed:
				releaseLeases()
				e.recordFilter(string(channel.RuleConcurrency), "skip")
				return Decision{Allowed: false}
			case lease != nil:
				leases = append(leases, lease)
			}
		}
	}

	// 6. cooldown
	//
	// All cooldown rules on a channel share one circuit state keyed by channel,
	// so they are evaluated in a single pass. Evaluating them one by one would
	// let the first rule claim the half-open probe and the second reject the
	// same request, leaving the channel permanently blocked.
	if len(cooldownRules) > 0 {
		ruleConfigs := make([]cooldownRuleConfig, 0, len(cooldownRules))
		for _, r := range cooldownRules {
			ruleConfigs = append(ruleConfigs, cooldownRuleConfig{raw: r.Config})
		}
		state, coolErr := e.cooldown.EvaluateCooldown(ch.ID, ruleConfigs, probeID, now)
		switch {
		case coolErr != nil:
			e.logger.Error("eval cooldown failed", "channel_id", ch.ID, "err", coolErr)
		case state.CoolingDown:
			releaseLeases()
			e.recordFilter(string(channel.RuleCooldown), "skip")
			return Decision{Allowed: false}
		default:
			isProbe = state.IsProbe
		}
	}

	return Decision{
		Allowed:      true,
		Leases:       leases,
		IsProbe:      isProbe,
		ProbeID:      probeID,
		OutputBudget: outputBudget,
	}
}

// Report records the outcome of an attempt on ch against active cooldown rules.
func (e *Engine) Report(channelID int64, outcome Outcome) {
	e.ReportForProbe(channelID, outcome, 0)
}

// IsCircuitOpen reports whether channelID is currently blocked by an open
// cooldown circuit. It is read-only and never claims a probe.
func (e *Engine) IsCircuitOpen(channelID int64) bool {
	return e.cooldown.IsCircuitOpen(channelID, e.now())
}

// SetUsageProvider installs the usage snapshot provider after construction,
// so the usage package (which reads the channel cache) can be wired without
// a construction cycle. It must be called before serving traffic.
func (e *Engine) SetUsageProvider(p UsageProvider) {
	e.usage = p
}

// ReportForProbe reports an outcome attributed to probeID. Only the request that
// owns the half-open probe may release it.
func (e *Engine) ReportForProbe(channelID int64, outcome Outcome, probeID uint64) {
	_ = e.cooldown.ReportOutcomeForProbe(channelID, []byte(`{}`), outcome, e.now(), probeID)
}

// ReportWithRules reports outcome with the specific channel's rules configuration.
func (e *Engine) ReportWithRules(ch *channel.Channel, outcome Outcome) {
	e.ReportWithRulesForProbe(ch, outcome, 0)
}

// ReportWithRulesForProbe reports an outcome attributed to probeID.
func (e *Engine) ReportWithRulesForProbe(ch *channel.Channel, outcome Outcome, probeID uint64) {
	if ch == nil {
		return
	}
	now := e.now()
	for _, r := range ch.Rules {
		if r.Enabled && r.Type == channel.RuleCooldown {
			_ = e.cooldown.ReportOutcomeForProbe(ch.ID, r.Config, outcome, now, probeID)
		}
	}
}

func (e *Engine) recordFilter(ruleType, action string) {
	if e.metrics != nil {
		e.metrics.RecordRuleFilter(ruleType, action)
	}
}

// strictestConcurrency merges every concurrency rule on a channel into the
// single constraint the request must satisfy: the lowest limit wins, and a
// reject action takes precedence over queueing.
func strictestConcurrency(rules []channel.Rule) (limit int, action string, queueTimeout time.Duration, err error) {
	limit = -1
	hasQueue := false
	for _, r := range rules {
		var cfg concurrencyConfig
		if decodeErr := json.Unmarshal(r.Config, &cfg); decodeErr != nil {
			err = decodeErr
			continue
		}
		if cfg.Limit <= 0 {
			continue
		}
		if limit < 0 || cfg.Limit < limit {
			limit = cfg.Limit
		}
		switch cfg.Action {
		case "reject":
			action = "reject"
		case "queue":
			hasQueue = true
			if timeout := time.Duration(cfg.QueueTimeoutSeconds) * time.Second; timeout > queueTimeout {
				queueTimeout = timeout
			}
		}
	}
	// A reject rule wins; otherwise keep queueing so the merged rule does not
	// silently downgrade a queue configuration into an immediate skip.
	if action != "reject" && hasQueue {
		action = "queue"
		if queueTimeout <= 0 {
			queueTimeout = time.Second
		}
	}
	if limit < 0 {
		limit = 0
	}
	return limit, action, queueTimeout, err
}
