package httpapi

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/fishpond-studio/Weirgate/internal/channel"
)

// validateRule checks that a rule config matches its type.
//
// The rule engine lands in M4; this validates structure so invalid configs
// never reach the database, where they would only fail later at request time.
func validateRule(ruleType string, raw json.RawMessage) error {
	rt := channel.RuleType(ruleType)
	if !channel.ValidRuleType(rt) {
		return fmt.Errorf("rule_type must be one of time_window, usage_percent, concurrency, context_limit, cooldown, reject")
	}
	if len(raw) == 0 {
		return errors.New("config is required")
	}

	var probe map[string]json.RawMessage
	if err := json.Unmarshal(raw, &probe); err != nil {
		return errors.New("config must be a JSON object")
	}

	switch rt {
	case channel.RuleTimeWindow:
		return validateTimeWindow(raw)
	case channel.RuleUsagePercent:
		return validateUsagePercent(raw)
	case channel.RuleConcurrency:
		return validateConcurrency(raw)
	case channel.RuleContextLimit:
		return validateContextLimit(raw)
	case channel.RuleCooldown:
		return validateCooldown(raw)
	case channel.RuleReject:
		return validateReject(raw)
	}
	return nil
}

type timeWindowConfig struct {
	Windows []struct {
		Days  []string `json:"days"`
		Start string   `json:"start"`
		End   string   `json:"end"`
	} `json:"windows"`
	Timezone string `json:"timezone"`
	Action   string `json:"action"`
}

var clockPattern = regexp.MustCompile(`^([01][0-9]|2[0-3]):[0-5][0-9]$`)

var validDayNames = map[string]bool{
	"mon": true, "tue": true, "wed": true, "thu": true, "fri": true, "sat": true, "sun": true,
}

func validateTimeWindow(raw json.RawMessage) error {
	var cfg timeWindowConfig
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return errors.New("time_window config is malformed")
	}
	if len(cfg.Windows) == 0 {
		return errors.New("time_window requires at least one window")
	}
	for i, w := range cfg.Windows {
		if !clockPattern.MatchString(w.Start) || !clockPattern.MatchString(w.End) {
			return fmt.Errorf("time_window[%d]: start and end must be HH:MM", i)
		}
		for _, d := range w.Days {
			if !validDayNames[strings.ToLower(d)] {
				return fmt.Errorf("time_window[%d]: unknown day %q", i, d)
			}
		}
	}
	if cfg.Timezone != "" {
		if _, err := time.LoadLocation(cfg.Timezone); err != nil {
			return fmt.Errorf("time_window: unknown timezone %q", cfg.Timezone)
		}
	}
	return validateAction(cfg.Action)
}

type usagePercentConfig struct {
	Basis            string  `json:"basis"`
	Period           string  `json:"period"`
	Metric           string  `json:"metric"`
	Timezone         string  `json:"timezone"`
	ThresholdPercent float64 `json:"threshold_percent"`
	Baseline         int64   `json:"baseline"`
	Action           string  `json:"action"`
}

func validateUsagePercent(raw json.RawMessage) error {
	var cfg usagePercentConfig
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return errors.New("usage_percent config is malformed")
	}

	switch cfg.Basis {
	case "channel_total", "channel_model", "custom":
	default:
		return errors.New("usage_percent.basis must be channel_total, channel_model or custom")
	}
	switch cfg.Period {
	case "day", "week", "month":
	default:
		return errors.New("usage_percent.period must be day, week or month")
	}
	switch cfg.Metric {
	case "", "tokens", "requests":
	default:
		return errors.New("usage_percent.metric must be tokens or requests")
	}
	if cfg.Basis == "custom" && cfg.Baseline <= 0 {
		return errors.New("usage_percent.baseline is required and must be positive when basis is custom")
	}
	if cfg.ThresholdPercent <= 0 || cfg.ThresholdPercent > 100 {
		return errors.New("usage_percent.threshold_percent must be between 1 and 100")
	}
	if cfg.Timezone != "" {
		if _, err := time.LoadLocation(cfg.Timezone); err != nil {
			return fmt.Errorf("usage_percent: unknown timezone %q", cfg.Timezone)
		}
	}
	return validateAction(cfg.Action)
}

type concurrencyConfig struct {
	Limit               int    `json:"limit"`
	Action              string `json:"action"`
	QueueTimeoutSeconds int    `json:"queue_timeout_seconds"`
}

func validateConcurrency(raw json.RawMessage) error {
	var cfg concurrencyConfig
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return errors.New("concurrency config is malformed")
	}
	if cfg.Limit <= 0 {
		return errors.New("concurrency.limit must be positive")
	}
	switch cfg.Action {
	case "", "queue", "reject":
	default:
		return errors.New("concurrency.action must be queue or reject")
	}
	if cfg.Action == "queue" && cfg.QueueTimeoutSeconds < 0 {
		return errors.New("concurrency.queue_timeout_seconds must not be negative")
	}
	return nil
}

type contextLimitConfig struct {
	MaxContextTokens int `json:"max_context_tokens"`
	MaxOutputTokens  int `json:"max_output_tokens"`
}

func validateContextLimit(raw json.RawMessage) error {
	var cfg contextLimitConfig
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return errors.New("context_limit config is malformed")
	}
	if cfg.MaxContextTokens <= 0 {
		return errors.New("context_limit.max_context_tokens must be positive")
	}
	if cfg.MaxOutputTokens < 0 {
		return errors.New("context_limit.max_output_tokens must not be negative")
	}
	return nil
}

type cooldownConfig struct {
	ConsecutiveFailures int     `json:"consecutive_failures"`
	FailureRate         float64 `json:"failure_rate"`
	MinRequests         int     `json:"min_requests"`
	WindowSeconds       int     `json:"window_seconds"`
	CooldownSeconds     int     `json:"cooldown_seconds"`
	MaxCooldownSeconds  int     `json:"max_cooldown_seconds"`
}

func validateCooldown(raw json.RawMessage) error {
	var cfg cooldownConfig
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return errors.New("cooldown config is malformed")
	}
	if cfg.ConsecutiveFailures <= 0 && cfg.FailureRate <= 0 {
		return errors.New("cooldown requires consecutive_failures or failure_rate")
	}
	if cfg.FailureRate < 0 || cfg.FailureRate > 1 {
		return errors.New("cooldown.failure_rate must be between 0 and 1")
	}
	if cfg.WindowSeconds <= 0 {
		return errors.New("cooldown.window_seconds must be positive")
	}
	if cfg.CooldownSeconds <= 0 {
		return errors.New("cooldown.cooldown_seconds must be positive")
	}
	if cfg.MaxCooldownSeconds != 0 && cfg.MaxCooldownSeconds < cfg.CooldownSeconds {
		return errors.New("cooldown.max_cooldown_seconds must not be below cooldown_seconds")
	}
	return nil
}

type rejectConfig struct {
	StatusCode int    `json:"status_code"`
	Message    string `json:"message"`
	Until      string `json:"until"`
}

func validateReject(raw json.RawMessage) error {
	var cfg rejectConfig
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return errors.New("reject config is malformed")
	}
	if cfg.StatusCode != 0 && (cfg.StatusCode < 400 || cfg.StatusCode > 599) {
		return errors.New("reject.status_code must be between 400 and 599")
	}
	if cfg.Until != "" {
		if _, err := time.Parse(time.RFC3339, cfg.Until); err != nil {
			return errors.New("reject.until must be an RFC3339 timestamp")
		}
	}
	return nil
}

func validateAction(action string) error {
	switch action {
	case "", "skip", "reject":
		return nil
	}
	return errors.New("action must be skip or reject")
}
