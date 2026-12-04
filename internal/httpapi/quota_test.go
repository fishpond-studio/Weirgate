package httpapi

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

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
	rly := &stubRelay{}
	h := &AIHandler{Relay: rly, Quota: &fakeQuotaGate{err: errors.New("redis down")}}

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{}`))
	req = req.WithContext(withTokenContext(req.Context(), &auth.TokenRecord{TokenID: 5, DailyTokenLimit: 100}))
	rec := httptest.NewRecorder()
	h.chatCompletions(rec, req)

	assert.True(t, rly.called, "a quota-store failure must not take the gateway down")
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

	r.Enqueue(relay.UsageRecord{TokenID: 7, PromptTokens: 100, CompletionTokens: 50})
	r.Enqueue(relay.UsageRecord{TokenID: 7, PromptTokens: 0, CompletionTokens: 0}) // no usage
	r.Enqueue(relay.UsageRecord{TokenID: 0, PromptTokens: 10})                     // system/unknown token

	assert.Len(t, inner.records, 3, "every record must still reach the wrapped recorder")
	require.Len(t, q.adds, 1, "only the request with real spend and a token id is counted")
	assert.Equal(t, int64(7), q.adds[0].tokenID)
	assert.Equal(t, int64(150), q.adds[0].tokens)
}

func TestQuotaRecorder_WriteErrorDoesNotDropRecord(t *testing.T) {
	inner := &recordingUsageRecorder{}
	q := &fakeQuotaWriter{err: errors.New("redis down")}
	r := NewQuotaRecorder(inner, q, slog.New(slog.NewTextHandler(io.Discard, nil)))

	r.Enqueue(relay.UsageRecord{TokenID: 7, PromptTokens: 10})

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
