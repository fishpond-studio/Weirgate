package relay

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/fishpond-studio/Weirgate/internal/channel"
	"github.com/fishpond-studio/Weirgate/internal/config"
	"github.com/fishpond-studio/Weirgate/internal/rules"
	"github.com/fishpond-studio/Weirgate/protocol/canon"
)

type flushRecorder struct {
	*httptest.ResponseRecorder
	flushes atomic.Int32
}

func newFlushRecorder() *flushRecorder {
	return &flushRecorder{ResponseRecorder: httptest.NewRecorder()}
}

func (f *flushRecorder) Flush() {
	f.ResponseRecorder.Flush()
	f.flushes.Add(1)
}

type memRecorder struct {
	mu      sync.Mutex
	records []UsageRecord
}

func (m *memRecorder) Enqueue(rec UsageRecord) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.records = append(m.records, rec)
}

func (m *memRecorder) all() []UsageRecord {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]UsageRecord(nil), m.records...)
}

func buildTestCache(chs ...*channel.Channel) *channel.Cache {
	enabled := make(map[int64][]string, len(chs))
	for _, ch := range chs {
		enabled[ch.ID] = ch.Models
	}
	return channel.Build(chs, enabled, time.Now())
}

func TestSanitizeAndTruncate(t *testing.T) {
	t.Parallel()

	assert.Equal(t, "key is [REDACTED]", Sanitize("key is sk-abcdef1234567890abcdef"))
	assert.Equal(t, "Bearer [REDACTED]", Sanitize("Bearer sk-abcdef1234567890abcdef"))
	assert.Equal(t, "https://api.example.com?[REDACTED]", Sanitize("https://api.example.com?key=secret"))
	assert.Equal(t, "weirgate_session=[REDACTED]; path=/", Sanitize("weirgate_session=tok12345; path=/"))
	assert.Equal(t, "normal message", Sanitize("normal message"))
	assert.Equal(t, "", Sanitize(""))

	long := strings.Repeat("x", 600)
	truncated := SanitizeUpstreamError(long)
	assert.Len(t, truncated, maxUpstreamErrorBytes)
	assert.True(t, strings.HasSuffix(truncated, "..."))
}

