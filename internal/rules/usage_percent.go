package rules

import (
	"encoding/json"
	"fmt"
	"time"
)

type usagePercentConfig struct {
	Basis            string  `json:"basis"`
	Period           string  `json:"period"`
	Metric           string  `json:"metric"`
	Timezone         string  `json:"timezone"`
	ThresholdPercent float64 `json:"threshold_percent"`
	Baseline         int64   `json:"baseline"`
	Action           string  `json:"action"`
}

// evalUsagePercent evaluates a usage_percent rule against the UsageProvider snapshot.
// It returns whether the rule triggered, the configured action, and whether the snapshot was stale (fail-open).
func evalUsagePercent(
	raw []byte,
	provider UsageProvider,
	channelID int64,
	model string,
	now time.Time,
	staleAfter time.Duration,
) (hit bool, action string, stale bool, err error) {
	var cfg usagePercentConfig
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return false, "", false, fmt.Errorf("decode usage_percent config: %w", err)
	}

	if provider == nil {
		// Fail-open when provider is unavailable
		return false, "", false, nil
	}

	tz := cfg.Timezone
	if tz == "" {
		tz = "Asia/Shanghai"
	}

	metric := cfg.Metric
	if metric == "" {
		metric = "tokens"
	}

	used, updatedAt, ok := provider.ChannelUsage(channelID, model, cfg.Basis, cfg.Period, metric, tz, now)
	if !ok {
		// No snapshot available yet: fail-open
		return false, "", false, nil
	}

	if staleAfter <= 0 {
		staleAfter = 5 * time.Minute
	}
	if now.Sub(updatedAt) > staleAfter {
		// Snapshot expired: fail-open and signal stale for warning log
		return false, "", true, nil
	}

	if cfg.Baseline <= 0 {
		return false, "", false, nil
	}

	pct := float64(used) / float64(cfg.Baseline) * 100
	if pct >= cfg.ThresholdPercent {
		act := cfg.Action
		if act == "" {
			act = "skip"
		}
		return true, act, false, nil
	}

	return false, "", false, nil
}
