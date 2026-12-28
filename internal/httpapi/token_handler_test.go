package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/fishpond-studio/Weirgate/internal/auth"
	"github.com/fishpond-studio/Weirgate/internal/channel"
	"github.com/fishpond-studio/Weirgate/internal/cryptox"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// --- fakes -----------------------------------------------------------------

type fakeTokens struct {
	infos      map[int64]*auth.TokenInfo
	users      map[int64]bool
	nextID     int64
	hashes     map[int64]string
	audits     []channel.AuditEntry
	createErr  error
	listErr    error
	getErr     error
	deleteErr  error
	lastCreate struct {
		userID     int64
		name       string
		expiresAt  *time.Time
		dailyLimit int64
	}
}

func newFakeTokens() *fakeTokens {
	return &fakeTokens{
		infos:  map[int64]*auth.TokenInfo{},
		users:  map[int64]bool{1: true, 2: true},
		nextID: 1,
		hashes: map[int64]string{},
	}
}

func (f *fakeTokens) seed(userID int64, name string) *auth.TokenInfo {
	info := &auth.TokenInfo{
		ID: f.nextID, UserID: userID, Name: name, Status: 1, CreatedAt: time.Now(),
	}
	f.nextID++
	f.infos[info.ID] = info
	return info
}

func (f *fakeTokens) ListTokens(_ context.Context, userID int64) ([]auth.TokenInfo, error) {
	if f.listErr != nil {
		return nil, f.listErr
	}
	out := make([]auth.TokenInfo, 0)
	for id := f.nextID - 1; id >= 1; id-- {
		if info, ok := f.infos[id]; ok && info.UserID == userID {
			out = append(out, *info)
		}
	}
	return out, nil
}

func (f *fakeTokens) GetToken(_ context.Context, id int64) (*auth.TokenInfo, error) {
	if f.getErr != nil {
		return nil, f.getErr
	}
	info, ok := f.infos[id]
	if !ok {
		return nil, auth.ErrTokenNotFound
	}
	return info, nil
}

func (f *fakeTokens) CreateTokenWithAudit(_ context.Context, userID int64, hash, name string, expiresAt *time.Time, dailyTokenLimit int64, audit channel.AuditEntry) (int64, error) {
	if f.createErr != nil {
		return 0, f.createErr
	}
	if !f.users[userID] {
		return 0, auth.ErrUserNotFound
	}
	info := &auth.TokenInfo{
		ID: f.nextID, UserID: userID, Name: name, Status: 1, ExpiresAt: expiresAt,
		CreatedAt: time.Now(), DailyTokenLimit: dailyTokenLimit,
	}
	f.nextID++
	f.infos[info.ID] = info
	f.hashes[info.ID] = hash
	f.audits = append(f.audits, audit)
	f.lastCreate.userID = userID
	f.lastCreate.name = name
	f.lastCreate.expiresAt = expiresAt
	f.lastCreate.dailyLimit = dailyTokenLimit
	return info.ID, nil
}

func (f *fakeTokens) UpdateTokenDailyLimit(_ context.Context, id int64, limit int64, audit channel.AuditEntry) (*auth.TokenInfo, error) {
	info, ok := f.infos[id]
	if !ok {
		return nil, auth.ErrTokenNotFound
	}
	info.DailyTokenLimit = limit
	f.audits = append(f.audits, audit)
	return info, nil
}

func (f *fakeTokens) DeleteToken(_ context.Context, id int64, audit channel.AuditEntry) error {
	if f.deleteErr != nil {
		return f.deleteErr
	}
	if _, ok := f.infos[id]; !ok {
		return auth.ErrTokenNotFound
	}
	delete(f.infos, id)
	f.audits = append(f.audits, audit)
	return nil
}

// --- helpers ---------------------------------------------------------------

func newTokenFixture(t *testing.T) (*TokenHandler, *fakeTokens, *auth.SessionManager) {
	t.Helper()
	tokens := newFakeTokens()
	handler := &TokenHandler{Tokens: tokens}
	sessions := auth.NewSessionManager(&memSessions{items: map[string]*auth.Session{}}, []byte("k"), time.Hour)
	return handler, tokens, sessions
}

func tokenRouter(t *testing.T, h *TokenHandler, sessions *auth.SessionManager, u *auth.User) (http.Handler, string, string) {
	t.Helper()
	sessionID, sess, err := sessions.NewSession(context.Background(), u)
	require.NoError(t, err)

	mux := http.NewServeMux()
	h.RegisterRoutes(mux)
	router := SessionMiddleware(sessions, lookupFor(u))(CSRFMiddleware("https://gw.example.com")(mux))
	return router, sessionID, sess.CSRFToken
}

