// Package notify holds the notification domain: settings persistence and,
// in later milestones, the dispatcher that delivers messages to IM channels.
//
// This file defines only the configuration surface. The notifier
// implementations (Telegram / Feishu / WeCom / Slack) and the rule-engine
// event hook land separately.
package notify

import (
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// Scene is the trigger category a notification belongs to. The set is fixed
// by the notify_settings CHECK constraint.
type Scene string

const (
	SceneUsageHourly    Scene = "usage_hourly"
	SceneUsageDaily     Scene = "usage_daily"
	SceneErrorRate      Scene = "error_rate"
	SceneChannelCircuit Scene = "channel_circuit"
	SceneRuleTrigger    Scene = "rule_trigger"
)

// Channel is a delivery target. The set is fixed by the notify_settings
// CHECK constraint.
type Channel string

const (
	ChannelTelegram Channel = "telegram"
	ChannelFeishu   Channel = "feishu"
	ChannelWecom    Channel = "wecom"
	ChannelSlack    Channel = "slack"
)

// MaxConfigBytes caps one setting's config payload. Notification config holds
// a handful of scalars (thresholds, chat ids); anything near this size is a
// mistake or an abuse, not a legitimate configuration.
//
// The cap is measured on the request's raw JSON bytes, before parsing. It is
// an abuse bound, not a storage guarantee: JSONB reorders keys and adds 4
// bytes of JEntry per key/value, so a document of short keys can occupy more
// on disk than the bytes that were sent.
const MaxConfigBytes = 4 << 10

// ErrInvalidSetting reports a setting that fails validation before it is
// written. Callers map it to a 400.
var ErrInvalidSetting = errors.New("invalid notify setting")

// Setting is one (scene, channel) notification configuration.
//
// Config carries non-sensitive parameters only. Credentials (bot tokens,
// webhook secrets) are supplied through environment variables and never
// stored here.
type Setting struct {
	ID        int64
	Scene     Scene
	Channel   Channel
	Enabled   bool
	Config    json.RawMessage
	UpdatedBy *int64
	UpdatedAt time.Time
}

// Validate checks the fields the handler cannot enforce at decode time.
// Config must be a JSON object: the per-scene field semantics are not
// pinned down yet, but a non-object is always a caller mistake.
func (s Setting) Validate() error {
	if !validScene(s.Scene) {
		return fmt.Errorf("%w: unknown scene %q", ErrInvalidSetting, s.Scene)
	}
	if !validChannel(s.Channel) {
		return fmt.Errorf("%w: unknown channel %q", ErrInvalidSetting, s.Channel)
	}
	if err := validateConfigObject(s.Config); err != nil {
		return err
	}
	return nil
}

// validateConfigObject rejects anything that is not a JSON object, including
// null, arrays, and scalars, and caps the size.
//
// The cap exists now rather than after the dispatcher lands: the only other
// bound is decodeJSON's 10MB body limit, and tightening an already-accepted
// size later would be a breaking change for stored rows.
func validateConfigObject(raw json.RawMessage) error {
	if len(raw) == 0 {
		return fmt.Errorf("%w: config is required", ErrInvalidSetting)
	}
	if len(raw) > MaxConfigBytes {
		return fmt.Errorf("%w: config exceeds %d bytes", ErrInvalidSetting, MaxConfigBytes)
	}
	var probe map[string]json.RawMessage
	if err := json.Unmarshal(raw, &probe); err != nil {
		return fmt.Errorf("%w: config must be a JSON object", ErrInvalidSetting)
	}
	// json.Unmarshal into a map accepts JSON null without error and leaves
	// probe nil, so reject that explicitly.
	if probe == nil {
		return fmt.Errorf("%w: config must be a JSON object", ErrInvalidSetting)
	}
	return nil
}

func validScene(s Scene) bool {
	switch s {
	case SceneUsageHourly, SceneUsageDaily, SceneErrorRate, SceneChannelCircuit, SceneRuleTrigger:
		return true
	}
	return false
}

func validChannel(c Channel) bool {
	switch c {
	case ChannelTelegram, ChannelFeishu, ChannelWecom, ChannelSlack:
		return true
	}
	return false
}
