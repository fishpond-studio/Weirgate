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

	var active sync.WaitGroup
	active.Add(1)
	go func() {
		defer active.Done()
		time.Sleep(100 * time.Millisecond) // handler still running after drain
		r.Enqueue(usage.Record{RequestID: "late", UserID: 1, CreatedAt: time.Now().UTC()})
	}()

	stopRecorderAfterHandlers(&active, 2*time.Second, cancel, slog.Default())
	<-done

	records := store.all()
	require.Len(t, records, 1, "the late handler's record must be flushed, not dropped")
	assert.Equal(t, "late", records[0].RequestID)
}

func TestStopRecorderAfterHandlers_BoundedGrace(t *testing.T) {
	t.Parallel()
	var active sync.WaitGroup
	active.Add(1) // wedged handler, never completes

	canceled := make(chan struct{})
	start := time.Now()
	stopRecorderAfterHandlers(&active, 50*time.Millisecond, func() { close(canceled) }, slog.Default())

	select {
	case <-canceled:
	default:
		t.Fatal("recorder must be canceled even when a handler wedges")
	}
	assert.GreaterOrEqual(t, time.Since(start), 50*time.Millisecond)
	assert.Less(t, time.Since(start), 2*time.Second, "grace wait must be bounded")
}

func TestTrackActive_BlocksRecorderStopUntilHandlerDone(t *testing.T) {
	t.Parallel()
	var active sync.WaitGroup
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
	go stopRecorderAfterHandlers(&active, 2*time.Second, func() { close(canceled) }, slog.Default())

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
