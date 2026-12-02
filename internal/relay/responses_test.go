package relay

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fishpond-studio/Weirgate/internal/channel"
)

// newResponsesTestRelay wires a relay against a fake OpenAI upstream so the
// Responses entry can be exercised end to end without a real provider.
func newResponsesTestRelay(t *testing.T, upstream http.HandlerFunc) (*Relay, *channel.Channel) {
	t.Helper()
	srv := httptest.NewServer(upstream)
	t.Cleanup(srv.Close)

	ch := &channel.Channel{
		ID:           42,
		OwnerID:      1,
		Name:         "oa-main",
		Type:         channel.ProtocolOpenAI,
		BaseURL:      srv.URL + "/v1",
		Keys:         testKeys("sk-upstream"),
		Models:       []string{"gpt-4o"},
		ModelMapping: map[string]string{"gpt-4o": "gpt-4o-2024-08-06"},
		Priority:     10,
		Status:       channel.StatusEnabled,
	}
	cache := channel.Build([]*channel.Channel{ch}, map[int64][]string{42: ch.Models}, time.Now())
	return New(Config{Cache: func() *channel.Cache { return cache }}), ch
}

func TestServeOpenAIResponses_NonStream(t *testing.T) {
	t.Parallel()

	var gotPath, gotAuth string
	var gotBody string
	rly, _ := newResponsesTestRelay(t, func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		b, _ := io.ReadAll(r.Body)
		gotBody = string(b)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{
			"id":"chatcmpl-1","object":"chat.completion","model":"gpt-4o-2024-08-06",
			"choices":[{"index":0,"message":{"role":"assistant","content":"pong"},"finish_reason":"stop"}],
			"usage":{"prompt_tokens":5,"completion_tokens":1,"total_tokens":6}
		}`)
	})

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{
		"model":"gpt-4o",
		"input":[{"role":"user","content":[{"type":"input_text","text":"ping"}]}],
		"instructions":"be brief",
		"max_output_tokens":16
	}`))
	rly.ServeOpenAIResponses(w, req, CallerMeta{RequestID: "resp-1", UserID: 7, TokenID: 3})

	res := w.Result()
	require.Equal(t, http.StatusOK, res.StatusCode)
	assert.Equal(t, "application/json; charset=utf-8", res.Header.Get("Content-Type"))
	assert.Equal(t, "42", res.Header.Get("X-Weirgate-Channel"))
	assert.Equal(t, "1", res.Header.Get("X-Weirgate-Attempts"))

	// The upstream is reached through the existing chat-completions adaptor.
	assert.Equal(t, "/v1/chat/completions", gotPath)
	assert.Equal(t, "Bearer sk-upstream", gotAuth)
	assert.Contains(t, gotBody, `"gpt-4o-2024-08-06"`)
	assert.Contains(t, gotBody, `"max_tokens":16`)
	assert.Contains(t, gotBody, `"role":"system"`)
	assert.Contains(t, gotBody, "be brief")

	body, _ := io.ReadAll(res.Body)
	assert.Contains(t, string(body), `"object":"response"`)
	assert.Contains(t, string(body), `"status":"completed"`)
	assert.Contains(t, string(body), `"type":"output_text"`)
	assert.Contains(t, string(body), `"text":"pong"`)
	assert.Contains(t, string(body), `"input_tokens":5`)
	assert.Contains(t, string(body), `"output_tokens":1`)
	assert.Contains(t, string(body), `"total_tokens":6`)
}

func TestServeOpenAIResponses_Stream(t *testing.T) {
	t.Parallel()

	rly, _ := newResponsesTestRelay(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		flusher := w.(http.Flusher)
		for _, chunk := range []string{
			`{"id":"c1","object":"chat.completion.chunk","model":"gpt-4o-2024-08-06","choices":[{"index":0,"delta":{"role":"assistant","content":"Hel"}}]}`,
			`{"id":"c1","object":"chat.completion.chunk","model":"gpt-4o-2024-08-06","choices":[{"index":0,"delta":{"content":"lo"}}]}`,
			`{"id":"c1","object":"chat.completion.chunk","model":"gpt-4o-2024-08-06","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":4,"completion_tokens":2,"total_tokens":6}}`,
		} {
			_, _ = io.WriteString(w, "data: "+chunk+"\n\n")
			flusher.Flush()
		}
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
		flusher.Flush()
	})

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/responses",
		strings.NewReader(`{"model":"gpt-4o","input":"ping","stream":true}`))
	rly.ServeOpenAIResponses(w, req, CallerMeta{RequestID: "resp-2"})

	res := w.Result()
	require.Equal(t, http.StatusOK, res.StatusCode)
	assert.Equal(t, "text/event-stream", res.Header.Get("Content-Type"))

	body, _ := io.ReadAll(res.Body)
	out := string(body)
	assert.Contains(t, out, "event: response.created\n")
	assert.Contains(t, out, "event: response.output_item.added\n")
	assert.Contains(t, out, "event: response.content_part.added\n")
	assert.Contains(t, out, `"delta":"Hel"`)
	assert.Contains(t, out, `"delta":"lo"`)
	assert.Contains(t, out, "event: response.output_text.done\n")
	assert.Contains(t, out, "event: response.completed\n")
	// The Responses wire format never emits chat-completions markers.
	assert.NotContains(t, out, "chat.completion.chunk")
	assert.NotContains(t, out, "data: [DONE]")
}

