package relay

import (
	"context"
	"io"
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

// TestRelayCanonStream_KeepaliveTracksDownstreamWrites verifies that upstream
// events rendering to zero downstream bytes (e.g. thinking deltas converted to
// an OpenAI Chat stream) do not reset the downstream keepalive timer.
func TestRelayCanonStream_KeepaliveTracksDownstreamWrites(t *testing.T) {
	shortKeepalive(t, 15*time.Millisecond)

	events := make(chan canon.StreamEvent)
	go func() {
		defer close(events)
		for i := 0; i < 40; i++ {
			events <- canon.StreamEvent{Type: canon.EventThinkingDelta}
			time.Sleep(3 * time.Millisecond)
		}
	}()

	w := newKeepaliveRecorder()
	relayCanonStream(
		context.Background(), func() {}, w, events,
		thinkingDropRenderer{}, NewStreamStatus(true),
		2*time.Second, 1, 1,
	)

	assert.Contains(t, w.body(), ": ping",
		"upstream thinking traffic that writes nothing downstream must still allow keepalives")
	assert.NotContains(t, w.body(), "data: {",
		"thinking deltas were expected to render to no payload")
}

// TestRelayPassthroughStream_KeepaliveDoesNotSplitEvent simulates an upstream
// that flushes `event:` and pauses past the keepalive interval before sending
// `data:`. The injected comment must not terminate or reset the half-built SSE
// event on the client.
func TestRelayPassthroughStream_KeepaliveDoesNotSplitEvent(t *testing.T) {
	shortKeepalive(t, 15*time.Millisecond)

	pr, pw := io.Pipe()
	defer func() { _ = pr.Close() }()
	go func() {
		_, _ = io.WriteString(pw, "event: content_block_delta\n")
		time.Sleep(70 * time.Millisecond)
		_, _ = io.WriteString(pw, "data: {\"type\":\"content_block_delta\",\"delta\":{\"text\":\"hi\"}}\n\n")
		_ = pw.Close()
	}()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	w := newKeepaliveRecorder()
	relayPassthroughStream(
		ctx, ctx, cancel, w, EntryAnthropic, pr,
		NewStreamStatus(true), 2*time.Second, 1, 1,
	)

	dispatched := parseSSEEvents(t, w.body())
	require.Len(t, dispatched, 1, "expected exactly one intact SSE event, got body:\n%s", w.body())
	assert.Equal(t, "content_block_delta", dispatched[0].event,
		"keepalive must not clear the pending SSE event name")
	assert.Contains(t, dispatched[0].data, `"hi"`)
}

// TestRelayPassthroughStream_UnflushedCommentsDoNotPostponeKeepalive verifies
// that upstream comment lines without a terminating blank line (which are not
// flushed downstream) do not reset the keepalive timer.
func TestRelayPassthroughStream_UnflushedCommentsDoNotPostponeKeepalive(t *testing.T) {
	shortKeepalive(t, 15*time.Millisecond)

	pr, pw := io.Pipe()
	defer func() { _ = pr.Close() }()
	go func() {
		for i := 0; i < 40; i++ {
			_, _ = io.WriteString(pw, ": upstream-busy\n")
			time.Sleep(3 * time.Millisecond)
		}
		_, _ = io.WriteString(pw, "event: content_block_delta\n")
		_, _ = io.WriteString(pw, "data: {\"type\":\"content_block_delta\",\"delta\":{\"text\":\"ok\"}}\n\n")
		_ = pw.Close()
	}()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	w := newKeepaliveRecorder()
	relayPassthroughStream(
		ctx, ctx, cancel, w, EntryAnthropic, pr,
		NewStreamStatus(true), 2*time.Second, 1, 1,
	)

	assert.Contains(t, w.body(), ": ping",
		"unflushed upstream comment lines must not postpone downstream keepalives")
	dispatched := parseSSEEvents(t, w.body())
	require.Len(t, dispatched, 1, "expected exactly one intact SSE event, got body:\n%s", w.body())
	assert.Equal(t, "content_block_delta", dispatched[0].event)
	assert.Contains(t, dispatched[0].data, `"ok"`)
}

type sseEventFrame struct{ event, data string }

// parseSSEEvents applies the SSE spec's line-by-line processing to assert on
// what a conforming client parser actually dispatches.
func parseSSEEvents(t *testing.T, body string) []sseEventFrame {
	t.Helper()
	var (
		out       []sseEventFrame
		eventType string
		dataLines []string
	)
	for _, raw := range strings.Split(body, "\n") {
		line := strings.TrimSuffix(raw, "\r")
		if line == "" {
			if len(dataLines) > 0 {
				out = append(out, sseEventFrame{event: eventType, data: strings.Join(dataLines, "\n")})
			}
			eventType, dataLines = "", nil
			continue
		}
		if strings.HasPrefix(line, ":") {
			continue
		}
		field, value, _ := strings.Cut(line, ":")
		value = strings.TrimPrefix(value, " ")
		switch field {
		case "event":
			eventType = value
		case "data":
			dataLines = append(dataLines, value)
		}
	}
	return out
}

// --- minimal fakes ---------------------------------------------------------

type thinkingDropRenderer struct{}

func (thinkingDropRenderer) Render(evt canon.StreamEvent) ([]byte, bool, error) {
	if evt.Type == canon.EventThinkingDelta {
		return nil, false, nil
	}
	return []byte("data: {}\n\n"), false, nil
}

// stubRenderer renders each event as a fixed data line so relayCanonStream has
// something to write when a test does emit an event.
type stubRenderer struct{}

func (stubRenderer) Render(evt canon.StreamEvent) ([]byte, bool, error) {
	return []byte("data: {}\n\n"), false, nil
}

var _ convert.StreamRenderer = stubRenderer{}
