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
	DisableChannel(ctx context.Context, id int64, audit channel.AuditEntry) (*channel.Record, error)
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

// autoDisableMatch reports whether an attempt outcome hits any configured
// condition: latency over threshold, a listed status code, or an upstream
// error containing any keyword (case-insensitive).
func autoDisableMatch(ad channel.AutoDisable, statusCode int, latency time.Duration, upstreamErr string) bool {
	if ad.LatencySeconds > 0 && latency.Seconds() > ad.LatencySeconds {
		return true
	}
	for _, code := range ad.StatusCodes {
		if code == statusCode {
			return true
		}
	}
	if upstreamErr != "" {
		lower := strings.ToLower(upstreamErr)
		for _, kw := range ad.Keywords {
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
	// transport-level 499 in status_codes or the cancelled request was slow.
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
		_, err := r.disabler.DisableChannel(ctx, ch.ID, channel.AuditEntry{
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