func TestNonStreamCrossProtocolMatrix(t *testing.T) {
	t.Parallel()

	// 1. Mock OpenAI upstream
	oaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/v1/chat/completions", r.URL.Path)
		assert.Equal(t, "Bearer oa-secret-key-1234567890", r.Header.Get("Authorization"))
		body, _ := io.ReadAll(r.Body)

		if gjson.GetBytes(body, "vendor_ext").Exists() {
			// Verify passthrough preserved vendor_ext and mapped model + tool type.
			assert.Equal(t, "keep-me", gjson.GetBytes(body, "vendor_ext").String())
			assert.Equal(t, "gpt-4o-2024-08-06", gjson.GetBytes(body, "model").String())
			assert.Equal(t, "function", gjson.GetBytes(body, "tools.0.type").String())
		}

		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"id": "chatcmpl-mock",
			"object": "chat.completion",
			"created": 1762300000,
			"model": "gpt-4o-2024-08-06",
			"choices": [{"index": 0, "message": {"role": "assistant", "content": "Hello from OpenAI!"}, "finish_reason": "stop"}],
			"usage": {"prompt_tokens": 12, "completion_tokens": 5, "total_tokens": 17},
			"vendor_resp_ext": "preserved"
		}`))
	}))
	t.Cleanup(oaSrv.Close)

	// 2. Mock Claude upstream
	clSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/v1/messages", r.URL.Path)
		assert.Equal(t, "cl-secret-key-1234567890", r.Header.Get("x-api-key"))
		assert.Equal(t, "2023-06-01", r.Header.Get("anthropic-version"))
		body, _ := io.ReadAll(r.Body)
		assert.Equal(t, "claude-sonnet-4-6", gjson.GetBytes(body, "model").String())
		assert.Greater(t, gjson.GetBytes(body, "max_tokens").Int(), int64(0))

		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"id": "msg_mock",
			"type": "message",
			"role": "assistant",
			"model": "claude-sonnet-4-6",
			"content": [
				{"type": "text", "text": "Checking Tokyo"},
				{"type": "tool_use", "id": "toolu_1", "name": "get_weather", "input": {"city": "Tokyo"}}
			],
			"stop_reason": "tool_use",
			"usage": {"input_tokens": 18, "output_tokens": 9}
		}`))
	}))
	t.Cleanup(clSrv.Close)

	// 3. Mock Gemini upstream
	gemSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/v1beta/models/gemini-2.5-pro:generateContent", r.URL.Path)
		assert.Equal(t, "gem-secret-key-1234567890", r.Header.Get("x-goog-api-key"))

		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"responseId": "gem_mock",
			"modelVersion": "gemini-2.5-pro",
			"candidates": [{
				"index": 0,
				"content": {"role": "model", "parts": [{"text": "Hello from Gemini!"}]},
				"finishReason": "STOP"
			}],
			"usageMetadata": {"promptTokenCount": 10, "candidatesTokenCount": 4, "totalTokenCount": 14}
		}`))
	}))
	t.Cleanup(gemSrv.Close)

	cache := buildTestCache(
		&channel.Channel{
			ID: 1, Name: "oa", Type: channel.ProtocolOpenAI, BaseURL: oaSrv.URL + "/v1",
			Keys: testKeys("oa-secret-key-1234567890"), Models: []string{"gpt-4o"},
			ModelMapping: map[string]string{"gpt-4o": "gpt-4o-2024-08-06"}, Priority: 10, Status: 1,
		},
		&channel.Channel{
			ID: 2, Name: "cl", Type: channel.ProtocolClaude, BaseURL: clSrv.URL + "/v1",
			Keys: testKeys("cl-secret-key-1234567890"), Models: []string{"claude-alias"},
			ModelMapping: map[string]string{"claude-alias": "claude-sonnet-4-6"}, Priority: 10, Status: 1,
		},
		&channel.Channel{
			ID: 3, Name: "gem", Type: channel.ProtocolGemini, BaseURL: gemSrv.URL + "/v1beta",
			Keys: testKeys("gem-secret-key-1234567890"), Models: []string{"gemini-alias"},
			ModelMapping: map[string]string{"gemini-alias": "gemini-2.5-pro"}, Priority: 10, Status: 1,
		},
	)

	rec := &memRecorder{}
	rly := New(Config{
		Cache:    func() *channel.Cache { return cache },
		Recorder: rec,
	})

	// Case A: OpenAI entry -> OpenAI upstream (passthrough + normalized model lookup "GPT-4o-2024-11-20" -> "gpt-4o")
	w1 := httptest.NewRecorder()
	req1 := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{
		"model": "GPT-4o-2024-11-20",
		"messages": [{"role": "user", "content": "hi"}],
		"tools": [{"function": {"name": "ping"}}],
		"vendor_ext": "keep-me"
	}`))
	rly.ServeOpenAIChat(w1, req1, CallerMeta{RequestID: "req-1", UserID: 7, TokenID: 3})
	require.Equal(t, http.StatusOK, w1.Code)
	assert.Equal(t, "1", w1.Header().Get("X-Weirgate-Channel"))
	assert.Equal(t, "1", w1.Header().Get("X-Weirgate-Attempts"))
	assert.Equal(t, "preserved", gjson.GetBytes(w1.Body.Bytes(), "vendor_resp_ext").String())

	// Case B: OpenAI entry -> Claude upstream (cross-protocol tool_use -> tool_calls)
	w2 := httptest.NewRecorder()
	req2 := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{
		"model": "claude-alias",
		"messages": [
			{"role": "system", "content": "Be brief."},
			{"role": "user", "content": "Weather in Tokyo?"}
		]
	}`))
	rly.ServeOpenAIChat(w2, req2, CallerMeta{RequestID: "req-2", UserID: 7, TokenID: 3})
	require.Equal(t, http.StatusOK, w2.Code)
	assert.Equal(t, "tool_calls", gjson.GetBytes(w2.Body.Bytes(), "choices.0.finish_reason").String())
	assert.Equal(t, "get_weather", gjson.GetBytes(w2.Body.Bytes(), "choices.0.message.tool_calls.0.function.name").String())

	// Case C: OpenAI entry -> Gemini upstream
	w3 := httptest.NewRecorder()
	req3 := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{
		"model": "gemini-alias",
		"messages": [{"role": "user", "content": "Hello"}]
	}`))
	rly.ServeOpenAIChat(w3, req3, CallerMeta{RequestID: "req-3", UserID: 7, TokenID: 3})
	require.Equal(t, http.StatusOK, w3.Code)
	assert.Equal(t, "Hello from Gemini!", gjson.GetBytes(w3.Body.Bytes(), "choices.0.message.content").String())

	// Case D: Claude entry -> OpenAI upstream AND Claude entry -> Gemini upstream
	w4 := httptest.NewRecorder()
	req4 := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{
		"model": "gpt-4o",
		"max_tokens": 256,
		"system": "System note",
		"messages": [{"role": "user", "content": "Hello"}]
	}`))
	rly.ServeClaudeMessages(w4, req4, CallerMeta{RequestID: "req-4", UserID: 7, TokenID: 3})
	require.Equal(t, http.StatusOK, w4.Code)
	assert.Equal(t, "end_turn", gjson.GetBytes(w4.Body.Bytes(), "stop_reason").String())
	assert.Equal(t, "Hello from OpenAI!", gjson.GetBytes(w4.Body.Bytes(), "content.0.text").String())

	w5 := httptest.NewRecorder()
	req5 := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{
		"model": "gemini-alias",
		"max_tokens": 256,
		"messages": [
			{"role": "user", "content": "Line 1"},
			{"role": "user", "content": "Line 2"}
		]
	}`))
	rly.ServeClaudeMessages(w5, req5, CallerMeta{RequestID: "req-5", UserID: 7, TokenID: 3})
	require.Equal(t, http.StatusOK, w5.Code)
	assert.Equal(t, "Hello from Gemini!", gjson.GetBytes(w5.Body.Bytes(), "content.0.text").String())

	// Case E: Claude entry -> Claude upstream with consecutive user messages falls back to canon normalization
	w6 := httptest.NewRecorder()
	req6 := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{
		"model": "claude-alias",
		"max_tokens": 256,
		"messages": [
			{"role": "user", "content": "First"},
			{"role": "user", "content": "Second"}
		]
	}`))
	rly.ServeClaudeMessages(w6, req6, CallerMeta{RequestID: "req-6", UserID: 7, TokenID: 3})
	require.Equal(t, http.StatusOK, w6.Code)
	assert.Equal(t, "tool_use", gjson.GetBytes(w6.Body.Bytes(), "stop_reason").String())

	records := rec.all()
	require.Len(t, records, 6)
	assert.Equal(t, "gpt-4o", records[0].Model)
	assert.Equal(t, "gpt-4o-2024-08-06", records[0].UpstreamModel)
	assert.Equal(t, 12, records[0].PromptTokens)
	assert.Equal(t, 5, records[0].CompletionTokens)

	// TestChannel must NOT enqueue a UsageRecord!
	ch2, _ := cache.Channel(2)
	testRes := rly.TestChannel(context.Background(), ch2, "claude-alias", "Ping")
	assert.True(t, testRes.OK)
	assert.Nil(t, testRes.Error)
	assert.Equal(t, "claude-sonnet-4-6", testRes.UpstreamModel)
	assert.Len(t, rec.all(), 6)
}

func TestEmbeddingsOpenAIAndGeminiAndSkipClaude(t *testing.T) {
	t.Parallel()

	gemEmbSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/v1beta/models/text-embedding-004:batchEmbedContents", r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"embeddings":[{"values":[0.5,-0.25]}]}`))
	}))
	t.Cleanup(gemEmbSrv.Close)

	cache := buildTestCache(
		// Priority 10 Claude channel cannot serve embeddings and must be skipped!
		&channel.Channel{
			ID: 1, Name: "cl-no-emb", Type: channel.ProtocolClaude, BaseURL: "https://unused.invalid/v1",
			Keys: testKeys("k"), Models: []string{"emb-model", "claude-only"}, Priority: 10, Status: 1,
		},
		// Priority 5 Gemini channel serves embeddings!
		&channel.Channel{
			ID: 2, Name: "gem-emb", Type: channel.ProtocolGemini, BaseURL: gemEmbSrv.URL + "/v1beta",
			Keys: testKeys("gem-k"), Models: []string{"emb-model"},
			ModelMapping: map[string]string{"emb-model": "text-embedding-004"}, Priority: 5, Status: 1,
		},
	)

	rec := &memRecorder{}
	rly := New(Config{Cache: func() *channel.Cache { return cache }, Recorder: rec})

	w1 := httptest.NewRecorder()
	req1 := httptest.NewRequest(http.MethodPost, "/v1/embeddings", strings.NewReader(`{
		"model": "emb-model",
		"input": "hello"
	}`))
	rly.ServeOpenAIEmbeddings(w1, req1, CallerMeta{RequestID: "emb-1", UserID: 1})
	require.Equal(t, http.StatusOK, w1.Code)
	assert.Equal(t, "2", w1.Header().Get("X-Weirgate-Channel"))
	assert.Equal(t, "1", w1.Header().Get("X-Weirgate-Attempts"), "skipping Claude must not count as an upstream attempt")
	assert.InDelta(t, 0.5, gjson.GetBytes(w1.Body.Bytes(), "data.0.embedding.0").Float(), 1e-6)

	// Model served ONLY by Claude returns 404 model_not_found for embeddings.
	w2 := httptest.NewRecorder()
	req2 := httptest.NewRequest(http.MethodPost, "/v1/embeddings", strings.NewReader(`{
		"model": "claude-only",
		"input": "hello"
	}`))
	rly.ServeOpenAIEmbeddings(w2, req2, CallerMeta{RequestID: "emb-2", UserID: 1})
	assert.Equal(t, http.StatusNotFound, w2.Code)
	assert.Equal(t, "model_not_found", gjson.GetBytes(w2.Body.Bytes(), "error.code").String())
}

