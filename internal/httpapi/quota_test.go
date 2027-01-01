package httpapi

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fishpond-studio/Weirgate/internal/auth"
	"github.com/fishpond-studio/Weirgate/internal/relay"
)

// --- fakes -----------------------------------------------------------------

type fakeQuotaGate struct {
	exhausted bool
	err       error
	calls     int
}

func (f *fakeQuotaGate) Exhausted(_ context.Context, _ int64, _ int64) (bool, error) {
	f.calls++
	return f.exhausted, f.err
}

type fakeQuotaWriter struct {
	mu   sync.Mutex
	adds []struct {
		tokenID int64
		tokens  int64
	}
	err error
}

func (f *fakeQuotaWriter) Add(_ context.Context, tokenID, tokens int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return f.err
	}
	f.adds = append(f.adds, struct {
		tokenID int64
		tokens  int64
	}{tokenID, tokens})
	return nil
}

// stubRelay records whether it was reached.
type stubRelay struct{ called bool }

func (s *stubRelay) ServeOpenAIChat(w http.ResponseWriter, r *http.Request, _ relay.CallerMeta) {
	s.called = true
}
func (s *stubRelay) ServeOpenAIEmbeddings(w http.ResponseWriter, r *http.Request, _ relay.CallerMeta) {
	s.called = true
}
func (s *stubRelay) ServeOpenAIResponses(w http.ResponseWriter, r *http.Request, _ relay.CallerMeta) {
	s.called = true
}
func (s *stubRelay) ServeClaudeMessages(w http.ResponseWriter, r *http.Request, _ relay.CallerMeta) {
	s.called = true
}

// --- gate -----------------------------------------------------------------

func TestQuotaBlocked_ExhaustedRejectsAllEndpoints(t *testing.T) {
	endpoints := []struct {
		name   string
		path   string
		invoke func(*AIHandler, http.ResponseWriter, *http.Request)
	}{
		{"chat", "/v1/chat/completions", (*AIHandler).chatCompletions},
		{"responses", "/v1/responses", (*AIHandler).responses},
		{"embeddings", "/v1/embeddings", (*AIHandler).embeddings},
		{"messages", "/v1/messages", (*AIHandler).claudeMessages},
	}
	for _, ep := range endpoints {
		t.Run(ep.name, func(t *testing.T) {
			rly := &stubRelay{}
			h := &AIHandler{Relay: rly, Quota: &fakeQuotaGate{exhausted: true}}

			req := httptest.NewRequest(http.MethodPost, ep.path, strings.NewReader(`{}`))
			req = req.WithContext(withTokenContext(req.Context(), &auth.TokenRecord{
				TokenID: 5, DailyTokenLimit: 1000,
			}))
			rec := httptest.NewRecorder()
			ep.invoke(h, rec, req)

			assert.Equal(t, http.StatusTooManyRequests, rec.Code)
			assert.False(t, rly.called, "an exhausted token must not reach the relay")
		})
	}
}

func TestQuotaBlocked_UnlimitedTokenSkipsCheck(t *testing.T) {
	rly := &stubRelay{}
	gate := &fakeQuotaGate{exhausted: true}
	h := &AIHandler{Relay: rly, Quota: gate}

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{}`))
	req = req.WithContext(withTokenContext(req.Context(), &auth.TokenRecord{TokenID: 5, DailyTokenLimit: 0}))
	rec := httptest.NewRecorder()
	h.chatCompletions(rec, req)

	assert.Equal(t, 0, gate.calls, "limit 0 must not even query the counter")
	assert.True(t, rly.called)
}

func TestQuotaBlocked_GateErrorFailsOpen(t *testing.T) {
	var logs bytes.Buffer
	var quotaErrs int
	rly := &stubRelay{}
	h := &AIHandler{
		Relay:        rly,
		Quota:        &fakeQuotaGate{err: errors.New("redis down")},
		Logger:       slog.New(slog.NewTextHandler(&logs, nil)),
		OnQuotaError: func() { quotaErrs++ },
	}

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{}`))
	req = req.WithContext(withRequestID(req.Context(), "req-quota-err"))
	req = req.WithContext(withTokenContext(req.Context(), &auth.TokenRecord{TokenID: 5, DailyTokenLimit: 100}))
	rec := httptest.NewRecorder()
	h.chatCompletions(rec, req)

	assert.True(t, rly.called, "a quota-store failure must not take the gateway down")
	assert.Equal(t, 1, quotaErrs, "fail-open error must increment the quota error hook")
	assert.Contains(t, logs.String(), "daily quota check failed")
	assert.Contains(t, logs.String(), "request_id=req-quota-err")
	assert.Contains(t, logs.String(), "redis down")
}

