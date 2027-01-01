package relay

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/fishpond-studio/Weirgate/protocol/canon"
	"github.com/fishpond-studio/Weirgate/protocol/convert"
	"github.com/fishpond-studio/Weirgate/protocol/dto"
)

// StreamEndReason classifies how a response (especially an SSE stream) ended.
type StreamEndReason string

const (
	EndReasonDone       StreamEndReason = "done"
	EndReasonError      StreamEndReason = "error"
	EndReasonIncomplete StreamEndReason = "incomplete"
	EndReasonClientGone StreamEndReason = "client_gone"
)

// ErrStreamIdle indicates that no upstream SSE chunk arrived within stream_idle_timeout.
var ErrStreamIdle = errors.New("stream idle timeout")

const (
	streamInitialBuf = 64 * 1024
	streamMaxBuf     = 4 * 1024 * 1024
)

// StreamSnapshot is a race-free point-in-time view of StreamStatus.
type StreamSnapshot struct {
	EndReason       StreamEndReason
	EndError        error
	ChunksReceived  int
	BytesReceived   int64
	FirstTokenAt    time.Time
	LastChunkAt     time.Time
	ExpectsTerminal bool
	GotTerminal     bool
	StartedWriting  bool
}

// StreamStatus tracks streaming progress and end-reason classification safely
// across concurrent goroutines.
type StreamStatus struct {
	mu              sync.Mutex
	endReason       StreamEndReason
	endError        error
	chunksReceived  int
	bytesReceived   int64
	firstTokenAt    time.Time
	lastChunkAt     time.Time
	expectsTerminal bool
	gotTerminal     bool
	startedWriting  bool
}

// NewStreamStatus creates a StreamStatus configured for an upstream protocol's
// terminal event expectation.
func NewStreamStatus(expectsTerminal bool) *StreamStatus {
	return &StreamStatus{expectsTerminal: expectsTerminal}
}

// SetStartedWriting records that HTTP headers / SSE bytes have begun flowing
// to the client, after which retrying is impossible.
func (s *StreamStatus) SetStartedWriting() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.startedWriting = true
}

// RecordChunk records one forwarded chunk and stamps FirstTokenAt on the first one.
func (s *StreamStatus) RecordChunk(n int, now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.firstTokenAt.IsZero() {
		s.firstTokenAt = now
	}
	s.lastChunkAt = now
	s.chunksReceived++
	s.bytesReceived += int64(n)
}

// MarkDone records normal completion via a terminal event.
func (s *StreamStatus) MarkDone() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.endReason == "" {
		s.endReason = EndReasonDone
	}
	s.gotTerminal = true
}

// MarkError records the first upstream/parse/idle error encountered.
func (s *StreamStatus) MarkError(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.endReason == "" {
		s.endReason = EndReasonError
		s.endError = err
	}
}

// MarkClientGone records that the downstream client disconnected.
func (s *StreamStatus) MarkClientGone() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.endReason == "" {
		s.endReason = EndReasonClientGone
	}
}

// Finalize resolves the end reason when the upstream stream closes.
func (s *StreamStatus) Finalize() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.endReason != "" {
		return
	}
	if s.expectsTerminal && !s.gotTerminal {
		s.endReason = EndReasonIncomplete
	} else {
		s.endReason = EndReasonDone
	}
}

// Snapshot returns an immutable copy of the current stream status.
func (s *StreamStatus) Snapshot() StreamSnapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	return StreamSnapshot{
		EndReason:       s.endReason,
		EndError:        s.endError,
		ChunksReceived:  s.chunksReceived,
		BytesReceived:   s.bytesReceived,
		FirstTokenAt:    s.firstTokenAt,
		LastChunkAt:     s.lastChunkAt,
		ExpectsTerminal: s.expectsTerminal,
		GotTerminal:     s.gotTerminal,
		StartedWriting:  s.startedWriting,
	}
}