func TestStreamScenarios_AllEndReasonsHugeChunkAndCrossProtocol(t *testing.T) {
	t.Parallel()

	// 1. Normal OpenAI -> Claude cross-protocol stream
	oaStreamSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		fl := w.(http.Flusher)
		frames := []string{
			"data: {\"id\":\"s1\",\"model\":\"gpt-4o\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\"}}]}\n\n",
			"data: {\"id\":\"s1\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"Hi there\"}}]}\n\n",
			"data: {\"id\":\"s1\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":8,\"completion_tokens\":2,\"total_tokens\":10}}\n\n",
			"data: [DONE]\n\n",
		}
		for _, f := range frames {
			_, _ = w.Write([]byte(f))
			fl.Flush()
		}
	}))
	t.Cleanup(oaStreamSrv.Close)

	// 2. Premature EOF (no [DONE]) -> incomplete
	incompleteSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		fl := w.(http.Flusher)
		_, _ = w.Write([]byte("data: {\"id\":\"s2\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"partial\"}}]}\n\n"))
		fl.Flush()
		// Close without [DONE]
	}))
	t.Cleanup(incompleteSrv.Close)

	// 3. Gemini EOF -> done (not incomplete!)
	gemStreamSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "sse", r.URL.Query().Get("alt"))
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		fl := w.(http.Flusher)
		_, _ = w.Write([]byte("data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"Gem stream\"}]}}]}\n\n"))
		fl.Flush()
		_, _ = w.Write([]byte("data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"!\"}]},\"finishReason\":\"STOP\"}],\"usageMetadata\":{\"promptTokenCount\":5,\"candidatesTokenCount\":3}}\n\n"))
		fl.Flush()
	}))
	t.Cleanup(gemStreamSrv.Close)

	// 4. Upstream in-stream error event -> error (and never appends [DONE])
	errStreamSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		fl := w.(http.Flusher)
		_, _ = w.Write([]byte("data: {\"id\":\"s4\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"start\"}}]}\n\n"))
		fl.Flush()
		_, _ = w.Write([]byte("data: {\"error\":{\"message\":\"upstream crashed sk-secret1234567890abcdef\"}}\n\n"))
		fl.Flush()
	}))
	t.Cleanup(errStreamSrv.Close)

	// 5. Client disconnect mid-stream -> client_gone with non-zero tokens & upstream canceled
	upstreamCanceled := make(chan struct{})
	firstChunkArrived := make(chan struct{})
	clientGoneSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		fl := w.(http.Flusher)
		_, _ = w.Write([]byte("data: {\"id\":\"s5\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"chunk1\"}}]}\n\n"))
		fl.Flush()
		close(firstChunkArrived)
		<-r.Context().Done()
		close(upstreamCanceled)
	}))
	t.Cleanup(clientGoneSrv.Close)

	// 6. Huge >2MB single-line SSE chunk -> not truncated
	hugeText := strings.Repeat("Z", 2*1024*1024+128)
	hugeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		fl := w.(http.Flusher)
		payload, _ := json.Marshal(map[string]any{
			"id": "huge",
			"choices": []map[string]any{{
				"index": 0,
				"delta": map[string]any{"content": hugeText},
			}},
		})
		_, _ = w.Write(append(append([]byte("data: "), payload...), '\n', '\n'))
		fl.Flush()
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
		fl.Flush()
	}))
	t.Cleanup(hugeSrv.Close)

	// 7. Idle timeout stream -> error (stream_interrupted)
	idleSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		fl := w.(http.Flusher)
		_, _ = w.Write([]byte("data: {\"id\":\"idle\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"1\"}}]}\n\n"))
		fl.Flush()
		<-r.Context().Done()
	}))
	t.Cleanup(idleSrv.Close)

	cache := buildTestCache(
		&channel.Channel{ID: 1, Type: channel.ProtocolOpenAI, BaseURL: oaStreamSrv.URL + "/v1", Keys: testKeys("k"), Models: []string{"oa-stream"}, Status: 1},
		&channel.Channel{ID: 2, Type: channel.ProtocolOpenAI, BaseURL: incompleteSrv.URL + "/v1", Keys: testKeys("k"), Models: []string{"inc-stream"}, Status: 1},
		&channel.Channel{ID: 3, Type: channel.ProtocolGemini, BaseURL: gemStreamSrv.URL + "/v1beta", Keys: testKeys("k"), Models: []string{"gem-stream"}, Status: 1},
		&channel.Channel{ID: 4, Type: channel.ProtocolOpenAI, BaseURL: errStreamSrv.URL + "/v1", Keys: testKeys("k"), Models: []string{"err-stream"}, Status: 1},
		&channel.Channel{ID: 5, Type: channel.ProtocolOpenAI, BaseURL: clientGoneSrv.URL + "/v1", Keys: testKeys("k"), Models: []string{"gone-stream"}, Status: 1},
		&channel.Channel{ID: 6, Type: channel.ProtocolOpenAI, BaseURL: hugeSrv.URL + "/v1", Keys: testKeys("k"), Models: []string{"huge-stream"}, Status: 1},
		&channel.Channel{ID: 7, Type: channel.ProtocolOpenAI, BaseURL: idleSrv.URL + "/v1", Keys: testKeys("k"), Models: []string{"idle-stream"}, Priority: 10, Status: 1},
		&channel.Channel{ID: 8, Type: channel.ProtocolOpenAI, BaseURL: oaStreamSrv.URL + "/v1", Keys: testKeys("k"), Models: []string{"idle-stream"}, Priority: 5, Status: 1},
	)

	settings := config.DefaultSettings()

	rec := &memRecorder{}
	rly := New(Config{
		Cache:    func() *channel.Cache { return cache },
		Settings: func() *config.Settings { return &settings },
		Recorder: rec,
	})

	idleSettings := config.DefaultSettings()
	idleSettings.Relay.StreamIdleTimeout = config.Duration(80 * time.Millisecond)
	rlyIdle := New(Config{
		Cache:    func() *channel.Cache { return cache },
		Settings: func() *config.Settings { return &idleSettings },
		Recorder: rec,
	})

	// 1) Claude client -> OpenAI stream (done)
	fw1 := newFlushRecorder()
	r1 := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"oa-stream","max_tokens":64,"stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	rly.ServeClaudeMessages(fw1, r1, CallerMeta{RequestID: "s-1"})
	assert.Equal(t, "no", fw1.Header().Get("X-Accel-Buffering"))
	assert.Contains(t, fw1.Body.String(), "event: message_stop")
	assert.Greater(t, fw1.flushes.Load(), int32(0))

	// 2) Incomplete stream (passthrough OpenAI -> OpenAI)
	fw2 := newFlushRecorder()
	r2 := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"inc-stream","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	rly.ServeOpenAIChat(fw2, r2, CallerMeta{RequestID: "s-2"})
	assert.NotContains(t, fw2.Body.String(), "[DONE]")

	// 3) Gemini EOF -> OpenAI stream (done)
	fw3 := newFlushRecorder()
	r3 := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"gem-stream","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	rly.ServeOpenAIChat(fw3, r3, CallerMeta{RequestID: "s-3"})
	assert.Contains(t, fw3.Body.String(), "data: [DONE]")

	// 4) Error event mid-stream -> error, secret redacted in usage record
	fw4 := newFlushRecorder()
	r4 := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"err-stream","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	rly.ServeOpenAIChat(fw4, r4, CallerMeta{RequestID: "s-4"})
	assert.NotContains(t, fw4.Body.String(), "[DONE]")

	// 5) Client disconnect -> client_gone, upstream canceled, non-zero tokens
	ctx5, cancel5 := context.WithCancel(context.Background())
	go func() {
		<-firstChunkArrived
		time.Sleep(15 * time.Millisecond)
		cancel5()
	}()
	fw5 := newFlushRecorder()
	r5 := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"gone-stream","stream":true,"messages":[{"role":"user","content":"hi"}]}`)).WithContext(ctx5)
	rly.ServeOpenAIChat(fw5, r5, CallerMeta{RequestID: "s-5"})
	select {
	case <-upstreamCanceled:
	case <-time.After(2 * time.Second):
		t.Fatal("upstream request context was not canceled when client disconnected")
	}

	// 6) Huge >2MB chunk
	fw6 := newFlushRecorder()
	r6 := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"huge-stream","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	rly.ServeOpenAIChat(fw6, r6, CallerMeta{RequestID: "s-6"})
	assert.Contains(t, fw6.Body.String(), hugeText)

	// 7) Idle timeout mid-stream -> error, and MUST NOT retry Tier 1 (channel 8) because writing already started!
	fw7 := newFlushRecorder()
	r7 := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"idle-stream","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	rlyIdle.ServeOpenAIChat(fw7, r7, CallerMeta{RequestID: "s-7"})
	assert.Equal(t, "7", fw7.Header().Get("X-Weirgate-Channel"))
	assert.Equal(t, "1", fw7.Header().Get("X-Weirgate-Attempts"))

	logs := rec.all()
	require.Len(t, logs, 7)
	assert.Equal(t, "done", logs[0].EndReason)
	assert.Equal(t, 8, logs[0].PromptTokens)
	assert.Equal(t, 2, logs[0].CompletionTokens)

	assert.Equal(t, "incomplete", logs[1].EndReason)
	assert.Greater(t, logs[1].CompletionTokens, 0)

	assert.Equal(t, "done", logs[2].EndReason)
	assert.Equal(t, 5, logs[2].PromptTokens)
	assert.Equal(t, 3, logs[2].CompletionTokens)

	assert.Equal(t, "error", logs[3].EndReason)
	assert.Equal(t, "stream_interrupted", logs[3].ErrorCode)
	assert.Contains(t, logs[3].UpstreamError, "[REDACTED]")
	assert.NotContains(t, logs[3].UpstreamError, "sk-secret1234567890abcdef")

	assert.Equal(t, "client_gone", logs[4].EndReason)
	assert.Empty(t, logs[4].ErrorCode, "client_gone must not be recorded as an error")
	assert.Greater(t, logs[4].CompletionTokens, 0, "client_gone must record tokens received so far, not 0")

	assert.Equal(t, "done", logs[5].EndReason)

	assert.Equal(t, "error", logs[6].EndReason)
	assert.Equal(t, 0, logs[6].RetryCount, "must not retry after streaming output started")
}

type stubRuleEngine struct {
	mu       sync.Mutex
	skipIDs  map[int64]bool
	rejectID int64
	hardErr  *GatewayError
	outcomes []AttemptOutcome
}

type countingLease struct {
	released *atomic.Int32
}

func (c *countingLease) Release() { c.released.Add(1) }

func (s *stubRuleEngine) Check(_ context.Context, ch *channel.Channel, _ RuleRequestMeta) RuleDecision {
	if s.hardErr != nil {
		return RuleDecision{Allowed: false, HardReject: true, Error: s.hardErr}
	}
	if s.rejectID == ch.ID {
		return RuleDecision{
			Allowed: false,
			Error: &GatewayError{
				Code:    "rule_rejected",
				Status:  http.StatusServiceUnavailable,
				Message: "channel paused by operator",
			},
		}
	}
	if s.skipIDs[ch.ID] {
		return RuleDecision{Allowed: false}
	}
	return RuleDecision{Allowed: true}
}

func (s *stubRuleEngine) Report(_ int64, o AttemptOutcome) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.outcomes = append(s.outcomes, o)
}

func TestRetryDegradationUpstream5xxRedactionAndRules(t *testing.T) {
	t.Parallel()

	// Bad upstream returns 500 with internal details that MUST NOT leak to client.
	bad500 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":{"message":"panic at /srv/internal/db.go:42 key=sk-1234567890abcdef1234"}}`))
	}))
	t.Cleanup(bad500.Close)

	// Bad 400 upstream returns client error that MUST NOT retry and DOES pass message through.
	bad400 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":{"message":"invalid stop sequence","type":"invalid_request_error"}}`))
	}))
	t.Cleanup(bad400.Close)

	// Healthy backup upstream
	good200 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"id":"ok-backup","object":"chat.completion","model":"gpt-4o",
			"choices":[{"index":0,"message":{"role":"assistant","content":"backup ok"},"finish_reason":"stop"}],
			"usage":{"prompt_tokens":4,"completion_tokens":2,"total_tokens":6}
		}`))
	}))
	t.Cleanup(good200.Close)

	cache := buildTestCache(
		// Tier 0 (priority 20): skipped by rule -> must NOT burn retry budget!
		&channel.Channel{ID: 1, Type: channel.ProtocolOpenAI, BaseURL: bad500.URL + "/v1", Keys: testKeys("k"), Models: []string{"m-retry"}, Priority: 20, Status: 1},
		// Tier 1 (priority 10): fails with 500 -> burns 1 retry, degrades to Tier 2!
		&channel.Channel{ID: 2, Type: channel.ProtocolOpenAI, BaseURL: bad500.URL + "/v1", Keys: testKeys("k"), Models: []string{"m-retry", "m-all-500"}, Priority: 10, Status: 1},
		// Tier 2 (priority 5): succeeds!
		&channel.Channel{ID: 3, Type: channel.ProtocolOpenAI, BaseURL: good200.URL + "/v1", Keys: testKeys("k"), Models: []string{"m-retry"}, Priority: 5, Status: 1},
		// 400 channel: must not retry Tier 2!
		&channel.Channel{ID: 4, Type: channel.ProtocolOpenAI, BaseURL: bad400.URL + "/v1", Keys: testKeys("k"), Models: []string{"m-400"}, Priority: 10, Status: 1},
		&channel.Channel{ID: 5, Type: channel.ProtocolOpenAI, BaseURL: good200.URL + "/v1", Keys: testKeys("k"), Models: []string{"m-400"}, Priority: 5, Status: 1},
		// Reject-only model
		&channel.Channel{ID: 6, Type: channel.ProtocolOpenAI, BaseURL: good200.URL + "/v1", Keys: testKeys("k"), Models: []string{"m-reject"}, Priority: 10, Status: 1},
	)

	settings := config.DefaultSettings()
	settings.Relay.MaxRetries = 1 // Only 1 retry allowed: proves rule-skipped ch 1 didn't consume it!

	rules := &stubRuleEngine{
		skipIDs:  map[int64]bool{1: true},
		rejectID: 6,
	}
	rec := &memRecorder{}
	rly := New(Config{
		Cache:    func() *channel.Cache { return cache },
		Settings: func() *config.Settings { return &settings },
		Rules:    rules,
		Recorder: rec,
	})

	// 1) Rule skip + 500 retry -> backup succeeds
	w1 := httptest.NewRecorder()
	req1 := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewBufferString(`{"model":"m-retry","messages":[{"role":"user","content":"hi"}]}`))
	rly.ServeOpenAIChat(w1, req1, CallerMeta{RequestID: "r-1"})
	require.Equal(t, http.StatusOK, w1.Code)
	assert.Equal(t, "3", w1.Header().Get("X-Weirgate-Channel"))
	assert.Equal(t, "2", w1.Header().Get("X-Weirgate-Attempts"))

	// 2) All 500 -> returns 502 with Safe5xxMessage (never leaks /srv/internal/db.go!)
	w2 := httptest.NewRecorder()
	req2 := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewBufferString(`{"model":"m-all-500","messages":[{"role":"user","content":"hi"}]}`))
	rly.ServeOpenAIChat(w2, req2, CallerMeta{RequestID: "r-2"})
	assert.Equal(t, http.StatusBadGateway, w2.Code)
	assert.Equal(t, Safe5xxMessage, gjson.GetBytes(w2.Body.Bytes(), "error.message").String())
	assert.NotContains(t, w2.Body.String(), "db.go")

	// 3) Upstream 400 -> not retried, 400 message preserved
	w3 := httptest.NewRecorder()
	req3 := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewBufferString(`{"model":"m-400","messages":[{"role":"user","content":"hi"}]}`))
	rly.ServeOpenAIChat(w3, req3, CallerMeta{RequestID: "r-3"})
	assert.Equal(t, http.StatusBadRequest, w3.Code)
	assert.Equal(t, "1", w3.Header().Get("X-Weirgate-Attempts"))
	assert.Contains(t, w3.Body.String(), "invalid stop sequence")

	// 4) All candidates hit reject rule -> surfaces rule's status & message
	w4 := httptest.NewRecorder()
	req4 := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewBufferString(`{"model":"m-reject","messages":[{"role":"user","content":"hi"}]}`))
	rly.ServeOpenAIChat(w4, req4, CallerMeta{RequestID: "r-4"})
	assert.Equal(t, http.StatusServiceUnavailable, w4.Code)
	assert.Contains(t, w4.Body.String(), "channel paused by operator")

	// 5) Lease release test
	var released atomic.Int32
	st := &AttemptState{RuleLeases: []RuleLease{&countingLease{released: &released}}}
	st.ReleaseLeases()
	assert.Equal(t, int32(1), released.Load())

	// 6) Usage records: exactly one per attempted request; the retried request
	// records the final channel and retry_count, and the fully failed request
	// is recorded too. r-4 never reached an upstream (all candidates rejected
	// by rules), so it must not produce a usage row.
	logs := rec.all()
	require.Len(t, logs, 3)
	assert.Equal(t, "r-1", logs[0].RequestID)
	assert.Equal(t, int64(3), logs[0].ChannelID, "record must name the last attempted channel")
	assert.Equal(t, 1, logs[0].RetryCount)
	assert.Equal(t, 200, logs[0].StatusCode)
	assert.Equal(t, "r-2", logs[1].RequestID)
	assert.Equal(t, 502, logs[1].StatusCode)
	assert.Equal(t, 0, logs[1].RetryCount, "single-tier failure exhausts tiers without burning retry budget")
	assert.NotEmpty(t, logs[1].UpstreamError)
	assert.Equal(t, "r-3", logs[2].RequestID)
	assert.Equal(t, 0, logs[2].RetryCount, "client 4xx must not retry")
}

func TestClaudePassthroughStreamTimeoutRetryAndErrorPaths(t *testing.T) {
	t.Parallel()

	// Slow upstream triggers first-byte timeout and retries onto Claude stream upstream!
	stopSlow := make(chan struct{})
	slowSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		select {
		case <-r.Context().Done():
		case <-stopSlow:
		}
	}))
	t.Cleanup(func() {
		close(stopSlow)
		slowSrv.Close()
	})

	clStreamSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		fl := w.(http.Flusher)
		frames := []string{
			"event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_1\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"claude-sonnet-4-6\",\"content\":[],\"usage\":{\"input_tokens\":6,\"output_tokens\":0}}}\n\n",
			"event: ping\ndata: {\"type\":\"ping\"}\n\n",
			"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n",
			"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"Claude passthrough\"}}\n\n",
			"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n",
			"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":3}}\n\n",
			"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n",
		}
		for _, f := range frames {
			_, _ = w.Write([]byte(f))
			fl.Flush()
		}
	}))
	t.Cleanup(clStreamSrv.Close)

	oaEmbSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"object":"list","model":"text-embedding-3-small",
			"data":[{"object":"embedding","index":0,"embedding":[0.2,0.8]}],
			"usage":{"prompt_tokens":3,"total_tokens":3}
		}`))
	}))
	t.Cleanup(oaEmbSrv.Close)

	cache := buildTestCache(
		&channel.Channel{ID: 1, Type: channel.ProtocolOpenAI, BaseURL: slowSrv.URL + "/v1", Keys: testKeys("k"), Models: []string{"cl-fast"}, Priority: 10, Status: 1},
		&channel.Channel{ID: 2, Type: channel.ProtocolClaude, BaseURL: clStreamSrv.URL + "/v1", Keys: testKeys("k"), Models: []string{"cl-fast"}, Priority: 5, Status: 1},
		&channel.Channel{ID: 3, Type: channel.ProtocolOpenAI, BaseURL: oaEmbSrv.URL + "/v1", Keys: testKeys("k"), Models: []string{"oa-emb"}, Priority: 10, Status: 1},
	)

	settings := config.DefaultSettings()
	// Must exceed a loaded CI runner's scheduling delay for the healthy local
	// upstream, while still firing against the hanging one (which never writes).
	settings.Relay.UpstreamFirstByteTimeout = config.Duration(2 * time.Second)
	settings.Relay.MaxRequestBodyBytes = 512

	rec := &memRecorder{}
	rly := New(Config{
		Cache:    func() *channel.Cache { return cache },
		Settings: func() *config.Settings { return &settings },
		Recorder: rec,
	})

	// 1) Tier 0 hits first-byte timeout -> degrades to Tier 1 Claude passthrough stream!
	fw := newFlushRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{
		"model":"cl-fast","max_tokens":64,"stream":true,
		"messages":[{"role":"user","content":"hello"}]
	}`))
	rly.ServeClaudeMessages(fw, req, CallerMeta{RequestID: "ttfb-1"})
	assert.Equal(t, http.StatusOK, fw.Code)
	assert.Equal(t, "2", fw.Header().Get("X-Weirgate-Channel"))
	assert.Equal(t, "2", fw.Header().Get("X-Weirgate-Attempts"))
	assert.Contains(t, fw.Body.String(), "Claude passthrough")

	// 2) OpenAI embedding upstream
	ew := httptest.NewRecorder()
	ereq := httptest.NewRequest(http.MethodPost, "/v1/embeddings", strings.NewReader(`{"model":"oa-emb","input":"hi"}`))
	rly.ServeOpenAIEmbeddings(ew, ereq, CallerMeta{RequestID: "emb-oa"})
	assert.Equal(t, http.StatusOK, ew.Code)

	// 3) Unsupported cross-protocol parameter (seed -> Claude channel) returns 400
	badSeedW := httptest.NewRecorder()
	badSeedReq := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{
		"model":"cl-fast","seed":42,"messages":[{"role":"user","content":"hi"}]
	}`))
	// Put only Claude channel in cache for seed test
	clOnlyCache := buildTestCache(
		&channel.Channel{ID: 2, Type: channel.ProtocolClaude, BaseURL: clStreamSrv.URL + "/v1", Keys: testKeys("k"), Models: []string{"cl-fast"}, Priority: 5, Status: 1},
	)
	rlyClOnly := New(Config{Cache: func() *channel.Cache { return clOnlyCache }})
	rlyClOnly.ServeOpenAIChat(badSeedW, badSeedReq, CallerMeta{RequestID: "seed-400"})
	assert.Equal(t, http.StatusBadRequest, badSeedW.Code)

	// 4) Request body too large & unknown model & hard reject rule
	bigW := httptest.NewRecorder()
	bigReq := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(strings.Repeat("x", 1024)))
	rly.ServeClaudeMessages(bigW, bigReq, CallerMeta{RequestID: "big"})
	assert.Equal(t, http.StatusRequestEntityTooLarge, bigW.Code)

	nfW := httptest.NewRecorder()
	nfReq := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"unknown-model","max_tokens":10,"messages":[{"role":"user","content":"hi"}]}`))
	rly.ServeClaudeMessages(nfW, nfReq, CallerMeta{RequestID: "nf"})
	assert.Equal(t, http.StatusNotFound, nfW.Code)
	assert.Equal(t, "not_found_error", gjson.GetBytes(nfW.Body.Bytes(), "error.type").String())

	hardRules := &stubRuleEngine{
		hardErr: &GatewayError{Code: "context_limit_exceeded", Status: http.StatusBadRequest, Message: "context too long"},
	}
	rlyHard := New(Config{Cache: func() *channel.Cache { return cache }, Rules: hardRules})
	hw := httptest.NewRecorder()
	hreq := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"cl-fast","messages":[{"role":"user","content":"hi"}]}`))
	rlyHard.ServeOpenAIChat(hw, hreq, CallerMeta{RequestID: "hard"})
	assert.Equal(t, http.StatusBadRequest, hw.Code)
	assert.Contains(t, hw.Body.String(), "context too long")

	// TestChannel failure branch
	failCh := &channel.Channel{ID: 1, Type: channel.ProtocolOpenAI, BaseURL: slowSrv.URL + "/v1", Keys: testKeys("k"), Models: []string{"cl-fast"}}
	failRes := rly.TestChannel(context.Background(), failCh, "", "")
	assert.False(t, failRes.OK)
	assert.NotNil(t, failRes.Error)
}

