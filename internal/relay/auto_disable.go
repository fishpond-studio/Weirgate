package relay

import (
	"context"
	"strings"
	"sync"
	"time"

	"github.com/fishpond-studio/Weirgate/internal/channel"
)

// ChannelDisabler persists an auto-disable decision with an audit entry.
type ChannelDisabler interface {
	DisableChannel(ctx context.Context, id int64, reason string, audit channel.AuditEntry) (*channel.Record, error)
	// DisableChannelKey takes one key out of rotation. It reports whether the
	// channel went down with it because no usable key was left.
	DisableChannelKey(ctx context.Context, channelID, keyID int64, cooldown time.Duration, audit channel.AuditEntry) (bool, error)
}

// autoDisableTracker counts consecutive condition-matching failures per
// channel. The streak lives in process memory: it resets on success, on a
// non-matching failure, on trigger, and on restart. Recovery is manual.
type autoDisableTracker struct {
	mu      sync.Mutex
	streaks map[int64]int
}

func (t *autoDisableTracker) note(id int64, matched bool, threshold int) (triggered bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.streaks == nil {
		t.streaks = map[int64]int{}
	}
	if !matched {
		delete(t.streaks, id)
		return false
	}
	t.streaks[id]++
	if t.streaks[id] < threshold {
		return false
	}
	delete(t.streaks, id)
	return true
}

// keyRef identifies one key inside one channel.
type keyRef struct {
	channel int64
	key     int64
}

// keyDisableTracker counts consecutive condition-matching failures per key.
//
// It is separate from autoDisableTracker so the two layers answer different
// questions: the channel streak asks "is this upstream broken", the key streak
// asks "is this credential broken". With a healthy pool the channel streak
// keeps resetting on the other keys' successes, so one revoked key does not
// take the channel down.
type keyDisableTracker struct {
	mu      sync.Mutex
	streaks map[keyRef]int
}

func (t *keyDisableTracker) note(id keyRef, matched bool, threshold int) (triggered bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.streaks == nil {
		t.streaks = map[keyRef]int{}
	}
	if !matched {
		delete(t.streaks, id)
		return false
	}
	t.streaks[id]++
	if t.streaks[id] < threshold {
		return false
	}
	delete(t.streaks, id)
	return true
}

// autoDisableMatch reports whether an attempt outcome hits any configured
// condition: latency over threshold, a listed status code, or an upstream
// error containing any keyword (case-insensitive).
func autoDisableMatch(ad channel.AutoDisable, statusCode int, latency time.Duration, upstreamErr string) bool {
	if ad.LatencySeconds > 0 && latency.Seconds() > ad.LatencySeconds {
		return true
	}
	return conditionsMatch(ad.StatusCodes, ad.Keywords, statusCode, upstreamErr)
}

// keyAutoDisableMatch reports whether an attempt outcome marks a key as broken.
//
// There is no latency condition here on purpose: a slow key still answers, so
// pulling it from the pool would only move the latency to the next key.
func keyAutoDisableMatch(ad channel.KeyAutoDisable, statusCode int, upstreamErr string) bool {
	return conditionsMatch(ad.StatusCodes, ad.Keywords, statusCode, upstreamErr)
}

func conditionsMatch(codes []int, keywords []string, statusCode int, upstreamErr string) bool {
	for _, code := range codes {
		if code == statusCode {
			return true
		}
	}
	if upstreamErr != "" {
		lower := strings.ToLower(upstreamErr)
		for _, kw := range keywords {
			if kw != "" && strings.Contains(lower, strings.ToLower(kw)) {
				return true
			}
		}
	}
	return false
}

// noteAutoDisable evaluates one finished attempt against the channel policy
// and disables the channel when the consecutive-failure threshold is reached.
// Client cancellations (client_gone) are ignored entirely, matching the
// failure semantics of cooldown, health and usage error metrics.
func (r *Relay) noteAutoDisable(ch *channel.Channel, statusCode int, endReason StreamEndReason, latency time.Duration, upstreamErr string) {
	ad := ch.AutoDisable
	if !ad.Enabled || r.disabler == nil {
		return
	}
	// A client going away is not an upstream failure: it must neither
	// advance nor reset the streak, even when the admin lists the
	// transport-level 499 in status_codes or the canceled request was slow.
	if endReason == EndReasonClientGone {
		return
	}
	matched := autoDisableMatch(ad, statusCode, latency, upstreamErr)
	if !r.autoDisable.note(ch.ID, matched, ad.Threshold) {
		return
	}

	r.logger.Warn("channel auto-disabled",
		"channel_id", ch.ID, "channel", ch.Name, "threshold", ad.Threshold)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_, err := r.disabler.DisableChannel(ctx, ch.ID, channel.DisableReasonAuto, channel.AuditEntry{
			Action: "channel.auto_disable",
		})
		if err != nil {
			r.logger.Error("auto-disable failed", "channel_id", ch.ID, "error", err)
			return
		}
		if r.notifyCache != nil {
			r.notifyCache()
		}
	}()
}

// noteKeyAutoDisable evaluates one finished attempt against the key policy and
// takes the key out of rotation when its consecutive-failure threshold is
// reached. When that was the last usable key the store disables the channel
// too, so a drained pool stops being scheduled instead of failing every
// request that lands on it.
func (r *Relay) noteKeyAutoDisable(ch *channel.Channel, key channel.Key, statusCode int, endReason StreamEndReason, upstreamErr string) {
	policy := ch.KeyPolicy
	if !policy.AutoDisable.Enabled || r.disabler == nil || key.ID == 0 {
		return
	}
	// Same rule as the channel layer: the client hanging up says nothing about
	// whether the credential works.
	if endReason == EndReasonClientGone {
		return
	}
	matched := keyAutoDisableMatch(policy.AutoDisable, statusCode, upstreamErr)
	if !r.keyDisable.note(keyRef{channel: ch.ID, key: key.ID}, matched, policy.AutoDisable.Threshold) {
		return
	}

	r.logger.Warn("channel key auto-disabled",
		"channel_id", ch.ID, "channel", ch.Name,
		"key_id", key.ID, "key_label", key.Label,
		"threshold", policy.AutoDisable.Threshold,
		"cooldown_minutes", policy.CooldownMinutes)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		channelDisabled, err := r.disabler.DisableChannelKey(ctx, ch.ID, key.ID, policy.Cooldown(), channel.AuditEntry{
			Action: "channel_key.auto_disable",
		})
		if err != nil {
			r.logger.Error("key auto-disable failed", "channel_id", ch.ID, "key_id", key.ID, "error", err)
			return
		}
		if channelDisabled {
			r.logger.Warn("channel auto-disabled: no usable key left",
				"channel_id", ch.ID, "channel", ch.Name)
		}
		if r.notifyCache != nil {
			r.notifyCache()
		}
	}()
}
