package config

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeStore struct {
	raw map[string]json.RawMessage
	err error
}

func (f *fakeStore) LoadSettings(context.Context) (map[string]json.RawMessage, error) {
	return f.raw, f.err
}

func TestDefaultSettings_Valid(t *testing.T) {
	s := DefaultSettings()
	require.NoError(t, s.Validate())
	assert.Equal(t, 100, s.RateLimit.TokenPerMinute)
	assert.Equal(t, 300, s.RateLimit.AdminPerMinute)
	assert.Equal(t, 10, s.Auth.LoginIPPerMinute)
}

func TestManager_StartsWithDefaults(t *testing.T) {
	m := NewManager(&fakeStore{})
	assert.Equal(t, 100, m.Get().RateLimit.TokenPerMinute)
}

func TestManager_AppliesOverrides(t *testing.T) {
	store := &fakeStore{raw: map[string]json.RawMessage{
		"rate_limit.token_per_minute": json.RawMessage(`50`),
		"auth.session_ttl":            json.RawMessage(`"2h"`),
	}}
	m := NewManager(store)
	require.NoError(t, m.Reload(context.Background()))

	assert.Equal(t, 50, m.Get().RateLimit.TokenPerMinute)
	assert.Equal(t, 2*time.Hour, m.Get().Auth.SessionTTL.Std())
	// Untouched keys keep defaults.
	assert.Equal(t, 300, m.Get().RateLimit.AdminPerMinute)
}

func TestManager_InvalidValueKeepsPrevious(t *testing.T) {
	store := &fakeStore{raw: map[string]json.RawMessage{
		"rate_limit.token_per_minute": json.RawMessage(`0`),
	}}
	m := NewManager(store)

	err := m.Reload(context.Background())
	require.Error(t, err)
	assert.Equal(t, 100, m.Get().RateLimit.TokenPerMinute, "invalid settings must not replace the snapshot")
}

func TestManager_BadJSONKeepsPrevious(t *testing.T) {
	store := &fakeStore{raw: map[string]json.RawMessage{
		"auth.session_ttl": json.RawMessage(`30`), // number, not a duration string
	}}
	m := NewManager(store)

	err := m.Reload(context.Background())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "auth.session_ttl")
}

func TestManager_StoreErrorKeepsPrevious(t *testing.T) {
	m := NewManager(&fakeStore{err: errors.New("db down")})
	err := m.Reload(context.Background())
	require.Error(t, err)
	assert.Equal(t, 100, m.Get().RateLimit.TokenPerMinute)
}

func TestManager_UnknownKeysIgnored(t *testing.T) {
	store := &fakeStore{raw: map[string]json.RawMessage{
		"some.future.key": json.RawMessage(`true`),
	}}
	m := NewManager(store)
	require.NoError(t, m.Reload(context.Background()))
	assert.Equal(t, 100, m.Get().RateLimit.TokenPerMinute)
}

func TestManager_ConcurrentReadsDuringReload(t *testing.T) {
	m := NewManager(&fakeStore{raw: map[string]json.RawMessage{
		"rate_limit.token_per_minute": json.RawMessage(`50`),
	}})

	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 1000; i++ {
			_ = m.Reload(context.Background())
		}
	}()

	for i := 0; i < 1000; i++ {
		s := m.Get()
		// Every snapshot must be internally consistent.
		assert.Contains(t, []int{50, 100}, s.RateLimit.TokenPerMinute)
		assert.Equal(t, 300, s.RateLimit.AdminPerMinute)
	}
	<-done
}

func TestValidate_RejectsNonPositive(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*Settings)
	}{
		{"token", func(s *Settings) { s.RateLimit.TokenPerMinute = 0 }},
		{"admin", func(s *Settings) { s.RateLimit.AdminPerMinute = -1 }},
		{"ip", func(s *Settings) { s.RateLimit.IPPerMinute = 0 }},
		{"login", func(s *Settings) { s.Auth.LoginIPPerMinute = 0 }},
		{"session ttl", func(s *Settings) { s.Auth.SessionTTL = Duration(0) }},
		{"max retries high", func(s *Settings) { s.Relay.MaxRetries = 6 }},
		{"default max tokens", func(s *Settings) { s.Relay.DefaultMaxOutputTokens = 0 }},
		{"connect timeout", func(s *Settings) { s.Relay.UpstreamConnectTimeout = Duration(100 * time.Millisecond) }},
		{"first byte timeout", func(s *Settings) { s.Relay.UpstreamFirstByteTimeout = Duration(0) }},
		{"non stream timeout", func(s *Settings) { s.Relay.NonStreamTimeout = Duration(5 * time.Second) }},
		{"stream idle timeout", func(s *Settings) { s.Relay.StreamIdleTimeout = Duration(5 * time.Second) }},
		{"max body bytes", func(s *Settings) { s.Relay.MaxRequestBodyBytes = 100 }},
		{"usage snapshot interval", func(s *Settings) { s.Rules.UsageSnapshotInterval = Duration(0) }},
		{"usage snapshot stale", func(s *Settings) { s.Rules.UsageSnapshotStaleAfter = Duration(time.Second) }},
		{"health window", func(s *Settings) { s.Channel.HealthWindow = Duration(time.Second) }},
		{"usage batch size zero", func(s *Settings) { s.Usage.BatchSize = 0 }},
		{"usage batch size high", func(s *Settings) { s.Usage.BatchSize = 1001 }},
		{"usage flush interval", func(s *Settings) { s.Usage.FlushInterval = Duration(time.Millisecond) }},
		{"usage retain days low", func(s *Settings) { s.Usage.RetainDays = 6 }},
		{"usage retain days high", func(s *Settings) { s.Usage.RetainDays = 366 }},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := DefaultSettings()
			tt.mutate(&s)
			require.Error(t, s.Validate())
		})
	}
}