func tokenUser(t *testing.T, h *TokenHandler, sessions *auth.SessionManager) (http.Handler, string, string) {
	t.Helper()
	return tokenRouter(t, h, sessions, &auth.User{ID: 2, Name: "user", Role: auth.RoleUser})
}

func tokenAdmin(t *testing.T, h *TokenHandler, sessions *auth.SessionManager) (http.Handler, string, string) {
	t.Helper()
	return tokenRouter(t, h, sessions, &auth.User{ID: 1, Name: "admin", Role: auth.RoleAdmin})
}

func doTokenRequest(t *testing.T, router http.Handler, method, target, body, sessionID, csrf string) *httptest.ResponseRecorder {
	t.Helper()
	var req *http.Request
	if body == "" {
		req = httptest.NewRequest(method, target, nil)
	} else {
		req = httptest.NewRequest(method, target, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
	}
	if sessionID != "" {
		withSession(req, sessionID, csrf)
	}
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	return rec
}

func decodeData(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var body struct {
		Success bool           `json:"success"`
		Data    map[string]any `json:"data"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	require.True(t, body.Success)
	return body.Data
}

// --- tests -----------------------------------------------------------------

func TestTokenList_ReturnsOwnTokensOnly(t *testing.T) {
	h, tokens, sessions := newTokenFixture(t)
	tokens.seed(1, "admin-key")
	mine := tokens.seed(2, "my-key")
	router, sid, csrf := tokenUser(t, h, sessions)

	rec := doTokenRequest(t, router, "GET", "/api/tokens", "", sid, csrf)
	require.Equal(t, http.StatusOK, rec.Code)
	data := decodeData(t, rec)
	assert.EqualValues(t, 1, data["total"])
	items := data["items"].([]any)
	require.Len(t, items, 1)
	item := items[0].(map[string]any)
	assert.EqualValues(t, mine.ID, item["id"])
	assert.EqualValues(t, 2, item["user_id"])
	assert.Equal(t, "my-key", item["name"])
	assert.Nil(t, item["expires_at"])
	assert.NotContains(t, rec.Body.String(), "key_hash")
	assert.NotContains(t, rec.Body.String(), `"key"`)
}

func TestTokenList_AdminCanQueryOtherUser(t *testing.T) {
	h, tokens, sessions := newTokenFixture(t)
	tokens.seed(1, "admin-key")
	tokens.seed(2, "user-key")
	router, sid, csrf := tokenAdmin(t, h, sessions)

	rec := doTokenRequest(t, router, "GET", "/api/tokens?user_id=2", "", sid, csrf)
	require.Equal(t, http.StatusOK, rec.Code)
	data := decodeData(t, rec)
	assert.EqualValues(t, 1, data["total"])
	item := data["items"].([]any)[0].(map[string]any)
	assert.EqualValues(t, 2, item["user_id"])
}

func TestTokenList_UserCannotQueryOtherUser(t *testing.T) {
	h, _, sessions := newTokenFixture(t)
	router, sid, csrf := tokenUser(t, h, sessions)

	rec := doTokenRequest(t, router, "GET", "/api/tokens?user_id=1", "", sid, csrf)
	assert.Equal(t, http.StatusForbidden, rec.Code)
}

func TestTokenList_InvalidUserID(t *testing.T) {
	h, _, sessions := newTokenFixture(t)
	router, sid, csrf := tokenAdmin(t, h, sessions)

	rec := doTokenRequest(t, router, "GET", "/api/tokens?user_id=abc", "", sid, csrf)
	assert.Equal(t, http.StatusBadRequest, rec.Code)
}

func TestTokenCreate_ReturnsPlaintextOnce(t *testing.T) {
	h, tokens, sessions := newTokenFixture(t)
	router, sid, csrf := tokenUser(t, h, sessions)

	expiry := time.Now().Add(24 * time.Hour).UTC().Format(time.RFC3339)
	rec := doTokenRequest(t, router, "POST", "/api/tokens",
		`{"name":"prod-key","expires_at":"`+expiry+`"}`, sid, csrf)
	require.Equal(t, http.StatusCreated, rec.Code)
	data := decodeData(t, rec)

	key, _ := data["key"].(string)
	require.True(t, strings.HasPrefix(key, cryptox.TokenPrefix))
	assert.Equal(t, "prod-key", data["name"])
	assert.Equal(t, expiry, data["expires_at"])
	assert.NotContains(t, rec.Body.String(), "key_hash")

	id := int64(data["id"].(float64))
	assert.Equal(t, cryptox.HashToken(key), tokens.hashes[id], "only the hash may be persisted")
	assert.EqualValues(t, 2, tokens.lastCreate.userID)
	require.Len(t, tokens.audits, 1)
	assert.Equal(t, "token.create", tokens.audits[0].Action)
}

func TestTokenCreate_Validation(t *testing.T) {
	past := time.Now().Add(-time.Hour).UTC().Format(time.RFC3339)
	cases := []struct {
		name string
		body string
	}{
		{"missing name", `{}`},
		{"blank name", `{"name":"   "}`},
		{"long name", `{"name":"` + strings.Repeat("x", 129) + `"}`},
		{"bad expires_at", `{"name":"k","expires_at":"tomorrow"}`},
		{"past expires_at", `{"name":"k","expires_at":"` + past + `"}`},
		{"malformed JSON", `{"name":`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h, _, sessions := newTokenFixture(t)
			router, sid, csrf := tokenUser(t, h, sessions)
			rec := doTokenRequest(t, router, "POST", "/api/tokens", tc.body, sid, csrf)
			assert.Equal(t, http.StatusBadRequest, rec.Code)
		})
	}
}

func TestTokenCreate_AdminForOtherUser(t *testing.T) {
	h, tokens, sessions := newTokenFixture(t)
	router, sid, csrf := tokenAdmin(t, h, sessions)

	rec := doTokenRequest(t, router, "POST", "/api/tokens", `{"name":"k","user_id":2}`, sid, csrf)
	require.Equal(t, http.StatusCreated, rec.Code)
	assert.EqualValues(t, 2, tokens.lastCreate.userID)
}

func TestTokenCreate_UserCannotCreateForOther(t *testing.T) {
	h, _, sessions := newTokenFixture(t)
	router, sid, csrf := tokenUser(t, h, sessions)

	rec := doTokenRequest(t, router, "POST", "/api/tokens", `{"name":"k","user_id":1}`, sid, csrf)
	assert.Equal(t, http.StatusForbidden, rec.Code)
}

func TestTokenCreate_UnknownUser(t *testing.T) {
	h, _, sessions := newTokenFixture(t)
	router, sid, csrf := tokenAdmin(t, h, sessions)

	rec := doTokenRequest(t, router, "POST", "/api/tokens", `{"name":"k","user_id":99}`, sid, csrf)
	assert.Equal(t, http.StatusBadRequest, rec.Code)
}

func TestTokenDelete_OwnerOrAdmin(t *testing.T) {
	h, tokens, sessions := newTokenFixture(t)
	own := tokens.seed(2, "mine")
	other := tokens.seed(1, "admin's")

	userRouter, userSid, userCsrf := tokenUser(t, h, sessions)
	adminRouter, adminSid, adminCsrf := tokenAdmin(t, h, sessions)

	rec := doTokenRequest(t, userRouter, "DELETE", "/api/tokens/"+itoa64(other.ID), "", userSid, userCsrf)
	assert.Equal(t, http.StatusForbidden, rec.Code)

	rec = doTokenRequest(t, userRouter, "DELETE", "/api/tokens/"+itoa64(own.ID), "", userSid, userCsrf)
	require.Equal(t, http.StatusOK, rec.Code)
	assert.NotContains(t, tokens.infos, own.ID)

	rec = doTokenRequest(t, adminRouter, "DELETE", "/api/tokens/"+itoa64(other.ID), "", adminSid, adminCsrf)
	require.Equal(t, http.StatusOK, rec.Code)
	assert.NotContains(t, tokens.infos, other.ID)

	require.Len(t, tokens.audits, 2)
	assert.Equal(t, "token.delete", tokens.audits[0].Action)
}

func TestTokenDelete_NotFoundAndInvalidID(t *testing.T) {
	h, _, sessions := newTokenFixture(t)
	router, sid, csrf := tokenUser(t, h, sessions)

	rec := doTokenRequest(t, router, "DELETE", "/api/tokens/42", "", sid, csrf)
	assert.Equal(t, http.StatusNotFound, rec.Code)

	rec = doTokenRequest(t, router, "DELETE", "/api/tokens/abc", "", sid, csrf)
	assert.Equal(t, http.StatusBadRequest, rec.Code)
}

func TestTokenEndpoints_RequireSession(t *testing.T) {
	h, _, sessions := newTokenFixture(t)
	router, _, _ := tokenUser(t, h, sessions)

	for _, target := range []struct{ method, path string }{
		{"GET", "/api/tokens"},
		{"POST", "/api/tokens"},
		{"DELETE", "/api/tokens/1"},
	} {
		rec := doTokenRequest(t, router, target.method, target.path, `{"name":"k"}`, "", "")
		assert.Equal(t, http.StatusUnauthorized, rec.Code, target.path)
	}
}

func TestTokenWrites_RequireCSRF(t *testing.T) {
	h, _, sessions := newTokenFixture(t)
	router, sid, _ := tokenUser(t, h, sessions)

	rec := doTokenRequest(t, router, "POST", "/api/tokens", `{"name":"k"}`, sid, "")
	assert.Equal(t, http.StatusForbidden, rec.Code)
}