func setSSEHeaders(w http.ResponseWriter, channelID int64, attempts int) {
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	h.Set("Connection", "keep-alive")
	h.Set("X-Accel-Buffering", "no")
	h.Set("X-Weirgate-Channel", strconv.FormatInt(channelID, 10))
	h.Set("X-Weirgate-Attempts", strconv.Itoa(attempts))
}

func flushWriter(w http.ResponseWriter) {
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
}

// sseKeepaliveInterval is how long an idle downstream stream waits before the
// gateway emits a comment frame. A reasoning model can spend far longer than a
// proxy's default idle timeout thinking before its first token, and nginx's
// proxy_read_timeout defaults to 60s; dropping well under that keeps the
// connection alive without adding noticeable traffic (a 15s ping is ~9 bytes).
//
// It is a var, not a const, only so tests can shorten it; production never
// writes it. Effective keepalives require relay.stream_idle_timeout to exceed
// this value (its minimum is 10s), otherwise the upstream-idle path ends the
// stream first — which is the operator's deliberate choice.
var sseKeepaliveInterval = 15 * time.Second

// writeSSEKeepalive emits a comment frame. Per the SSE spec a line beginning
// with ':' is a comment, so every conforming client parser skips it. It keeps
// intermediaries from closing an idle connection while the upstream is still
// working, and is not a data event: callers must not count it as a chunk or
// reset the upstream idle timer, or a stuck upstream would never time out.
func writeSSEKeepalive(w http.ResponseWriter) error {
	if _, err := io.WriteString(w, ": ping\n\n"); err != nil {
		return err
	}
	flushWriter(w)
	return nil
}

// writeSSEKeepaliveLine is for the passthrough path, which writes upstream
// lines as they arrive and can therefore pause mid-event (after an `event:`
// line or between multi-line `data:` fields). A bare comment line with a single
// newline is processed and ignored as soon as the line ends: unlike
// ": ping\n\n", its newline never completes a blank line that would dispatch
// and reset the half-built SSE event on the client.
func writeSSEKeepaliveLine(w http.ResponseWriter) error {
	if _, err := io.WriteString(w, ": ping\n"); err != nil {
		return err
	}
	flushWriter(w)
	return nil
}

// estimateStreamTokens provides a conservative non-zero fallback token count
// when a stream terminates (e.g. client_gone or incomplete) before the upstream
// emits its final usage block.
func estimateStreamTokens(chunks int) int {
	if chunks <= 0 {
		return 0
	}
	return chunks
}

func resolveStreamUsage(observed *canon.Usage, chunks int) canon.Usage {
	if observed != nil && (observed.InputTokens > 0 || observed.OutputTokens > 0) {
		out := *observed
		if out.OutputTokens == 0 && chunks > 0 {
			out.OutputTokens = estimateStreamTokens(chunks)
		}
		return out
	}
	return canon.Usage{
		OutputTokens: estimateStreamTokens(chunks),
	}
}

