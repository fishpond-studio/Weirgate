package main

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/fishpond-studio/Weirgate/internal/usage"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type shutdownStore struct {
	mu      sync.Mutex
	records []usage.Record
}

func (s *shutdownStore) InsertUsageLogs(_ context.Context, records []usage.Record) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.records = append(s.records, records...)
	return nil
}

func (s *shutdownStore) InsertUsageLogsMissing(ctx context.Context, records []usage.Record) (int, error) {
	return len(records), s.InsertUsageLogs(ctx, records)
}

func (s *shutdownStore) all() []usage.Record {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]usage.Record(nil), s.records...)
}

// TestStopRecorderAfterHandlers_WaitsForLateEnqueue covers the shutdown race:
// a handler that outlives the Shutdown deadline enqueues its usage record at
// the very end; the recorder must still be running to flush it.
func TestStopRecorderAfterHandlers_WaitsForLateEnqueue(t *testing.T) {
	t.Parallel()
	store := &shutdownStore{}
	r := usage.NewRecorder(store, usage.RecorderOptions{
		BatchSize:     func() int { return 1000 },
		FlushInterval: func() time.Duration { return time.Hour },
	})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); r.Run(ctx) }()

	var active activeTracker
	active.enter()
	go func() {
		defer active.exit()
		time.Sleep(100 * time.Millisecond) // handler still running after drain
		r.Enqueue(usage.Record{RequestID: "late", UserID: 1, CreatedAt: time.Now().UTC()})
	}()

	forced := false
	stopRecorderAfterHandlers(&active, 2*time.Second, func() { forced = true }, cancel, slog.Default())
	<-done

	assert.False(t, forced, "graceful drain must not force connections closed")
	records := store.all()
	require.Len(t, records, 1, "the late handler's record must be flushed, not dropped")
	assert.Equal(t, "late", records[0].RequestID)
}

func TestStopRecorderAfterHandlers_BoundedGrace(t *testing.T) {
	t.Parallel()
	var active activeTracker
	active.enter() // wedged handler, never completes even after forced close

	forced := make(chan struct{})
	canceled := make(chan struct{})
	start := time.Now()
	stopRecorderAfterHandlers(&active, 50*time.Millisecond, func() { close(forced) }, func() { close(canceled) }, slog.Default())

	select {
	case <-forced:
	default:
		t.Fatal("grace expiry must force connections closed before the second drain")
	}
	select {
	case <-canceled:
	default:
		t.Fatal("recorder must be canceled even when a handler wedges")
	}
	assert.GreaterOrEqual(t, time.Since(start), 100*time.Millisecond, "both bounded waits must run")
	assert.Less(t, time.Since(start), 2*time.Second, "grace waits must be bounded")
}

// TestStopRecorderAfterHandlers_ForcedCloseDrains covers the grace-expiry path:
// the handler finishes only once its connection is aborted (context canceled),
// and its final Enqueue must still be flushed before the recorder stops.
func TestStopRecorderAfterHandlers_ForcedCloseDrains(t *testing.T) {
	t.Parallel()
	store := &shutdownStore{}
	r := usage.NewRecorder(store, usage.RecorderOptions{
		BatchSize:     func() int { return 1000 },
		FlushInterval: func() time.Duration { return time.Hour },
	})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); r.Run(ctx) }()

	var active activeTracker
	active.enter()
	aborted := make(chan struct{})
	go func() {
		defer active.exit()
		<-aborted // handler observes the canceled request context
		r.Enqueue(usage.Record{RequestID: "aborted", UserID: 1, CreatedAt: time.Now().UTC()})
	}()

	stopRecorderAfterHandlers(&active, 50*time.Millisecond, func() { close(aborted) }, cancel, slog.Default())
	<-done

	records := store.all()
	require.Len(t, records, 1, "the aborted handler's final record must be flushed")
	assert.Equal(t, "aborted", records[0].RequestID)
}

func TestTrackActive_BlocksRecorderStopUntilHandlerDone(t *testing.T) {
	t.Parallel()
	var active activeTracker
	started := make(chan struct{})
	release := make(chan struct{})
	h := trackActive(&active, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		close(started)
		<-release
		w.WriteHeader(http.StatusOK)
	}))
	srv := httptest.NewServer(h)
	defer srv.Close()

	go func() {
		resp, err := http.Get(srv.URL)
		if err == nil {
			_ = resp.Body.Close()
		}
	}()
	<-started

	canceled := make(chan struct{})
	go stopRecorderAfterHandlers(&active, 2*time.Second, func() {}, func() { close(canceled) }, slog.Default())

	select {
	case <-canceled:
		t.Fatal("recorder stopped while a handler was still active")
	case <-time.After(50 * time.Millisecond):
	}
	close(release)
	select {
	case <-canceled:
	case <-time.After(2 * time.Second):
		t.Fatal("recorder not stopped after the handler finished")
	}
}

// TestActiveTracker_ConcurrentChurn exercises repeated 0→1→0 transitions while
// a waiter is parked — the pattern that panics or misses Adds with
// sync.WaitGroup ("Add from zero concurrent with Wait"). Run with -race.
func TestActiveTracker_ConcurrentChurn(t *testing.T) {
	t.Parallel()
	var active activeTracker
	stop := make(chan struct{})
	var churn sync.WaitGroup
	for i := 0; i < 4; i++ {
		churn.Add(1)
		go func() {
			defer churn.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				active.enter()
				active.exit()
			}
		}()
	}
	for i := 0; i < 20; i++ {
		active.wait(10 * time.Millisecond) // drained or timed out: both legal mid-churn
	}
	close(stop)
	churn.Wait()
	assert.True(t, active.wait(time.Second), "tracker must drain after churn stops")
}
