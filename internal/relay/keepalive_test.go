package relay

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fishpond-studio/Weirgate/protocol/canon"
	"github.com/fishpond-studio/Weirgate/protocol/convert"
)

// shortKeepalive shrinks the keepalive interval for the duration of a test and
// restores it afterwards. Tests that rely on it must not run in parallel with
// each other (the var is package-global), so they are serial.
func shortKeepalive(t *testing.T, d time.Duration) {
	t.Helper()
	prev := sseKeepaliveInterval
	sseKeepaliveInterval = d
	t.Cleanup(func() { sseKeepaliveInterval = prev })
}

// keepaliveRecorder is a ResponseWriter that records bytes and signals each
// write, so a test can observe keepalives without racing the relay goroutine.
type keepaliveRecorder struct {
	header http.Header
	mu     sync.Mutex
	buf    strings.Builder
	wrote  chan string
	status int
}

func newKeepaliveRecorder() *keepaliveRecorder {
	return &keepaliveRecorder{header: http.Header{}, wrote: make(chan string, 64)}
}

func (r *keepaliveRecorder) Header() http.Header { return r.header }

func (r *keepaliveRecorder) WriteHeader(code int) {
	r.mu.Lock()
	if r.status == 0 {
		r.status = code
	}
	r.mu.Unlock()
}

func (r *keepaliveRecorder) Write(p []byte) (int, error) {
	r.mu.Lock()
	n, err := r.buf.Write(p)
	r.mu.Unlock()
	select {
	case r.wrote <- string(p):
	default:
	}
	return n, err
}

func (r *keepaliveRecorder) Flush() {}

func (r *keepaliveRecorder) body() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.buf.String()
}

// TestRelayCanonStream_EmitsKeepaliveWhileUpstreamIdle proves a downstream
// connection that would otherwise be silent (a reasoning model thinking, no
// events yet) still receives comment frames, and that those frames carry no
// data and do not count as chunks.
func TestRelayCanonStream_EmitsKeepaliveWhileUpstreamIdle(t *testing.T) {
	shortKeepalive(t, 20*time.Millisecond)

	events := make(chan canon.StreamEvent)
	w := newKeepaliveRecorder()
	status := NewStreamStatus(true)

	done := make(chan canon.Usage, 1)
	go func() {
		done <- relayCanonStream(
			context.Background(), func() {}, w, events,
			stubRenderer{}, status,
			// idleTimeout far longer than the keepalive, so look-alive frames
			// are not pre-empted by the upstream-idle path.
			10*time.Second, 1, 1,
		)
	}()

	// Observe keepalive writes directly instead of polling the recorder body,
	// which the relay goroutine owns while it runs.
	seen := 0
	deadline := time.After(2 * time.Second)
	for seen < 3 {
		select {
		case chunk := <-w.wrote:
			if chunk == ": ping\n\n" {
				seen++
			}
		case <-deadline:
			t.Fatalf("expected keepalives while the upstream is idle, saw %d", seen)
		}
	}
	assert.Less(t, status.Snapshot().ChunksReceived, 2,
		"keepalives must not be counted as upstream chunks")

	close(events)
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("relay did not finish after the event channel closed")
	}
	assert.Contains(t, w.body(), ": ping\n\n")
}

// TestRelayCanonStream_KeepaliveDoesNotResetUpstreamIdle proves the keepalive
// and the upstream-idle timer are independent: a stuck upstream must still time
// out even though keepalives keep firing to the client.
func TestRelayCanonStream_KeepaliveDoesNotResetUpstreamIdle(t *testing.T) {
	shortKeepalive(t, 10*time.Millisecond)

	events := make(chan canon.StreamEvent) // never written to
	w := newKeepaliveRecorder()
	status := NewStreamStatus(true)

	start := time.Now()
	done := make(chan canon.Usage, 1)
	go func() {
		done <- relayCanonStream(
			context.Background(), func() {}, w, events,
			stubRenderer{}, status,
			60*time.Millisecond, // upstream idle expires before the 2s guard
			1, 1,
		)
	}()

	select {
	case <-done:
		assert.Less(t, time.Since(start), 2*time.Second, "the upstream-idle path must still end the stream")
		assert.Contains(t, w.body(), ": ping\n\n", "keepalives should have fired before the idle timeout")
	case <-time.After(2 * time.Second):
		t.Fatal("keepalives kept the upstream-idle timer alive; it must be independent")
	}
}

// TestWriteSSEKeepalive_IsCommentFrame pins the wire format: ':' starts an SSE
// comment, so every conforming parser skips it.
func TestWriteSSEKeepalive_IsCommentFrame(t *testing.T) {
	w := newKeepaliveRecorder()
	require.NoError(t, writeSSEKeepalive(w))
	assert.Equal(t, ": ping\n\n", w.body())
	assert.True(t, strings.HasPrefix(w.body(), ":"))
}

// --- minimal fakes ---------------------------------------------------------

// stubRenderer renders each event as a fixed data line so relayCanonStream has
// something to write when a test does emit an event.
type stubRenderer struct{}

func (stubRenderer) Render(evt canon.StreamEvent) ([]byte, bool, error) {
	return []byte("data: {}\n\n"), false, nil
}

var _ convert.StreamRenderer = stubRenderer{}