// relayCanonStream forwards canonical stream events through renderer to w.
func relayCanonStream(
	clientCtx context.Context,
	cancelUpstream context.CancelFunc,
	w http.ResponseWriter,
	events <-chan canon.StreamEvent,
	renderer convert.StreamRenderer,
	status *StreamStatus,
	idleTimeout time.Duration,
	channelID int64,
	attempts int,
) canon.Usage {
	setSSEHeaders(w, channelID, attempts)
	w.WriteHeader(http.StatusOK)
	flushWriter(w)
	status.SetStartedWriting()

	watchDone := make(chan struct{})
	defer close(watchDone)
	go func() {
		select {
		case <-clientCtx.Done():
			status.MarkClientGone()
			cancelUpstream()
		case <-watchDone:
		}
	}()

	if idleTimeout <= 0 {
		idleTimeout = 60 * time.Second
	}
	idleTimer := time.NewTimer(idleTimeout)
	defer idleTimer.Stop()

	// The keepalive fires only while the downstream is quiet; any event we
	// forward resets it so we never interleave a comment into an event.
	keepalive := time.NewTimer(sseKeepaliveInterval)
	defer keepalive.Stop()

	var observedUsage *canon.Usage
	recordUsage := func(u *canon.Usage) {
		if u == nil {
			return
		}
		if observedUsage == nil {
			cp := *u
			observedUsage = &cp
			return
		}
		if u.InputTokens > 0 {
			observedUsage.InputTokens = u.InputTokens
		}
		if u.OutputTokens > 0 {
			observedUsage.OutputTokens = u.OutputTokens
		}
		if u.CacheReadInputTokens > 0 {
			observedUsage.CacheReadInputTokens = u.CacheReadInputTokens
		}
		if u.CacheCreationInputTokens > 0 {
			observedUsage.CacheCreationInputTokens = u.CacheCreationInputTokens
		}
	}

	for {
		select {
		case <-clientCtx.Done():
			status.MarkClientGone()
			cancelUpstream()
			snap := status.Snapshot()
			return resolveStreamUsage(observedUsage, snap.ChunksReceived)

		case <-idleTimer.C:
			status.MarkError(ErrStreamIdle)
			cancelUpstream()
			snap := status.Snapshot()
			return resolveStreamUsage(observedUsage, snap.ChunksReceived)

		case <-keepalive.C:
			// Upstream is still working but has not produced a forwardable
			// event; keep the downstream connection alive. Do NOT touch
			// idleTimer or RecordChunk — this is not upstream progress.
			if err := writeSSEKeepalive(w); err != nil {
				status.MarkClientGone()
				cancelUpstream()
				snap := status.Snapshot()
				return resolveStreamUsage(observedUsage, snap.ChunksReceived)
			}
			keepalive.Reset(sseKeepaliveInterval)

		case evt, ok := <-events:
			if !ok {
				status.Finalize()
				snap := status.Snapshot()
				return resolveStreamUsage(observedUsage, snap.ChunksReceived)
			}
			resetTimer(idleTimer, idleTimeout)
			recordUsage(evt.Usage)

			payload, terminal, err := renderer.Render(evt)
			if len(payload) > 0 {
				n, wErr := w.Write(payload)
				if wErr != nil {
					status.MarkClientGone()
					cancelUpstream()
					snap := status.Snapshot()
					return resolveStreamUsage(observedUsage, snap.ChunksReceived)
				}
				flushWriter(w)
				// Keepalive measures silence towards the downstream client,
				// not upstream activity: thinking deltas or pings that render
				// to zero bytes for this client must not postpone it.
				resetTimer(keepalive, sseKeepaliveInterval)
				if !terminal && evt.Type != canon.EventPing && evt.Type != canon.EventError {
					status.RecordChunk(n, time.Now())
				}
			}
			if err != nil {
				status.MarkError(err)
				cancelUpstream()
				snap := status.Snapshot()
				return resolveStreamUsage(observedUsage, snap.ChunksReceived)
			}
			if terminal {
				status.MarkDone()
				snap := status.Snapshot()
				return resolveStreamUsage(observedUsage, snap.ChunksReceived)
			}
		}
	}
}

type rawSSELine struct {
	line string
	err  error
}