func TestQuotaBlocked_NoQuotaConfiguredIsNoop(t *testing.T) {
	rly := &stubRelay{}
	h := &AIHandler{Relay: rly}

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{}`))
	rec := httptest.NewRecorder()
	h.chatCompletions(rec, req)

	assert.True(t, rly.called)
}

// --- recorder -------------------------------------------------------------

func TestQuotaRecorder_MirrorsSpendAndForwards(t *testing.T) {
	inner := &recordingUsageRecorder{}
	q := &fakeQuotaWriter{}
	r := NewQuotaRecorder(inner, q, slog.New(slog.NewTextHandler(io.Discard, nil)))

	r.Enqueue(relay.UsageRecord{TokenID: 7, DailyTokenLimit: 1000, PromptTokens: 100, CompletionTokens: 50})
	r.Enqueue(relay.UsageRecord{TokenID: 7, DailyTokenLimit: 1000, PromptTokens: 0, CompletionTokens: 0}) // no usage
	r.Enqueue(relay.UsageRecord{TokenID: 0, DailyTokenLimit: 1000, PromptTokens: 10})                     // system/unknown token
	r.Enqueue(relay.UsageRecord{TokenID: 8, DailyTokenLimit: 0, PromptTokens: 500})                       // unlimited token

	assert.Len(t, inner.records, 4, "every record must still reach the wrapped recorder")
	// The quota write is queued to a worker, so poll instead of asserting
	// immediately.
	require.Eventually(t, func() bool {
		q.mu.Lock()
		defer q.mu.Unlock()
		return len(q.adds) == 1
	}, time.Second, 5*time.Millisecond, "only limited tokens with real spend and a token id are counted")
	q.mu.Lock()
	defer q.mu.Unlock()
	assert.Equal(t, int64(7), q.adds[0].tokenID)
	assert.Equal(t, int64(150), q.adds[0].tokens)
}

func TestCallerMeta_PropagatesDailyTokenLimit(t *testing.T) {
	h := &AIHandler{}
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	req = req.WithContext(withTokenContext(req.Context(), &auth.TokenRecord{
		TokenID: 9, DailyTokenLimit: 5000,
	}))

	meta := h.callerMeta(req)
	assert.Equal(t, int64(9), meta.TokenID)
	assert.Equal(t, int64(5000), meta.DailyTokenLimit, "limit must flow into UsageRecord so unlimited tokens skip Redis")
}

func TestQuotaRecorder_WriteErrorDoesNotDropRecord(t *testing.T) {
	inner := &recordingUsageRecorder{}
	q := &fakeQuotaWriter{err: errors.New("redis down")}
	r := NewQuotaRecorder(inner, q, slog.New(slog.NewTextHandler(io.Discard, nil)))

	r.Enqueue(relay.UsageRecord{TokenID: 7, DailyTokenLimit: 100, PromptTokens: 10})

	assert.Len(t, inner.records, 1, "accounting must not depend on the budget store")
}

func TestQuotaRecorder_NilDepsPassthrough(t *testing.T) {
	inner := &recordingUsageRecorder{}
	assert.Equal(t, inner, NewQuotaRecorder(inner, nil, nil))
}

type recordingUsageRecorder struct {
	records []relay.UsageRecord
}

func (r *recordingUsageRecorder) Enqueue(rec relay.UsageRecord) {
	r.records = append(r.records, rec)
}

// --- update endpoint ------------------------------------------------------

func TestTokenUpdate_ChangesLimitAndAudits(t *testing.T) {
	h, tokens, sessions := newTokenFixture(t)
	info := tokens.seed(1, "prod")
	router, sid, csrf := tokenAdmin(t, h, sessions)

	rec := doTokenRequest(t, router, "PATCH", "/api/tokens/"+itoa64(info.ID),
		`{"daily_token_limit":50000}`, sid, csrf)
	require.Equal(t, http.StatusOK, rec.Code)

	data := decodeData(t, rec)
	assert.EqualValues(t, 50000, data["daily_token_limit"])
	require.NotEmpty(t, tokens.audits)
	assert.Equal(t, "token.limit", tokens.audits[len(tokens.audits)-1].Action)
}

func TestTokenUpdate_RejectsBadLimit(t *testing.T) {
	h, tokens, sessions := newTokenFixture(t)
	info := tokens.seed(1, "prod")
	router, sid, csrf := tokenAdmin(t, h, sessions)

	for _, body := range []string{`{}`, `{"daily_token_limit":-1}`} {
		rec := doTokenRequest(t, router, "PATCH", "/api/tokens/"+itoa64(info.ID), body, sid, csrf)
		assert.Equal(t, http.StatusBadRequest, rec.Code, body)
	}
}

func TestTokenUpdate_ForbiddenForOtherUsersToken(t *testing.T) {
	h, tokens, sessions := newTokenFixture(t)
	other := tokens.seed(1, "admins-token")        // owned by user 1
	router, sid, csrf := tokenUser(t, h, sessions) // acting as user 2

	rec := doTokenRequest(t, router, "PATCH", "/api/tokens/"+itoa64(other.ID),
		`{"daily_token_limit":1}`, sid, csrf)
	assert.Equal(t, http.StatusForbidden, rec.Code)
}

func TestTokenCreate_StoresDailyLimit(t *testing.T) {
	h, tokens, sessions := newTokenFixture(t)
	router, sid, csrf := tokenAdmin(t, h, sessions)

	rec := doTokenRequest(t, router, "POST", "/api/tokens",
		`{"name":"limited","daily_token_limit":25000}`, sid, csrf)
	require.Equal(t, http.StatusCreated, rec.Code)
	assert.Equal(t, int64(25000), tokens.lastCreate.dailyLimit)

	data := decodeData(t, rec)
	assert.EqualValues(t, 25000, data["daily_token_limit"])
}

func TestTokenCreate_RejectsNegativeLimit(t *testing.T) {
	h, _, sessions := newTokenFixture(t)
	router, sid, csrf := tokenAdmin(t, h, sessions)

	rec := doTokenRequest(t, router, "POST", "/api/tokens",
		`{"name":"bad","daily_token_limit":-5}`, sid, csrf)
	assert.Equal(t, http.StatusBadRequest, rec.Code)
}

func TestTokenList_IncludesDailyLimit(t *testing.T) {
	h, tokens, sessions := newTokenFixture(t)
	info := tokens.seed(1, "prod")
	info.DailyTokenLimit = 1234
	router, sid, csrf := tokenAdmin(t, h, sessions)

	rec := doTokenRequest(t, router, "GET", "/api/tokens", "", sid, csrf)
	require.Equal(t, http.StatusOK, rec.Code)
	items := decodeData(t, rec)["items"].([]any)
	require.Len(t, items, 1)
	assert.EqualValues(t, 1234, items[0].(map[string]any)["daily_token_limit"])
}

// TestListModels_RespectsAllowlist pins that the public model list cannot
// disclose a model the dispatch path would reject. Without this the
// "model_not_found is indistinguishable from unknown" claim in API.md is false
// for anyone who calls GET /v1/models.
func TestListModels_RespectsAllowlist(t *testing.T) {
	h := &AIHandler{
		Models:    staticModels{"gpt-4o", "secret-fine-tune", "claude-sonnet-4-6"},
		Allowlist: func() []string { return []string{"gpt-4o", "claude-sonnet-4-6"} },
	}
	rec := httptest.NewRecorder()
	h.listModels(rec, httptest.NewRequest(http.MethodGet, "/v1/models", nil))
	require.Equal(t, http.StatusOK, rec.Code)

	body := rec.Body.String()
	assert.Contains(t, body, "gpt-4o")
	assert.Contains(t, body, "claude-sonnet-4-6")
	assert.NotContains(t, body, "secret-fine-tune", "an allowlisted-out model must not be listed")

	// An empty allowlist lists everything, matching dispatch.
	h.Allowlist = func() []string { return nil }
	rec = httptest.NewRecorder()
	h.listModels(rec, httptest.NewRequest(http.MethodGet, "/v1/models", nil))
	assert.Contains(t, rec.Body.String(), "secret-fine-tune")

	// A nil Allowlist (not wired) also lists everything.
	h.Allowlist = nil
	rec = httptest.NewRecorder()
	h.listModels(rec, httptest.NewRequest(http.MethodGet, "/v1/models", nil))
	assert.Contains(t, rec.Body.String(), "secret-fine-tune")
}

// TestListModels_DoesNotMutateSource guards against filtering the slice
// returned by ListModels in place, which could corrupt a shared cache.
func TestListModels_DoesNotMutateSource(t *testing.T) {
	src := staticModels{"gpt-4o", "hidden"}
	h := &AIHandler{Models: src, Allowlist: func() []string { return []string{"gpt-4o"} }}

	h.listModels(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/v1/models", nil))
	assert.Equal(t, staticModels{"gpt-4o", "hidden"}, src, "the source slice must be untouched")
}
