package relay

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fishpond-studio/Weirgate/internal/channel"
)

// Regression for issue #28's underlying hazard: usage_logs deduplicates on
// (request_id, created_at), so an empty request id degrades the key to a bare
// timestamp and two requests landing in the same microsecond collapse into
// one row. Fallback replay also skips empty ids outright. Relay must mint an
// id itself rather than trust the HTTP layer's middleware wiring.
func TestEnsureRequestID_MintsWhenEmpty(t *testing.T) {
	t.Parallel()

	w := httptest.NewRecorder()
	got := ensureRequestID(w, CallerMeta{UserID: 7})
	assert.NotEmpty(t, got.RequestID)
	assert.EqualValues(t, 7, got.UserID)
	assert.Equal(t, got.RequestID, w.Header().Get("X-Request-Id"),
		"a minted id must be visible to the caller")

	other := ensureRequestID(httptest.NewRecorder(), CallerMeta{UserID: 7})
	assert.NotEqual(t, got.RequestID, other.RequestID, "each request needs a distinct id")
}

func TestEnsureRequestID_PreservesSuppliedID(t *testing.T) {
	t.Parallel()

	w := httptest.NewRecorder()
	got := ensureRequestID(w, CallerMeta{RequestID: "client-supplied", UserID: 3, TokenID: 9})
	assert.Equal(t, "client-supplied", got.RequestID)
	assert.EqualValues(t, 3, got.UserID)
	assert.EqualValues(t, 9, got.TokenID)
	assert.Empty(t, w.Header().Get("X-Request-Id"),
		"the middleware owns the header when it supplied the id")
}

// entryProtocol describes one routed entry point for the table below. Adding
// a fifth protocol means adding a row here, so "every entry mints an id" is
// enforced by the table rather than by remembering to write another test.
type entryProtocol struct {
	name         string
	upstreamType channel.Protocol
	path         string
	body         string
	response     string
	serve        func(*Relay, http.ResponseWriter, *http.Request, CallerMeta)
}

func entryProtocols() []entryProtocol {
	return []entryProtocol{
		{
			name: "openai_chat", upstreamType: channel.ProtocolOpenAI,
			path: "/v1/chat/completions",
			body: `{"model":"m","messages":[{"role":"user","content":"hi"}]}`,
			response: `{"id":"chatcmpl-1","object":"chat.completion","model":"m",
				"choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],
				"usage":{"prompt_tokens":3,"completion_tokens":2,"total_tokens":5}}`,
			serve: func(r *Relay, w http.ResponseWriter, req *http.Request, m CallerMeta) {
				r.ServeOpenAIChat(w, req, m)
			},
		},
		{
			name: "anthropic_messages", upstreamType: channel.ProtocolClaude,
			path: "/v1/messages",
			body: `{"model":"m","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`,
			response: `{"id":"msg_1","type":"message","role":"assistant","model":"m",
				"content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn",
				"usage":{"input_tokens":3,"output_tokens":2}}`,
			serve: func(r *Relay, w http.ResponseWriter, req *http.Request, m CallerMeta) {
				r.ServeClaudeMessages(w, req, m)
			},
		},
		{
			name: "openai_responses", upstreamType: channel.ProtocolOpenAI,
			path: "/v1/responses",
			body: `{"model":"m","input":"hi"}`,
			response: `{"id":"resp_up","object":"response","model":"m","status":"completed",
				"output":[{"type":"message","id":"msg_1","role":"assistant",
				"content":[{"type":"output_text","text":"ok"}]}],
				"usage":{"input_tokens":3,"output_tokens":2}}`,
			serve: func(r *Relay, w http.ResponseWriter, req *http.Request, m CallerMeta) {
				r.ServeOpenAIResponses(w, req, m)
			},
		},
		{
			name: "openai_embeddings", upstreamType: channel.ProtocolOpenAI,
			path: "/v1/embeddings",
			body: `{"model":"m","input":"hi"}`,
			response: `{"object":"list","model":"m",
				"data":[{"object":"embedding","index":0,"embedding":[0.1,0.2]}],
				"usage":{"prompt_tokens":4,"total_tokens":4}}`,
			serve: func(r *Relay, w http.ResponseWriter, req *http.Request, m CallerMeta) {
				r.ServeOpenAIEmbeddings(w, req, m)
			},
		},
	}
}

// Every entry protocol must mint a non-empty, distinct id and echo it, even
// when the caller supplies none (a router built without RequestID middleware).
func TestServe_EveryProtocolMintsAndEchoesRequestID(t *testing.T) {
	t.Parallel()

	for _, ep := range entryProtocols() {
		t.Run(ep.name, func(t *testing.T) {
			t.Parallel()

			resp := ep.response
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, resp)
			}))
			t.Cleanup(upstream.Close)

			cache := buildTestCache(&channel.Channel{
				ID: 1, Name: "up", Type: ep.upstreamType, BaseURL: upstream.URL + "/v1",
				Keys: testKeys("sk-test-1234567890"), Models: []string{"m"},
				Priority: 10, Status: channel.StatusEnabled,
			})
			rec := &memRecorder{}
			rly := New(Config{Cache: func() *channel.Cache { return cache }, Recorder: rec})

			headers := make([]string, 0, 2)
			for i := 0; i < 2; i++ {
				w := httptest.NewRecorder()
				req := httptest.NewRequest(http.MethodPost, ep.path, strings.NewReader(ep.body))
				ep.serve(rly, w, req, CallerMeta{UserID: 1})
				require.Equal(t, http.StatusOK, w.Code, w.Body.String())
				headers = append(headers, w.Header().Get("X-Request-Id"))
			}

			records := rec.all()
			require.Len(t, records, 2)
			assert.NotEmpty(t, records[0].RequestID)
			assert.NotEmpty(t, records[1].RequestID)
			assert.NotEqual(t, records[0].RequestID, records[1].RequestID,
				"two requests must not share an id")
			assert.Equal(t, []string{records[0].RequestID, records[1].RequestID}, headers,
				"the id stored in usage_logs must be the one the caller saw")
		})
	}
}
