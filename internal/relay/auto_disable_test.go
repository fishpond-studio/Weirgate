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
	keyIDs          []keyRef
	keyAudits       []channel.AuditEntry
	keyCooldowns    []time.Duration
	keyDone         chan struct{}
	disableKey      func()
	channelWentDown bool
	mu              sync.Mutex
	ids             []int64
	audits          []channel.AuditEntry
	done            chan struct{}
	disable         func()
}

func (d *recordingDisabler) DisableChannel(_ context.Context, id int64, _ string, audit channel.AuditEntry) (*channel.Record, error) {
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
// in status_codes or the canceled request exceeded the latency threshold.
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

// testKeys builds the single-key pool the relay tests use.
func testKeys(secret string) []channel.Key {
	return []channel.Key{{ID: 1, Secret: secret, Status: channel.StatusEnabled}}
}

func (d *recordingDisabler) DisableChannelKey(
	_ context.Context,
	channelID, keyID int64,
	cooldown time.Duration,
	audit channel.AuditEntry,
) (bool, error) {
	d.mu.Lock()
	d.keyIDs = append(d.keyIDs, keyRef{channel: channelID, key: keyID})
	d.keyAudits = append(d.keyAudits, audit)
	d.keyCooldowns = append(d.keyCooldowns, cooldown)
	d.mu.Unlock()
	if d.disableKey != nil {
		d.disableKey()
	}
	if d.keyDone != nil {
		close(d.keyDone)
	}
	return d.channelWentDown, nil
}

func newKeyTestChannel(keys ...channel.Key) *channel.Channel {
	return &channel.Channel{
		ID:   7,
		Name: "pool",
		Keys: keys,
		KeyPolicy: channel.KeyPolicy{
			Strategy: channel.KeyStrategyRoundRobin,
			AutoDisable: channel.KeyAutoDisable{
				Enabled:     true,
				Threshold:   2,
				StatusCodes: []int{401},
				Keywords:    []string{"invalid_api_key"},
			},
			CooldownMinutes: 15,
		},
	}
}

func TestNoteKeyAutoDisable_TriggersAfterThreshold(t *testing.T) {
	t.Parallel()
	disabler := &recordingDisabler{keyDone: make(chan struct{})}
	r := New(Config{Disabler: disabler, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	ch := newKeyTestChannel(channel.Key{ID: 11, Secret: "k", Status: channel.StatusEnabled})

	r.noteKeyAutoDisable(ch, ch.Keys[0], 401, EndReasonError, "")
	select {
	case <-disabler.keyDone:
		t.Fatal("one matching failure must not reach the threshold of two")
	case <-time.After(20 * time.Millisecond):
	}

	r.noteKeyAutoDisable(ch, ch.Keys[0], 401, EndReasonError, "")
	select {
	case <-disabler.keyDone:
	case <-time.After(2 * time.Second):
		t.Fatal("threshold reached but the key was not disabled")
	}

	disabler.mu.Lock()
	defer disabler.mu.Unlock()
	require.Len(t, disabler.keyIDs, 1)
	assert.Equal(t, keyRef{channel: 7, key: 11}, disabler.keyIDs[0])
	assert.Equal(t, "channel_key.auto_disable", disabler.keyAudits[0].Action)
	assert.Equal(t, 15*time.Minute, disabler.keyCooldowns[0])
	assert.Empty(t, disabler.ids, "a key failure must not disable the channel by itself")
}

func TestNoteKeyAutoDisable_SuccessResetsStreak(t *testing.T) {
	t.Parallel()
	disabler := &recordingDisabler{keyDone: make(chan struct{})}
	r := New(Config{Disabler: disabler, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	ch := newKeyTestChannel(channel.Key{ID: 11, Secret: "k", Status: channel.StatusEnabled})

	r.noteKeyAutoDisable(ch, ch.Keys[0], 401, EndReasonError, "")
	r.noteKeyAutoDisable(ch, ch.Keys[0], 200, EndReasonDone, "")
	r.noteKeyAutoDisable(ch, ch.Keys[0], 401, EndReasonError, "")

	select {
	case <-disabler.keyDone:
		t.Fatal("a success in between must reset the consecutive counter")
	case <-time.After(30 * time.Millisecond):
	}
}

func TestNoteKeyAutoDisable_IgnoresClientGone(t *testing.T) {
	t.Parallel()
	disabler := &recordingDisabler{keyDone: make(chan struct{})}
	r := New(Config{Disabler: disabler, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	// 499 is listed so the test proves the end-reason guard, not the matcher.
	ch := newKeyTestChannel(channel.Key{ID: 11, Secret: "k", Status: channel.StatusEnabled})
	ch.KeyPolicy.AutoDisable.StatusCodes = []int{499}

	r.noteKeyAutoDisable(ch, ch.Keys[0], 499, EndReasonClientGone, "")
	r.noteKeyAutoDisable(ch, ch.Keys[0], 499, EndReasonClientGone, "")

	select {
	case <-disabler.keyDone:
		t.Fatal("a client hanging up says nothing about the credential")
	case <-time.After(30 * time.Millisecond):
	}
}

func TestNoteKeyAutoDisable_MatchesKeyword(t *testing.T) {
	t.Parallel()
	disabler := &recordingDisabler{keyDone: make(chan struct{})}
	r := New(Config{Disabler: disabler, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	ch := newKeyTestChannel(channel.Key{ID: 11, Secret: "k", Status: channel.StatusEnabled})

	// A 400 carrying the keyword counts even though 400 is not listed.
	r.noteKeyAutoDisable(ch, ch.Keys[0], 400, EndReasonError, "Invalid_API_KEY supplied")
	r.noteKeyAutoDisable(ch, ch.Keys[0], 400, EndReasonError, "invalid_api_key")

	select {
	case <-disabler.keyDone:
	case <-time.After(2 * time.Second):
		t.Fatal("keyword match did not trigger")
	}
}

func TestNoteKeyAutoDisable_TracksKeysSeparately(t *testing.T) {
	t.Parallel()
	disabler := &recordingDisabler{keyDone: make(chan struct{})}
	r := New(Config{Disabler: disabler, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	ch := newKeyTestChannel(
		channel.Key{ID: 11, Secret: "a", Status: channel.StatusEnabled},
		channel.Key{ID: 12, Secret: "b", Status: channel.StatusEnabled},
	)

	// One revoked key in an otherwise healthy pool: its own streak grows while
	// the channel streak keeps resetting on the other key's successes.
	r.noteKeyAutoDisable(ch, ch.Keys[0], 401, EndReasonError, "")
	r.noteKeyAutoDisable(ch, ch.Keys[1], 200, EndReasonDone, "")
	r.noteKeyAutoDisable(ch, ch.Keys[0], 401, EndReasonError, "")

	select {
	case <-disabler.keyDone:
	case <-time.After(2 * time.Second):
		t.Fatal("the failing key was not disabled")
	}

	disabler.mu.Lock()
	defer disabler.mu.Unlock()
	require.Len(t, disabler.keyIDs, 1)
	assert.Equal(t, int64(11), disabler.keyIDs[0].key, "only the failing key may be pulled")
	assert.Empty(t, disabler.ids)
}

func TestNoteKeyAutoDisable_DisabledPolicyIsInert(t *testing.T) {
	t.Parallel()
	disabler := &recordingDisabler{keyDone: make(chan struct{})}
	r := New(Config{Disabler: disabler, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	ch := newKeyTestChannel(channel.Key{ID: 11, Secret: "k", Status: channel.StatusEnabled})
	ch.KeyPolicy.AutoDisable.Enabled = false

	r.noteKeyAutoDisable(ch, ch.Keys[0], 401, EndReasonError, "")
	r.noteKeyAutoDisable(ch, ch.Keys[0], 401, EndReasonError, "")

	select {
	case <-disabler.keyDone:
		t.Fatal("key auto-disable must stay off unless configured")
	case <-time.After(30 * time.Millisecond):
	}
}

func TestKeyAutoDisableMatch_HasNoLatencyCondition(t *testing.T) {
	t.Parallel()
	ad := channel.KeyAutoDisable{Enabled: true, Threshold: 1, StatusCodes: []int{401}}
	assert.False(t, keyAutoDisableMatch(ad, 200, ""), "a slow but successful key stays in the pool")
	assert.True(t, keyAutoDisableMatch(ad, 401, ""))
}