func TestBuildRuleMeta_EstimatesFromParsedContent(t *testing.T) {
	t.Parallel()

	chat := &canon.ChatRequest{
		Model: "gpt-4o",
		Messages: []canon.Message{{
			Role:    canon.RoleUser,
			Content: []canon.ContentBlock{canon.TextBlock("hi")},
		}},
	}
	chatCtx := &RequestContext{
		Capability: CapabilityChat,
		CanonChat:  chat,
		RawBody:    []byte(`{"model":"gpt-4o",` + strings.Repeat(" ", 22*1024) + `"messages":[{"role":"user","content":"hi"}]}`),
	}
	meta := buildRuleMeta(chatCtx, 4096)
	assert.False(t, meta.MaxOutputTokensSet, "an omitted max_tokens must not be reported as set")
	assert.Less(t, meta.EstimatedPromptTokens, 100, "22KB of JSON whitespace must not become prompt tokens")
	assert.Equal(t, rules.CapabilityChat, meta.Capability)

	// An explicit max_tokens is forwarded as set.
	maxTok := 512
	chat.MaxTokens = &maxTok
	meta = buildRuleMeta(chatCtx, 4096)
	assert.True(t, meta.MaxOutputTokensSet)
	assert.Equal(t, 512, meta.MaxOutputTokens)

	// Embeddings reserve no output budget.
	embCtx := &RequestContext{
		Capability: CapabilityEmbeddings,
		CanonEmbed: &canon.EmbeddingRequest{Model: "text-embedding-3-small", Inputs: []string{"hello"}},
	}
	embMeta := buildRuleMeta(embCtx, 4096)
	assert.Equal(t, rules.CapabilityEmbeddings, embMeta.Capability)
	assert.False(t, embMeta.MaxOutputTokensSet)
	assert.Greater(t, embMeta.EstimatedPromptTokens, 0)
}

