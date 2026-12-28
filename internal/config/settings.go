// Package config loads startup configuration from the environment and
// runtime-tunable configuration from the settings table.
package config

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync/atomic"
	"time"
)

// Settings is the runtime-tunable configuration snapshot.
//
// It is replaced wholesale on reload so a reader never observes a half-applied
// update, which is the failure mode of updating individual keys in place.
type Settings struct {
	Auth struct {
		SessionTTL       Duration `json:"session_ttl"`
		LoginIPPerMinute int      `json:"login_ip_per_minute"`
	} `json:"auth"`

	RateLimit struct {
		TokenPerMinute int            `json:"token_per_minute"`
		ModelPerMinute map[string]int `json:"model_per_minute"`
		AdminPerMinute int            `json:"admin_per_minute"`
		IPPerMinute    int            `json:"ip_per_minute"`
	} `json:"rate_limit"`

	Relay struct {
		MaxRetries               int      `json:"max_retries"`
		DefaultMaxOutputTokens   int      `json:"default_max_output_tokens"`
		UpstreamConnectTimeout   Duration `json:"upstream_connect_timeout"`
		UpstreamFirstByteTimeout Duration `json:"upstream_first_byte_timeout"`
		NonStreamTimeout         Duration `json:"non_stream_timeout"`
		StreamIdleTimeout        Duration `json:"stream_idle_timeout"`
		MaxRequestBodyBytes      int64    `json:"max_request_body_bytes"`
		// ModelAllowlist, when non-empty, restricts the gateway to these model
		// names. Requests for any other model are rejected with model_not_found
		// before channel selection. Empty means every routed model is allowed.
		ModelAllowlist []string `json:"model_allowlist"`
	} `json:"relay"`

	Rules struct {
		UsageSnapshotInterval   Duration `json:"usage_snapshot_interval"`
		UsageSnapshotStaleAfter Duration `json:"usage_snapshot_stale_after"`
	} `json:"rules"`

	Channel struct {
		HealthWindow Duration `json:"health_window"`
	} `json:"channel"`

	Usage struct {
		BatchSize     int      `json:"batch_size"`
		FlushInterval Duration `json:"flush_interval"`
		RetainDays    int      `json:"retain_days"`
	} `json:"usage"`

	Ranking struct {
		UserRankingEnabled int `json:"user_ranking_enabled"`
	} `json:"ranking"`

	Heatmap struct {
		ThresholdMode  string `json:"threshold_mode"`
		ThresholdValue int64  `json:"threshold_value"`
		OldestMonth    string `json:"oldest_month"`
	} `json:"heatmap"`
}

// Duration is a time.Duration that marshals as a Go duration string ("30s").
type Duration time.Duration

// UnmarshalJSON parses a duration string.
func (d *Duration) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return fmt.Errorf("duration must be a string like \"30s\": %w", err)
	}
	parsed, err := time.ParseDuration(s)
	if err != nil {
		return err
	}
	*d = Duration(parsed)
	return nil
}

// MarshalJSON writes a duration string.
func (d Duration) MarshalJSON() ([]byte, error) {
	return json.Marshal(time.Duration(d).String())
}

// Std returns the value as a time.Duration.
func (d Duration) Std() time.Duration { return time.Duration(d) }

