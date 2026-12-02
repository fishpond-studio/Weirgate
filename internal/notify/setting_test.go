package notify

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSettingValidate_AcceptsEveryAllowedPair(t *testing.T) {
	scenes := []Scene{SceneUsageHourly, SceneUsageDaily, SceneErrorRate, SceneChannelCircuit, SceneRuleTrigger}
	channels := []Channel{ChannelTelegram, ChannelFeishu, ChannelWecom, ChannelSlack}

	for _, scene := range scenes {
		for _, channel := range channels {
			s := Setting{Scene: scene, Channel: channel, Config: json.RawMessage(`{}`)}
			require.NoError(t, s.Validate(), "%s/%s should be valid", scene, channel)
		}
	}
}

func TestSettingValidate_RejectsUnknownScene(t *testing.T) {
	s := Setting{Scene: "weekly_digest", Channel: ChannelSlack, Config: json.RawMessage(`{}`)}
	err := s.Validate()
	require.ErrorIs(t, err, ErrInvalidSetting)
	assert.Contains(t, err.Error(), "unknown scene")
}

func TestSettingValidate_RejectsUnknownChannel(t *testing.T) {
	s := Setting{Scene: SceneErrorRate, Channel: "email", Config: json.RawMessage(`{}`)}
	err := s.Validate()
	require.ErrorIs(t, err, ErrInvalidSetting)
	assert.Contains(t, err.Error(), "unknown channel")
}

func TestSettingValidate_ConfigMustBeObject(t *testing.T) {
	cases := []struct {
		name string
		raw  string
	}{
		{"missing", ``},
		{"null", `null`},
		{"array", `[1,2]`},
		{"string", `"hello"`},
		{"number", `42`},
		{"boolean", `true`},
		{"malformed", `{`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := Setting{Scene: SceneErrorRate, Channel: ChannelFeishu, Config: json.RawMessage(tc.raw)}
			err := s.Validate()
			require.ErrorIs(t, err, ErrInvalidSetting)
		})
	}
}

func TestSettingValidate_AcceptsNestedConfig(t *testing.T) {
	s := Setting{
		Scene:   SceneChannelCircuit,
		Channel: ChannelTelegram,
		Config:  json.RawMessage(`{"chat_id":"-100123","threshold":0.1,"nested":{"a":[1,2]}}`),
	}
	require.NoError(t, s.Validate())
}

func TestSettingValidate_DoesNotInspectConfigFields(t *testing.T) {
	// Per-scene field semantics are deliberately unvalidated for now; any
	// object passes. This pins the contract so a future stricter validator
	// is a conscious change.
	s := Setting{Scene: SceneUsageDaily, Channel: ChannelWecom, Config: json.RawMessage(`{"anything":true}`)}
	require.NoError(t, s.Validate())
}

func TestErrInvalidSetting_IsMatchable(t *testing.T) {
	err := Setting{Scene: "bad", Channel: ChannelSlack}.Validate()
	assert.True(t, errors.Is(err, ErrInvalidSetting))
}

func TestSettingValidate_ConfigSizeCap(t *testing.T) {
	// Exactly at the cap passes; one byte over fails. Both lengths are pinned
	// with Equal rather than an inequality, so a typo in the padding arithmetic
	// fails here instead of silently testing the wrong boundary. The cap is set
	// now so tightening it after the dispatcher lands is not a breaking change.
	const overhead = len(`{"pad":"`) + len(`"}`) // 10 bytes of JSON around the padding
	require.Equal(t, 10, overhead)

	fits := `{"pad":"` + strings.Repeat("x", MaxConfigBytes-overhead) + `"}`
	require.Equal(t, MaxConfigBytes, len(fits))
	s := Setting{Scene: SceneErrorRate, Channel: ChannelFeishu, Config: json.RawMessage(fits)}
	require.NoError(t, s.Validate())

	tooBig := `{"pad":"` + strings.Repeat("x", MaxConfigBytes-overhead+1) + `"}`
	require.Equal(t, MaxConfigBytes+1, len(tooBig))
	s.Config = json.RawMessage(tooBig)
	err := s.Validate()
	require.ErrorIs(t, err, ErrInvalidSetting)
	assert.Contains(t, err.Error(), "exceeds")
}