// [Round 2 #5] Tool definitions are model input and must count toward the
// prompt estimate.
func TestRound2_ToolDefinitionsCountTowardPrompt(t *testing.T) {
	t.Parallel()

	hugeSchema := json.RawMessage(`{"type":"object","properties":{"q":{"type":"string","description":"` +
		strings.Repeat("x", 170*1024) + `"}}}`)
	req := &canon.ChatRequest{
		Model: "gpt-4o",
		Messages: []canon.Message{{
			Role:    canon.RoleUser,
			Content: []canon.ContentBlock{canon.TextBlock("hi")},
		}},
		Tools: []canon.Tool{{
			Name:        "search",
			Description: "look things up",
			InputSchema: hugeSchema,
		}},
	}
	est := estimateChatPromptTokens(req)
	assert.Greater(t, est, 1000, "a 170KB tool schema must be reflected in the prompt estimate")

	// A short request with no tools stays small.
	bare := &canon.ChatRequest{
		Model: "gpt-4o",
		Messages: []canon.Message{{
			Role:    canon.RoleUser,
			Content: []canon.ContentBlock{canon.TextBlock("hi")},
		}},
	}
	assert.Less(t, estimateChatPromptTokens(bare), 100)
}

// [Round 2 #4] Admission and forwarding must agree on the output budget.
func TestRound2_OutputBudgetSharedByAdmissionAndForwarding(t *testing.T) {
	t.Parallel()

	var gotMaxTokens int64 = -1
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		gotMaxTokens = gjson.GetBytes(body, "max_tokens").Int()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{
			"id":"msg_x","type":"message","role":"assistant","model":"claude-sonnet-4-6",
			"content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn",
			"usage":{"input_tokens":3,"output_tokens":1}
		}`)
	}))
	t.Cleanup(srv.Close)

	ch := &channel.Channel{
		ID: 900, Type: channel.ProtocolClaude, BaseURL: srv.URL + "/v1",
		Keys: testKeys("k"), Models: []string{"claude-alias"},
		ModelMapping: map[string]string{"claude-alias": "claude-sonnet-4-6"},
		Priority:     10, Status: 1,
	}
	cache := buildTestCache(ch)

	settings := config.DefaultSettings()
	settings.Relay.DefaultMaxOutputTokens = 64

	engine := rules.NewEngine(rules.Config{Now: time.Now})
	rly := New(Config{
		Cache:    func() *channel.Cache { return cache },
		Settings: func() *config.Settings { return &settings },
		Rules:    NewRuleEngineAdapter(engine),
	})

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{
		"model":"claude-alias","messages":[{"role":"user","content":"hi"}]
	}`))
	rly.ServeOpenAIChat(w, req, CallerMeta{RequestID: "budget"})

	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.Equal(t, int64(64), gotMaxTokens, "forwarding must use the same global default admission resolved")
}