// DefaultSettings returns the values used when the settings table is empty.
func DefaultSettings() Settings {
	var s Settings
	s.Auth.SessionTTL = Duration(7 * 24 * time.Hour)
	s.Auth.LoginIPPerMinute = 10
	s.RateLimit.TokenPerMinute = 100
	s.RateLimit.ModelPerMinute = map[string]int{}
	s.RateLimit.AdminPerMinute = 300
	s.RateLimit.IPPerMinute = 20
	s.Relay.MaxRetries = 2
	s.Relay.DefaultMaxOutputTokens = 4096
	s.Relay.UpstreamConnectTimeout = Duration(10 * time.Second)
	s.Relay.UpstreamFirstByteTimeout = Duration(30 * time.Second)
	s.Relay.NonStreamTimeout = Duration(5 * time.Minute)
	s.Relay.StreamIdleTimeout = Duration(60 * time.Second)
	s.Relay.MaxRequestBodyBytes = 10 * 1024 * 1024
	s.Relay.ModelAllowlist = nil
	s.Rules.UsageSnapshotInterval = Duration(60 * time.Second)
	s.Rules.UsageSnapshotStaleAfter = Duration(5 * time.Minute)
	s.Channel.HealthWindow = Duration(5 * time.Minute)
	s.Usage.BatchSize = 100
	s.Usage.FlushInterval = Duration(500 * time.Millisecond)
	s.Usage.RetainDays = 90
	s.Ranking.UserRankingEnabled = 1
	s.Heatmap.ThresholdMode = "auto"
	s.Heatmap.ThresholdValue = 1000
	return s
}

// Validate rejects values that would disable protection or break behavior.
func (s *Settings) Validate() error {
	if s.Auth.SessionTTL.Std() < time.Hour || s.Auth.SessionTTL.Std() > 720*time.Hour {
		return errors.New("auth.session_ttl must be between 1h and 720h")
	}
	if s.Auth.LoginIPPerMinute <= 0 {
		return errors.New("auth.login_ip_per_minute must be positive")
	}
	if s.RateLimit.TokenPerMinute <= 0 {
		return errors.New("rate_limit.token_per_minute must be positive")
	}
	if s.RateLimit.AdminPerMinute <= 0 {
		return errors.New("rate_limit.admin_per_minute must be positive")
	}
	if s.RateLimit.IPPerMinute <= 0 {
		return errors.New("rate_limit.ip_per_minute must be positive")
	}
	for model, limit := range s.RateLimit.ModelPerMinute {
		if model == "" || limit <= 0 {
			return fmt.Errorf("rate_limit.model_per_minute has an invalid entry %q", model)
		}
	}
	if s.Relay.MaxRetries < 0 || s.Relay.MaxRetries > 5 {
		return errors.New("relay.max_retries must be between 0 and 5")
	}
	if s.Relay.DefaultMaxOutputTokens < 1 || s.Relay.DefaultMaxOutputTokens > 65536 {
		return errors.New("relay.default_max_output_tokens must be between 1 and 65536")
	}
	if s.Relay.UpstreamConnectTimeout.Std() < time.Second || s.Relay.UpstreamConnectTimeout.Std() > 60*time.Second {
		return errors.New("relay.upstream_connect_timeout must be between 1s and 60s")
	}
	if s.Relay.UpstreamFirstByteTimeout.Std() < time.Second || s.Relay.UpstreamFirstByteTimeout.Std() > 300*time.Second {
		return errors.New("relay.upstream_first_byte_timeout must be between 1s and 300s")
	}
	if s.Relay.NonStreamTimeout.Std() < 10*time.Second || s.Relay.NonStreamTimeout.Std() > 3600*time.Second {
		return errors.New("relay.non_stream_timeout must be between 10s and 3600s")
	}
	if s.Relay.StreamIdleTimeout.Std() < 10*time.Second || s.Relay.StreamIdleTimeout.Std() > 600*time.Second {
		return errors.New("relay.stream_idle_timeout must be between 10s and 600s")
	}
	if s.Relay.MaxRequestBodyBytes < 1024 || s.Relay.MaxRequestBodyBytes > 100*1024*1024 {
		return errors.New("relay.max_request_body_bytes must be between 1024 and 104857600")
	}
	seenModel := make(map[string]struct{}, len(s.Relay.ModelAllowlist))
	for _, m := range s.Relay.ModelAllowlist {
		if strings.TrimSpace(m) == "" {
			return errors.New("relay.model_allowlist must not contain empty entries")
		}
		if _, dup := seenModel[m]; dup {
			return fmt.Errorf("relay.model_allowlist has a duplicate entry %q", m)
		}
		seenModel[m] = struct{}{}
	}
	if s.Rules.UsageSnapshotInterval.Std() < time.Second || s.Rules.UsageSnapshotInterval.Std() > time.Hour {
		return errors.New("rules.usage_snapshot_interval must be between 1s and 1h")
	}
	if s.Rules.UsageSnapshotStaleAfter.Std() < 10*time.Second || s.Rules.UsageSnapshotStaleAfter.Std() > 24*time.Hour {
		return errors.New("rules.usage_snapshot_stale_after must be between 10s and 24h")
	}
	if s.Channel.HealthWindow.Std() < time.Minute || s.Channel.HealthWindow.Std() > time.Hour {
		return errors.New("channel.health_window must be between 1m and 1h")
	}
	if s.Usage.BatchSize < 1 || s.Usage.BatchSize > 1000 {
		return errors.New("usage.batch_size must be between 1 and 1000")
	}
	if s.Usage.FlushInterval.Std() < 50*time.Millisecond || s.Usage.FlushInterval.Std() > 10*time.Second {
		return errors.New("usage.flush_interval must be between 50ms and 10s")
	}
	if s.Usage.RetainDays < 7 || s.Usage.RetainDays > 365 {
		return errors.New("usage.retain_days must be between 7 and 365")
	}
	if s.Ranking.UserRankingEnabled != 0 && s.Ranking.UserRankingEnabled != 1 {
		return errors.New("ranking.user_ranking_enabled must be 0 or 1")
	}
	if s.Heatmap.ThresholdMode != "auto" && s.Heatmap.ThresholdMode != "manual" {
		return errors.New("heatmap.threshold_mode must be auto or manual")
	}
	if s.Heatmap.ThresholdValue < 1 || s.Heatmap.ThresholdValue > 1000000000000 {
		return errors.New("heatmap.threshold_value must be between 1 and 1000000000000")
	}
	if s.Heatmap.OldestMonth != "" {
		month, err := time.Parse("2006-01", s.Heatmap.OldestMonth)
		if err != nil {
			return errors.New("heatmap.oldest_month must be empty or YYYY-MM")
		}
		now := time.Now().UTC()
		latest := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
		if month.After(latest) || month.Before(latest.AddDate(0, -23, 0)) {
			return errors.New("heatmap.oldest_month must be within the last 24 months")
		}
	}
	return nil
}

