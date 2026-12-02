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
// one row. Relay must mint an id itself rather than trust the HTTP layer's
// middleware wiring.
func TestEnsureRequestID_MintsWhenEmpty(t *testing.T) {
	t.Parallel()

	got := ensureRequestID(CallerMeta{UserID: 7})
	assert.NotEmpty(t, got.RequestID)
	assert.EqualValues(t, 7, got.UserID)

	other := ensureRequestID(CallerMeta{UserID: 7})
	assert.NotEqual(t, got.RequestID, other.RequestID, "each request needs a distinct id")
}

func TestEnsureRequestID_PreservesSuppliedID(t *testing.T) {
	t.Parallel()

	got := ensureRequestID(CallerMeta{RequestID: "client-supplied", UserID: 3, TokenID: 9})
	assert.Equal(t, "client-supplied", got.RequestID)
	assert.EqualValues(t, 3, got.UserID)
	assert.EqualValues(t, 9, got.TokenID)
}

// Every entry protocol must mint an id, not just the OpenAI chat path.
func TestServe_AllProtocolsRecordNonEmptyUniqueRequestIDs(t *testing.T) {
	t.Parallel()

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/messages"):
			_, _ = io.WriteString(w, `{"id":"msg_1","type":"message","role":"assistant","model":"claude-sonnet-4-6","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":3,"output_tokens":2}}`)
		case strings.HasSuffix(r.URL.Path, "/embeddings"):
			_, _ = io.WriteString(w, `{"object":"list","data":[{"object":"embedding","index":0,"embedding":[0.1,0.2]}],"model":"emb-model","usage":{"prompt_tokens":4,"total_tokens":4}}`)
		case strings.HasSuffix(r.URL.Path, "/responses"):
			_, _ = io.WriteString(w, `{"id":"resp_up","object":"response","model":"gpt-4o","status":"completed","output":[{"type":"message","id":"msg_1","role":"assistant","content":[{"type":"output_text","text":"ok"}]}],"usage":{"input_tokens":3,"output_tokens":2}}`)
		default:
			_, _ = io.WriteString(w, `{"id":"chatcmpl-1","object":"chat.completion","model":"gpt-4o","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":2,"total_tokens":5}}`)
		}
	}))
	t.Cleanup(upstream.Close)

	cache := buildTestCache(&channel.Channel{
		ID: 1, Name: "oa", Type: channel.ProtocolOpenAI, BaseURL: upstream.URL + "/v1",
		Keys: testKeys("sk-test-1234567890"), Models: []string{"gpt-4o", "emb-model"},
		Priority: 10, Status: channel.StatusEnabled,
	})
	rec := &memRecorder{}
	rly := New(Config{Cache: func() *channel.Cache { return cache }, Recorder: rec})

	serve := func(fn func(http.ResponseWriter, *http.Request, CallerMeta), path, body string) {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		// CallerMeta deliberately omits RequestID, mirroring a router built
		// without the RequestID middleware.
		fn(w, req, CallerMeta{UserID: 1})
		require.Equal(t, http.StatusOK, w.Code, "path %s: %s", path, w.Body.String())
	}

	chatBody := `{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}]}`
	serve(rly.ServeOpenAIChat, "/v1/chat/completions", chatBody)
	serve(rly.ServeOpenAIChat, "/v1/chat/completions", chatBody)
	serve(rly.ServeOpenAIEmbeddings, "/v1/embeddings", `{"model":"emb-model","input":"hi"}`)
	serve(rly.ServeOpenAIResponses, "/v1/responses", `{"model":"gpt-4o","input":"hi"}`)

	records := rec.all()
	require.Len(t, records, 4)
	seen := make(map[string]bool, len(records))
	for _, r := range records {
		assert.NotEmpty(t, r.RequestID, "every usage record needs an id")
		assert.False(t, seen[r.RequestID], "ids must be unique, got duplicate %q", r.RequestID)
		seen[r.RequestID] = true
	}
}

// The Claude entry has its own Serve method and must be covered too.
func TestServeClaudeMessages_MintsRequestID(t *testing.T) {
	t.Parallel()

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"msg_1","type":"message","role":"assistant","model":"claude-sonnet-4-6","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":3,"output_tokens":2}}`)
	}))
	t.Cleanup(upstream.Close)

	cache := buildTestCache(&channel.Channel{
		ID: 1, Name: "cl", Type: channel.ProtocolClaude, BaseURL: upstream.URL + "/v1",
		Keys: testKeys("sk-test-1234567890"), Models: []string{"claude-alias"},
		Priority: 10, Status: channel.StatusEnabled,
	})
	rec := &memRecorder{}
	rly := New(Config{Cache: func() *channel.Cache { return cache }, Recorder: rec})

	for i := 0; i < 2; i++ {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/v1/messages",
			strings.NewReader(`{"model":"claude-alias","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`))
		rly.ServeClaudeMessages(w, req, CallerMeta{UserID: 1})
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	}

	records := rec.all()
	require.Len(t, records, 2)
	assert.NotEmpty(t, records[0].RequestID)
	assert.NotEmpty(t, records[1].RequestID)
	assert.NotEqual(t, records[0].RequestID, records[1].RequestID)
}