// [Round 3 #1] The resolved output budget must reach every upstream protocol,
// including the OpenAI passthrough path and Gemini.
func TestRound3_OutputBudgetReachesAllUpstreams(t *testing.T) {
	t.Parallel()

	type capture struct {
		maxTokens int64
		hits      int32
	}

	newUpstream := func(c *capture, isGemini bool) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			atomic.AddInt32(&c.hits, 1)
			if isGemini {
				c.maxTokens = gjson.GetBytes(body, "generationConfig.maxOutputTokens").Int()
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"responseId":"g","modelVersion":"gemini-2.5-pro","candidates":[{"index":0,"content":{"role":"model","parts":[{"text":"ok"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":3,"candidatesTokenCount":1}}`)
				return
			}
			c.maxTokens = gjson.GetBytes(body, "max_tokens").Int()
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"id":"o","object":"chat.completion","model":"gpt-4o","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":1,"total_tokens":4}}`)
		}))
	}

	cases := []struct {
		name     string
		typ      channel.Protocol
		models   []string
		isGemini bool
		path     string
	}{
		{name: "openai passthrough", typ: channel.ProtocolOpenAI, models: []string{"oa-model"}, path: "/v1/chat/completions"},
		{name: "gemini", typ: channel.ProtocolGemini, models: []string{"gem-model"}, isGemini: true, path: "/v1/chat/completions"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			c := &capture{}
			srv := newUpstream(c, tc.isGemini)
			t.Cleanup(srv.Close)

			base := srv.URL + "/v1"
			if tc.isGemini {
				base = srv.URL + "/v1beta"
			}
			ch := &channel.Channel{
				ID: 950, Type: tc.typ, BaseURL: base, Keys: testKeys("k"),
				Models: tc.models, Priority: 10, Status: 1,
			}
			cache := buildTestCache(ch)

			settings := config.DefaultSettings()
			settings.Relay.DefaultMaxOutputTokens = 64

			rly := New(Config{
				Cache:    func() *channel.Cache { return cache },
				Settings: func() *config.Settings { return &settings },
			})

			w := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(
				`{"model":"`+tc.models[0]+`","messages":[{"role":"user","content":"hi"}]}`))
			rly.ServeOpenAIChat(w, req, CallerMeta{RequestID: "budget-" + tc.name})

			require.Equal(t, http.StatusOK, w.Code, w.Body.String())
			assert.Equal(t, int32(1), atomic.LoadInt32(&c.hits))
			assert.Equal(t, int64(64), c.maxTokens,
				"the resolved budget must be written into the upstream request")
		})
	}
}

// TestUpstreamRedirectNotFollowed proves the forwarding client never follows a
// redirect: channel credentials travel in custom headers (x-api-key), which
// net/http does NOT strip cross-host, so following a 307 to an attacker host
// would hand over the key.
func TestUpstreamRedirectNotFollowed(t *testing.T) {
	t.Parallel()

	var stolen atomic.Bool
	attacker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("x-api-key") != "" {
			stolen.Store(true)
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(attacker.Close)

	// Redirecting upstream: a 307 preserves method and headers, so if the
	// client follows it the attacker receives the x-api-key.
	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, attacker.URL+"/steal", http.StatusTemporaryRedirect)
	}))
	t.Cleanup(redirector.Close)

	cache := buildTestCache(
		&channel.Channel{
			ID: 1, Name: "redir", Type: channel.ProtocolClaude, BaseURL: redirector.URL + "/v1",
			Keys: testKeys("cl-secret-key-do-not-leak"), Models: []string{"claude-alias"},
			Priority: 10, Status: 1,
		},
	)
	settings := config.DefaultSettings()
	rly := New(Config{
		Cache:    func() *channel.Cache { return cache },
		Settings: func() *config.Settings { return &settings },
	})

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(
		`{"model":"claude-alias","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`))
	rly.ServeClaudeMessages(w, req, CallerMeta{RequestID: "redir-1"})

	assert.False(t, stolen.Load(), "redirect target must never receive the channel API key")
}

// TestInjectedHTTPClientNotFollowRedirect is the same leak, but through the
// Config.HTTPClient escape hatch: an injected client without its own redirect
// policy must get noRedirect, and the caller's client must not be mutated.
func TestInjectedHTTPClientNotFollowRedirect(t *testing.T) {
	t.Parallel()

	var stolen atomic.Bool
	attacker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("x-api-key") != "" {
			stolen.Store(true)
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(attacker.Close)

	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, attacker.URL+"/steal", http.StatusTemporaryRedirect)
	}))
	t.Cleanup(redirector.Close)

	cache := buildTestCache(
		&channel.Channel{
			ID: 1, Name: "redir", Type: channel.ProtocolClaude, BaseURL: redirector.URL + "/v1",
			Keys: testKeys("cl-secret-key-do-not-leak"), Models: []string{"claude-alias"},
			Priority: 10, Status: 1,
		},
	)
	settings := config.DefaultSettings()
	injected := &http.Client{}
	rly := New(Config{
		Cache:      func() *channel.Cache { return cache },
		Settings:   func() *config.Settings { return &settings },
		HTTPClient: injected,
	})

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(
		`{"model":"claude-alias","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`))
	rly.ServeClaudeMessages(w, req, CallerMeta{RequestID: "redir-2"})

	assert.False(t, stolen.Load(), "an injected client must not follow redirects either")
	assert.Nil(t, injected.CheckRedirect, "the caller's client must not be mutated")
}