// SettingsStore loads raw settings rows.
type SettingsStore interface {
	LoadSettings(ctx context.Context) (map[string]json.RawMessage, error)
}

// SettingRow is one settings row with its update metadata.
type SettingRow struct {
	Key       string
	Value     json.RawMessage
	UpdatedAt time.Time
	UpdatedBy *int64
}

// Manager holds the current settings snapshot.
type Manager struct {
	store   SettingsStore
	current atomic.Pointer[Settings]
	trigger chan struct{}
	now     func() time.Time
}

// NewManager builds a Manager seeded with defaults.
func NewManager(store SettingsStore) *Manager {
	m := &Manager{store: store, trigger: make(chan struct{}, 1), now: time.Now}
	def := DefaultSettings()
	m.current.Store(&def)
	return m
}

// Get returns the current snapshot. It never returns nil.
func (m *Manager) Get() *Settings { return m.current.Load() }

// Reload loads settings and swaps the snapshot atomically.
// A validation failure keeps the previous snapshot in place.
func (m *Manager) Reload(ctx context.Context) error {
	s, err := m.load(ctx)
	if err != nil {
		return err
	}
	m.current.Store(s)
	return nil
}

func (m *Manager) load(ctx context.Context) (*Settings, error) {
	raw, err := m.store.LoadSettings(ctx)
	if err != nil {
		return nil, fmt.Errorf("load settings: %w", err)
	}

	s := DefaultSettings()
	apply := func(key string, dst any) error {
		v, ok := raw[key]
		if !ok {
			return nil
		}
		if err := json.Unmarshal(v, dst); err != nil {
			return fmt.Errorf("decode setting %s: %w", key, err)
		}
		return nil
	}

	keys := settingTargets(&s)
	for key, dst := range keys {
		if err := apply(key, dst); err != nil {
			return nil, err
		}
	}
	for key := range raw {
		if _, known := keys[key]; !known {
			slog.Warn("ignoring unknown setting", "key", key)
		}
	}

	if err := s.Validate(); err != nil {
		return nil, err
	}
	return &s, nil
}