func TestServeOpenAIResponses_StreamToolCall(t *testing.T) {
	t.Parallel()

	rly, _ := newResponsesTestRelay(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		flusher := w.(http.Flusher)
		for _, chunk := range []string{
			`{"id":"c1","object":"chat.completion.chunk","model":"gpt-4o-2024-08-06","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call_7","type":"function","function":{"name":"get_weather","arguments":"{\"ci"}}]}}]}`,
			`{"id":"c1","object":"chat.completion.chunk","model":"gpt-4o-2024-08-06","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"ty\":\"SF\"}"}}]}}]}`,
			`{"id":"c1","object":"chat.completion.chunk","model":"gpt-4o-2024-08-06","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":8,"completion_tokens":5,"total_tokens":13}}`,
		} {
			_, _ = io.WriteString(w, "data: "+chunk+"\n\n")
			flusher.Flush()
		}
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
		flusher.Flush()
	})

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{
		"model":"gpt-4o","stream":true,
		"input":[{"role":"user","content":[{"type":"input_text","text":"weather?"}]}],
		"tools":[{"type":"function","name":"get_weather","parameters":{"type":"object","properties":{"city":{"type":"string"}}}}]
	}`))
	rly.ServeOpenAIResponses(w, req, CallerMeta{RequestID: "resp-3"})

	require.Equal(t, http.StatusOK, w.Result().StatusCode)
	body, _ := io.ReadAll(w.Result().Body)
	out := string(body)
	assert.Contains(t, out, `"type":"function_call"`)
	assert.Contains(t, out, `"call_id":"call_7"`)
	assert.Contains(t, out, "event: response.function_call_arguments.delta\n")
	assert.Contains(t, out, "event: response.function_call_arguments.done\n")
	assert.Contains(t, out, "event: response.completed\n")
}

func TestServeOpenAIResponses_Errors(t *testing.T) {
	t.Parallel()

	rly, _ := newResponsesTestRelay(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	})

	tests := []struct {
		name       string
		body       string
		wantStatus int
		wantErr    string
	}{
		{
			name:       "stateless features rejected",
			body:       `{"model":"gpt-4o","input":"hi","previous_response_id":"resp_1"}`,
			wantStatus: http.StatusBadRequest,
			wantErr:    "previous_response_id is not supported",
		},
		{
			name:       "hosted tool rejected",
			body:       `{"model":"gpt-4o","input":"hi","tools":[{"type":"web_search"}]}`,
			wantStatus: http.StatusBadRequest,
			wantErr:    "hosted tool",
		},
		{
			name:       "unknown model",
			body:       `{"model":"nope","input":"hi"}`,
			wantStatus: http.StatusNotFound,
			wantErr:    "not available",
		},
		{
			name:       "empty body",
			body:       ``,
			wantStatus: http.StatusBadRequest,
			wantErr:    "must not be empty",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			w := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(tc.body))
			rly.ServeOpenAIResponses(w, req, CallerMeta{RequestID: "resp-err"})

			require.Equal(t, tc.wantStatus, w.Result().StatusCode)
			body, _ := io.ReadAll(w.Result().Body)
			assert.Contains(t, string(body), tc.wantErr)
			// Responses uses the OpenAI error envelope, not the Anthropic one.
			assert.Contains(t, string(body), `"error":{`)
			assert.Contains(t, string(body), `"type":"invalid_request_error"`)
		})
	}
}

func TestServeOpenAIResponses_RecordsEntryProtocol(t *testing.T) {
	t.Parallel()

	rec := &capturingRecorder{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{
			"id":"c1","object":"chat.completion","model":"gpt-4o-2024-08-06",
			"choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],
			"usage":{"prompt_tokens":2,"completion_tokens":1,"total_tokens":3}
		}`)
	}))
	t.Cleanup(srv.Close)

	ch := &channel.Channel{
		ID: 7, OwnerID: 1, Name: "oa", Type: channel.ProtocolOpenAI,
		BaseURL: srv.URL + "/v1", Keys: testKeys("k"), Models: []string{"gpt-4o"},
		Priority: 10, Status: channel.StatusEnabled,
	}
	cache := channel.Build([]*channel.Channel{ch}, map[int64][]string{7: ch.Models}, time.Now())
	rly := New(Config{
		Cache:    func() *channel.Cache { return cache },
		Recorder: rec,
	})

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/responses",
		strings.NewReader(`{"model":"gpt-4o","input":"hi"}`))
	rly.ServeOpenAIResponses(w, req, CallerMeta{RequestID: "resp-usage", UserID: 3, TokenID: 4})

	require.Equal(t, http.StatusOK, w.Result().StatusCode)
	require.Len(t, rec.records, 1)
	got := rec.records[0]
	assert.Equal(t, string(EntryOpenAIResponses), got.EntryProtocol)
	assert.Equal(t, string(CapabilityChat), got.Kind)
	assert.Equal(t, 2, got.PromptTokens)
	assert.Equal(t, 1, got.CompletionTokens)
	assert.Equal(t, http.StatusOK, got.StatusCode)
}

// capturingRecorder collects usage records for assertions.
type capturingRecorder struct {
	records []UsageRecord
}

func (c *capturingRecorder) Enqueue(rec UsageRecord) {
	c.records = append(c.records, rec)
}