func TestDuration_JSONRoundTrip(t *testing.T) {
	var d Duration
	require.NoError(t, json.Unmarshal([]byte(`"90s"`), &d))
	assert.Equal(t, 90*time.Second, d.Std())

	out, err := json.Marshal(d)
	require.NoError(t, err)
	assert.Equal(t, `"1m30s"`, string(out))
}

func TestManager_AppliesUsageAndChannelOverrides(t *testing.T) {
	store := &fakeStore{raw: map[string]json.RawMessage{
		"usage.batch_size":      json.RawMessage(`250`),
		"usage.flush_interval":  json.RawMessage(`"1s"`),
		"usage.retain_days":     json.RawMessage(`30`),
		"channel.health_window": json.RawMessage(`"10m"`),
	}}
	m := NewManager(store)
	require.NoError(t, m.Reload(context.Background()))

	s := m.Get()
	assert.Equal(t, 250, s.Usage.BatchSize)
	assert.Equal(t, time.Second, s.Usage.FlushInterval.Std())
	assert.Equal(t, 30, s.Usage.RetainDays)
	assert.Equal(t, 10*time.Minute, s.Channel.HealthWindow.Std())
}

func TestDefaultSettings_UsageDefaults(t *testing.T) {
	s := DefaultSettings()
	assert.Equal(t, 100, s.Usage.BatchSize)
	assert.Equal(t, 500*time.Millisecond, s.Usage.FlushInterval.Std())
	assert.Equal(t, 90, s.Usage.RetainDays)
	assert.Equal(t, 5*time.Minute, s.Channel.HealthWindow.Std())
}

func TestValidateUpdate_AcceptsValidValues(t *testing.T) {
	m := NewManager(&fakeStore{})
	require.NoError(t, m.ValidateUpdate("relay.max_retries", json.RawMessage(`3`)))
	require.NoError(t, m.ValidateUpdate("auth.session_ttl", json.RawMessage(`"2h"`)))
	require.NoError(t, m.ValidateUpdate("rate_limit.model_per_minute", json.RawMessage(`{"gpt-4o": 10}`)))
	assert.Equal(t, 2, m.Get().Relay.MaxRetries, "validation must not mutate the snapshot")
}

func TestValidateUpdate_RejectsUnknownKey(t *testing.T) {
	m := NewManager(&fakeStore{})
	err := m.ValidateUpdate("some.future.key", json.RawMessage(`true`))
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrUnknownSetting)
}

func TestValidateUpdate_RejectsWrongType(t *testing.T) {
	m := NewManager(&fakeStore{})
	require.Error(t, m.ValidateUpdate("relay.max_retries", json.RawMessage(`"two"`)))
	require.Error(t, m.ValidateUpdate("auth.session_ttl", json.RawMessage(`30`)))
	require.Error(t, m.ValidateUpdate("auth.session_ttl", json.RawMessage(`"banana"`)))
	require.Error(t, m.ValidateUpdate("rate_limit.model_per_minute", json.RawMessage(`5`)))
}

func TestValidateUpdate_RejectsOutOfRange(t *testing.T) {
	m := NewManager(&fakeStore{})
	require.Error(t, m.ValidateUpdate("relay.max_retries", json.RawMessage(`6`)))
	require.Error(t, m.ValidateUpdate("rate_limit.token_per_minute", json.RawMessage(`0`)))
	require.Error(t, m.ValidateUpdate("usage.retain_days", json.RawMessage(`366`)))
	require.Error(t, m.ValidateUpdate("rate_limit.model_per_minute", json.RawMessage(`{"gpt-4o": 0}`)))
}

func TestValidateUpdate_DoesNotMutateSharedMap(t *testing.T) {
	store := &fakeStore{raw: map[string]json.RawMessage{
		"rate_limit.model_per_minute": json.RawMessage(`{"gpt-4o": 10}`),
	}}
	m := NewManager(store)
	require.NoError(t, m.Reload(context.Background()))

	require.Error(t, m.ValidateUpdate("rate_limit.model_per_minute", json.RawMessage(`{"gpt-4o": 0}`)))
	assert.Equal(t, map[string]int{"gpt-4o": 10}, m.Get().RateLimit.ModelPerMinute)
}

func TestSettingsHeatmapValidation(t *testing.T) {
	t.Parallel()
	valid := DefaultSettings()
	require.NoError(t, valid.Validate())

	badMode := DefaultSettings()
	badMode.Heatmap.ThresholdMode = "bogus"
	assert.Error(t, badMode.Validate())

	badValue := DefaultSettings()
	badValue.Heatmap.ThresholdValue = 0
	assert.Error(t, badValue.Validate())

	badMonth := DefaultSettings()
	badMonth.Heatmap.OldestMonth = "2026-13"
	assert.Error(t, badMonth.Validate())

	futureMonth := DefaultSettings()
	futureMonth.Heatmap.OldestMonth = time.Now().UTC().AddDate(0, 2, 0).Format("2006-01")
	assert.Error(t, futureMonth.Validate())

	oldMonth := DefaultSettings()
	oldMonth.Heatmap.OldestMonth = time.Now().UTC().AddDate(0, -30, 0).Format("2006-01")
	assert.Error(t, oldMonth.Validate())

	m := NewManager(nil)
	assert.ErrorIs(t, m.ValidateUpdate("heatmap.threshold_mode", []byte(`"manual"`)), nil)
	assert.Error(t, m.ValidateUpdate("heatmap.threshold_mode", []byte(`"bogus"`)))
	assert.Error(t, m.ValidateUpdate("heatmap.oldest_month", []byte(`"nope"`)))
}