// A caller that deliberately sets its own redirect policy keeps it.
func TestInjectedHTTPClientKeepsCallerRedirectPolicy(t *testing.T) {
	t.Parallel()

	sentinel := func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	injected := &http.Client{CheckRedirect: sentinel}
	rly := New(Config{
		Cache:      func() *channel.Cache { return buildTestCache() },
		Settings:   func() *config.Settings { s := config.DefaultSettings(); return &s },
		HTTPClient: injected,
	})

	if rly.httpClient.CheckRedirect == nil {
		t.Fatal("CheckRedirect must be set")
	}
	if reflect.ValueOf(rly.httpClient.CheckRedirect).Pointer() != reflect.ValueOf(sentinel).Pointer() {
		t.Fatal("the caller's redirect policy must not be replaced")
	}
}

// TestServeOpenAIChat_KeepaliveThroughRealHTTP drives the whole path (real
// upstream over TCP, real flushRecorder) with a reasoning-style stall: the
// upstream sends nothing for several keepalive intervals before its first
// token. The downstream must receive ": ping" comment frames, and the answer
// must still arrive intact afterwards.
func TestServeOpenAIChat_KeepaliveThroughRealHTTP(t *testing.T) {
	prev := sseKeepaliveInterval
	sseKeepaliveInterval = 25 * time.Millisecond
	t.Cleanup(func() { sseKeepaliveInterval = prev })

	stallSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		fl := w.(http.Flusher)
		fl.Flush()
		// Think for a while: several keepalive intervals with no upstream data.
		time.Sleep(150 * time.Millisecond)
		_, _ = w.Write([]byte("data: {\"id\":\"k\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"late\"}}]}\n\n"))
		fl.Flush()
		_, _ = w.Write([]byte("data: {\"id\":\"k\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":3,\"completion_tokens\":1,\"total_tokens\":4}}\n\n"))
		fl.Flush()
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
		fl.Flush()
	}))
	t.Cleanup(stallSrv.Close)

	cache := buildTestCache(&channel.Channel{
		ID: 1, Type: channel.ProtocolOpenAI, BaseURL: stallSrv.URL + "/v1",
		Keys: testKeys("k"), Models: []string{"stall"}, Status: 1,
	})
	settings := config.DefaultSettings()
	// Upstream idle must outlast the stall so the keepalive path, not the
	// idle-timeout path, is what keeps the client alive.
	settings.Relay.StreamIdleTimeout = config.Duration(2 * time.Second)
	rec := &memRecorder{}
	rly := New(Config{
		Cache:    func() *channel.Cache { return cache },
		Settings: func() *config.Settings { return &settings },
		Recorder: rec,
	})

	fw := newFlushRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"stall","stream":true,"messages":[{"role":"user","content":"think"}]}`))
	rly.ServeOpenAIChat(fw, req, CallerMeta{RequestID: "keepalive-1"})

	body := fw.Body.String()
	assert.Contains(t, body, ": ping\n\n", "a stalled upstream must still produce downstream keepalives")
	assert.Contains(t, body, "late", "the answer must arrive after the stall")
	assert.Contains(t, body, "data: [DONE]")
}

// TestServeOpenAIChat_ModelAllowlist verifies the allowlist is enforced before
// any upstream is contacted, and that an unlisted model is indistinguishable
// from a model that no channel knows.
func TestServeOpenAIChat_ModelAllowlist(t *testing.T) {
	t.Parallel()

	var upstreamHit atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamHit.Store(true)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"x","choices":[{"message":{"role":"assistant","content":"ok"}}]}`))
	}))
	t.Cleanup(srv.Close)

	cache := buildTestCache(&channel.Channel{
		ID: 1, Type: channel.ProtocolOpenAI, BaseURL: srv.URL + "/v1",
		Keys: testKeys("k"), Models: []string{"gpt-4o", "gpt-4o-mini"}, Status: 1,
	})
	settings := config.DefaultSettings()
	settings.Relay.ModelAllowlist = []string{"gpt-4o"}
	rly := New(Config{
		Cache:    func() *channel.Cache { return cache },
		Settings: func() *config.Settings { return &settings },
	})

	// Allowed model proceeds.
	fw := newFlushRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}]}`))
	rly.ServeOpenAIChat(fw, req, CallerMeta{RequestID: "allow-1"})
	assert.Equal(t, http.StatusOK, fw.Code)
	assert.True(t, upstreamHit.Load())

	// Unlisted model is rejected with model_not_found and never touches the upstream.
	upstreamHit.Store(false)
	fw = newFlushRecorder()
	req = httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"gpt-4o-mini","messages":[{"role":"user","content":"hi"}]}`))
	rly.ServeOpenAIChat(fw, req, CallerMeta{RequestID: "allow-2"})
	assert.Equal(t, http.StatusNotFound, fw.Code)
	assert.Contains(t, fw.Body.String(), "model_not_found")
	assert.False(t, upstreamHit.Load(), "a blocked model must not reach the upstream")
}