// settingTargets maps every writable setting key to its field in s.
func settingTargets(s *Settings) map[string]any {
	return map[string]any{
		"auth.session_ttl":                  &s.Auth.SessionTTL,
		"auth.login_ip_per_minute":          &s.Auth.LoginIPPerMinute,
		"rate_limit.token_per_minute":       &s.RateLimit.TokenPerMinute,
		"rate_limit.model_per_minute":       &s.RateLimit.ModelPerMinute,
		"rate_limit.admin_per_minute":       &s.RateLimit.AdminPerMinute,
		"rate_limit.ip_per_minute":          &s.RateLimit.IPPerMinute,
		"relay.max_retries":                 &s.Relay.MaxRetries,
		"relay.default_max_output_tokens":   &s.Relay.DefaultMaxOutputTokens,
		"relay.upstream_connect_timeout":    &s.Relay.UpstreamConnectTimeout,
		"relay.upstream_first_byte_timeout": &s.Relay.UpstreamFirstByteTimeout,
		"relay.non_stream_timeout":          &s.Relay.NonStreamTimeout,
		"relay.stream_idle_timeout":         &s.Relay.StreamIdleTimeout,
		"relay.max_request_body_bytes":      &s.Relay.MaxRequestBodyBytes,
		"relay.model_allowlist":             &s.Relay.ModelAllowlist,
		"rules.usage_snapshot_interval":     &s.Rules.UsageSnapshotInterval,
		"rules.usage_snapshot_stale_after":  &s.Rules.UsageSnapshotStaleAfter,
		"channel.health_window":             &s.Channel.HealthWindow,
		"usage.batch_size":                  &s.Usage.BatchSize,
		"usage.flush_interval":              &s.Usage.FlushInterval,
		"usage.retain_days":                 &s.Usage.RetainDays,
		"ranking.user_ranking_enabled":      &s.Ranking.UserRankingEnabled,
		"heatmap.threshold_mode":            &s.Heatmap.ThresholdMode,
		"heatmap.threshold_value":           &s.Heatmap.ThresholdValue,
		"heatmap.oldest_month":              &s.Heatmap.OldestMonth,
	}
}

// ErrUnknownSetting is returned when a key is not in the whitelist.
var ErrUnknownSetting = errors.New("unknown setting key")

// ValidateUpdate checks a proposed key/value against the whitelist, the
// field's JSON type, and the range rules, without touching the snapshot.
func (m *Manager) ValidateUpdate(key string, value json.RawMessage) error {
	s := *m.Get()
	// json.Unmarshal merges into an existing map; start fresh so validation
	// never mutates the shared snapshot's map.
	s.RateLimit.ModelPerMinute = nil
	dst, ok := settingTargets(&s)[key]
	if !ok {
		return fmt.Errorf("%w: %s", ErrUnknownSetting, key)
	}
	if err := json.Unmarshal(value, dst); err != nil {
		return fmt.Errorf("invalid value for %s: %w", key, err)
	}
	return s.Validate()
}

// NotifyChange asks the reload loop to refresh immediately.
func (m *Manager) NotifyChange() {
	select {
	case m.trigger <- struct{}{}:
	default:
	}
}

// Run refreshes settings periodically and on demand until ctx is canceled.
func (m *Manager) Run(ctx context.Context, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			m.reloadAndLog(ctx)
		case <-m.trigger:
			m.reloadAndLog(ctx)
		}
	}
}

func (m *Manager) reloadAndLog(ctx context.Context) {
	if err := m.Reload(ctx); err != nil {
		slog.Error("settings reload failed, keeping previous", "err", err)
	}
}