// relayPassthroughStream forwards an upstream SSE body directly for same-protocol
// requests while still enforcing idle timeouts, client disconnect cancellation,
// terminal-event detection, and usage extraction.
func relayPassthroughStream(
	clientCtx context.Context,
	streamCtx context.Context,
	cancelUpstream context.CancelFunc,
	w http.ResponseWriter,
	entry EntryProtocol,
	body io.Reader,
	status *StreamStatus,
	idleTimeout time.Duration,
	channelID int64,
	attempts int,
) canon.Usage {
	setSSEHeaders(w, channelID, attempts)
	w.WriteHeader(http.StatusOK)
	flushWriter(w)
	status.SetStartedWriting()

	watchDone := make(chan struct{})
	defer close(watchDone)
	go func() {
		select {
		case <-clientCtx.Done():
			status.MarkClientGone()
			cancelUpstream()
		case <-watchDone:
		}
	}()

	lines := make(chan rawSSELine, 32)
	go func() {
		defer close(lines)
		scanner := bufio.NewScanner(body)
		scanner.Buffer(make([]byte, 0, streamInitialBuf), streamMaxBuf)
		for scanner.Scan() {
			select {
			case <-streamCtx.Done():
				return
			case lines <- rawSSELine{line: strings.TrimRight(scanner.Text(), "\r")}:
			}
		}
		if err := scanner.Err(); err != nil && streamCtx.Err() == nil {
			select {
			case <-streamCtx.Done():
			case lines <- rawSSELine{err: err}:
			}
		}
	}()

	if idleTimeout <= 0 {
		idleTimeout = 60 * time.Second
	}
	idleTimer := time.NewTimer(idleTimeout)
	defer idleTimer.Stop()

	keepalive := time.NewTimer(sseKeepaliveInterval)
	defer keepalive.Stop()

	var observedUsage *canon.Usage
	var currentEvent string
	var midEvent bool

	for {
		select {
		case <-clientCtx.Done():
			status.MarkClientGone()
			cancelUpstream()
			snap := status.Snapshot()
			return resolveStreamUsage(observedUsage, snap.ChunksReceived)

		case <-idleTimer.C:
			status.MarkError(ErrStreamIdle)
			cancelUpstream()
			snap := status.Snapshot()
			return resolveStreamUsage(observedUsage, snap.ChunksReceived)

		case <-keepalive.C:
			// Same rule as relayCanonStream: a comment keeps the downstream
			// alive without counting as upstream progress. Between events a
			// standard blank-line frame is emitted; mid-event only a bare
			// comment line so the half-built SSE event is never terminated.
			var wErr error
			if midEvent {
				wErr = writeSSEKeepaliveLine(w)
			} else {
				wErr = writeSSEKeepalive(w)
			}
			if wErr != nil {
				status.MarkClientGone()
				cancelUpstream()
				snap := status.Snapshot()
				return resolveStreamUsage(observedUsage, snap.ChunksReceived)
			}
			keepalive.Reset(sseKeepaliveInterval)

		case item, ok := <-lines:
			if !ok {
				status.Finalize()
				snap := status.Snapshot()
				return resolveStreamUsage(observedUsage, snap.ChunksReceived)
			}
			if item.err != nil {
				status.MarkError(item.err)
				cancelUpstream()
				snap := status.Snapshot()
				return resolveStreamUsage(observedUsage, snap.ChunksReceived)
			}
			resetTimer(idleTimer, idleTimeout)
			line := item.line

			switch entry {
			case EntryOpenAI:
				if strings.HasPrefix(line, "data:") {
					data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
					if data == "[DONE]" {
						if _, wErr := io.WriteString(w, line+"\n\n"); wErr != nil {
							status.MarkClientGone()
							cancelUpstream()
							snap := status.Snapshot()
							return resolveStreamUsage(observedUsage, snap.ChunksReceived)
						}
						flushWriter(w)
						status.MarkDone()
						snap := status.Snapshot()
						return resolveStreamUsage(observedUsage, snap.ChunksReceived)
					}

					var chunk dto.ChatStreamChunk
					if json.Unmarshal([]byte(data), &chunk) == nil {
						if chunk.Error != nil {
							msg := chunk.Error.Message
							if msg == "" {
								msg = "upstream stream error"
							}
							status.MarkError(fmt.Errorf("%s", msg))
							cancelUpstream()
							snap := status.Snapshot()
							return resolveStreamUsage(observedUsage, snap.ChunksReceived)
						}
						if chunk.Usage != nil {
							observedUsage = &canon.Usage{
								InputTokens:          chunk.Usage.PromptTokens,
								OutputTokens:         chunk.Usage.CompletionTokens,
								CacheReadInputTokens: chunk.Usage.CachedPromptTokens(),
							}
						}
					}
					n, wErr := io.WriteString(w, line+"\n")
					if wErr != nil {
						status.MarkClientGone()
						cancelUpstream()
						snap := status.Snapshot()
						return resolveStreamUsage(observedUsage, snap.ChunksReceived)
					}
					flushWriter(w)
					resetTimer(keepalive, sseKeepaliveInterval)
					midEvent = true
					status.RecordChunk(n, time.Now())
					continue
				}

				if _, wErr := io.WriteString(w, line+"\n"); wErr != nil {
					status.MarkClientGone()
					cancelUpstream()
					snap := status.Snapshot()
					return resolveStreamUsage(observedUsage, snap.ChunksReceived)
				}
				midEvent = line != ""
				if line == "" {
					flushWriter(w)
					resetTimer(keepalive, sseKeepaliveInterval)
				}

			case EntryAnthropic:
				switch {
				case strings.HasPrefix(line, "event:"):
					currentEvent = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
				case strings.HasPrefix(line, "data:"):
					data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
					var ce dto.ClaudeStreamEvent
					if json.Unmarshal([]byte(data), &ce) == nil {
						evType := currentEvent
						if evType == "" {
							evType = ce.Type
						}
						switch evType {
						case "message_start":
							if ce.Message != nil {
								observedUsage = &canon.Usage{
									InputTokens:              ce.Message.Usage.InputTokens,
									OutputTokens:             ce.Message.Usage.OutputTokens,
									CacheReadInputTokens:     ce.Message.Usage.CacheReadInputTokens,
									CacheCreationInputTokens: ce.Message.Usage.CacheCreationInputTokens,
								}
							}
						case "message_delta":
							if ce.Usage != nil {
								if observedUsage == nil {
									observedUsage = &canon.Usage{}
								}
								observedUsage.OutputTokens = ce.Usage.OutputTokens
							}
						case "error":
							msg := "upstream Claude stream error"
							if ce.Error != nil && ce.Error.Message != "" {
								msg = ce.Error.Message
							}
							_, _ = io.WriteString(w, "data: {\"type\":\"error\",\"error\":{\"type\":\"api_error\",\"message\":\"upstream stream interrupted\"}}\n\n")
							flushWriter(w)
							status.MarkError(fmt.Errorf("%s", msg))
							cancelUpstream()
							snap := status.Snapshot()
							return resolveStreamUsage(observedUsage, snap.ChunksReceived)
						case "message_stop":
							if _, wErr := io.WriteString(w, line+"\n\n"); wErr != nil {
								status.MarkClientGone()
								cancelUpstream()
								snap := status.Snapshot()
								return resolveStreamUsage(observedUsage, snap.ChunksReceived)
							}
							flushWriter(w)
							status.MarkDone()
							snap := status.Snapshot()
							return resolveStreamUsage(observedUsage, snap.ChunksReceived)
						}
					}
					n, wErr := io.WriteString(w, line+"\n")
					if wErr != nil {
						status.MarkClientGone()
						cancelUpstream()
						snap := status.Snapshot()
						return resolveStreamUsage(observedUsage, snap.ChunksReceived)
					}
					midEvent = true
					if currentEvent != "ping" {
						status.RecordChunk(n, time.Now())
					}
					continue
				case line == "":
					currentEvent = ""
				}

				if _, wErr := io.WriteString(w, line+"\n"); wErr != nil {
					status.MarkClientGone()
					cancelUpstream()
					snap := status.Snapshot()
					return resolveStreamUsage(observedUsage, snap.ChunksReceived)
				}
				midEvent = line != ""
				if line == "" {
					flushWriter(w)
					resetTimer(keepalive, sseKeepaliveInterval)
				}
			}
		}
	}
}

func resetTimer(t *time.Timer, d time.Duration) {
	if !t.Stop() {
		select {
		case <-t.C:
		default:
		}
	}
	t.Reset(d)
}
