package relay

import (
	"context"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/fishpond-studio/Weirgate/internal/channel"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAutoDisableMatch(t *testing.T) {
	t.Parallel()
	ad := channel.AutoDisable{
		Enabled:        true,
		Threshold:      3,
		LatencySeconds: 2,
		StatusCodes:    []int{429, 503},
		Keywords:       []string{"Quota", "billing"},
	}

	assert.True(t, autoDisableMatch(ad, 200, 3*time.Second, ""), "slow success matches latency")
	assert.False(t, autoDisableMatch(ad, 200, 1*time.Second, ""))
	assert.True(t, autoDisableMatch(ad, 429, 10*time.Millisecond, ""))
	assert.False(t, autoDisableMatch(ad, 500, 10*time.Millisecond, ""))
	assert.True(t, autoDisableMatch(ad, 400, 10*time.Millisecond, "upstream: QUOTA exceeded"), "keywords are case-insensitive")
	assert.True(t, autoDisableMatch(ad, 400, 10*time.Millisecond, "Billing hard limit"))
	assert.False(t, autoDisableMatch(ad, 400, 10*time.Millisecond, "invalid api key"))

	ad.LatencySeconds = 0
	assert.False(t, autoDisableMatch(ad, 200, time.Hour, ""), "zero latency threshold disables the check")
}

func TestAutoDisableTrackerStreaks(t *testing.T) {
	t.Parallel()
	var tr autoDisableTracker

	assert.False(t, tr.note(1, true, 3))
	assert.False(t, tr.note(1, true, 3))
	assert.True(t, tr.note(1, true, 3), "third consecutive match triggers")
	assert.False(t, tr.note(1, true, 3), "streak resets after trigger")

	assert.False(t, tr.note(2, true, 3))
	assert.False(t, tr.note(2, false, 3), "non-match resets")
	assert.False(t, tr.note(2, true, 3))
	assert.False(t, tr.note(2, true, 3))
	assert.True(t, tr.note(2, true, 3))
}

type recordingDisabler struct {
	mu      sync.Mutex
	ids     []int64
	audits  []channel.AuditEntry
	done    chan struct{}
	disable func()
}

func (d *recordingDisabler) DisableChannel(_ context.Context, id int64, audit channel.AuditEntry) (*channel.Record, error) {
	d.mu.Lock()
	d.ids = append(d.ids, id)
	d.audits = append(d.audits, audit)
	d.mu.Unlock()
	if d.disable != nil {
		d.disable()
	}
	close(d.done)
	return &channel.Record{ID: id, Status: channel.StatusDisabled}, nil
}

func TestNoteAutoDisable_TriggersDisableAndAudit(t *testing.T) {
	t.Parallel()
	disabler := &recordingDisabler{done: make(chan struct{})}
	var notified sync.WaitGroup
	notified.Add(1)
	r := New(Config{
		Disabler:    disabler,
		NotifyCache: func() { notified.Done() },
		Logger:      slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	ch := &channel.Channel{
		ID:   7,
		Name: "flaky",
		AutoDisable: channel.AutoDisable{
			Enabled:     true,
			Threshold:   2,
			StatusCodes: []int{503},
		},
	}

	r.noteAutoDisable(ch, 503, EndReasonError, time.Millisecond, "")
	r.noteAutoDisable(ch, 503, EndReasonError, time.Millisecond, "")

	select {
	case <-disabler.done:
	case <-time.After(2 * time.Second):
		t.Fatal("disable was not called")
	}
	notified.Wait()

	disabler.mu.Lock()
	require.Equal(t, []int64{7}, disabler.ids)
	assert.Equal(t, "channel.auto_disable", disabler.audits[0].Action)
	disabler.mu.Unlock()

	// Further matching failures must not disable again until a new streak.
	r.noteAutoDisable(ch, 503, EndReasonError, time.Millisecond, "")
	disabler.mu.Lock()
	assert.Len(t, disabler.ids, 1)
	disabler.mu.Unlock()
}

func TestNoteAutoDisable_DisabledOrNoDisablerIsNoop(t *testing.T) {
	t.Parallel()
	r := New(Config{Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	ch := &channel.Channel{ID: 1, AutoDisable: channel.AutoDisable{Enabled: true, Threshold: 1, StatusCodes: []int{500}}}
	r.noteAutoDisable(ch, 500, EndReasonError, time.Millisecond, "")

	disabler := &recordingDisabler{done: make(chan struct{})}
	r2 := New(Config{Disabler: disabler, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	ch2 := &channel.Channel{ID: 2, AutoDisable: channel.AutoDisable{Enabled: false, Threshold: 1, StatusCodes: []int{500}}}
	r2.noteAutoDisable(ch2, 500, EndReasonError, time.Millisecond, "")
	disabler.mu.Lock()
	assert.Empty(t, disabler.ids)
	disabler.mu.Unlock()
}

// TestNoteAutoDisable_ClientGoneIgnored guards the failure-semantics
// alignment with cooldown/health/usage errors: a client cancellation
// (transport 499, end_reason client_gone) is not an upstream failure, so it
// must neither advance nor reset the streak — even when the admin lists 499
// in status_codes or the cancelled request exceeded the latency threshold.
func TestNoteAutoDisable_ClientGoneIgnored(t *testing.T) {
	t.Parallel()
	disabler := &recordingDisabler{done: make(chan struct{})}
	r := New(Config{
		Disabler: disabler,
		Logger:   slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	ch := &channel.Channel{
		ID: 9,
		AutoDisable: channel.AutoDisable{
			Enabled:        true,
			Threshold:      2,
			LatencySeconds: 1,
			StatusCodes:    []int{499, 503},
		},
	}

	// Repeated cancellations hit both the 499 and the latency condition but
	// must never accumulate a streak or disable the channel.
	for i := 0; i < 5; i++ {
		r.noteAutoDisable(ch, 499, EndReasonClientGone, 10*time.Second, "context canceled")
	}
	r.autoDisable.mu.Lock()
	assert.Zero(t, r.autoDisable.streaks[ch.ID], "client_gone must not advance the streak")
	r.autoDisable.mu.Unlock()
	disabler.mu.Lock()
	assert.Empty(t, disabler.ids)
	disabler.mu.Unlock()

	// A cancellation between two real failures must not reset the streak:
	// 503 → client_gone → 503 still triggers at threshold 2.
	r.noteAutoDisable(ch, 503, EndReasonError, time.Millisecond, "")
	r.noteAutoDisable(ch, 499, EndReasonClientGone, 10*time.Second, "context canceled")
	r.noteAutoDisable(ch, 503, EndReasonError, time.Millisecond, "")

	select {
	case <-disabler.done:
	case <-time.After(2 * time.Second):
		t.Fatal("client cancellation broke the failure streak")
	}
	disabler.mu.Lock()
	assert.Equal(t, []int64{9}, disabler.ids)
	disabler.mu.Unlock()
}
