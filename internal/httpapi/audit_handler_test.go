package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/fishpond-studio/Weirgate/internal/auth"
	"github.com/fishpond-studio/Weirgate/internal/channel"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// --- fakes -----------------------------------------------------------------

type fakeAudit struct {
	infos    []channel.AuditLogInfo
	listErr  error
	lastList channel.AuditFilter
}

func (f *fakeAudit) ListAuditLogs(_ context.Context, filter channel.AuditFilter) ([]channel.AuditLogInfo, int64, error) {
	f.lastList = filter
	if f.listErr != nil {
		return nil, 0, f.listErr
	}
	return f.infos, int64(len(f.infos)), nil
}

// --- helpers ---------------------------------------------------------------

func newAuditFixture(t *testing.T) (*AuditHandler, *fakeAudit, *auth.SessionManager) {
	t.Helper()
	audit := &fakeAudit{}
	handler := &AuditHandler{Audit: audit}
	sessions := auth.NewSessionManager(&memSessions{items: map[string]*auth.Session{}}, []byte("k"), time.Hour)
	return handler, audit, sessions
}

func auditRouter(t *testing.T, h *AuditHandler, sessions *auth.SessionManager, u *auth.User) (http.Handler, string, string) {
	t.Helper()
	sessionID, sess, err := sessions.NewSession(context.Background(), u)
	require.NoError(t, err)

	mux := http.NewServeMux()
	h.RegisterRoutes(mux)
	router := SessionMiddleware(sessions, lookupFor(u))(CSRFMiddleware("https://gw.example.com")(mux))
	return router, sessionID, sess.CSRFToken
}

func auditAdmin(t *testing.T, h *AuditHandler, sessions *auth.SessionManager) (http.Handler, string, string) {
	t.Helper()
	return auditRouter(t, h, sessions, &auth.User{ID: 1, Name: "admin", Role: auth.RoleAdmin})
}

// --- tests -----------------------------------------------------------------

func TestAuditList_AdminOnly(t *testing.T) {
	h, _, sessions := newAuditFixture(t)
	router, sid, csrf := auditRouter(t, h, sessions, &auth.User{ID: 2, Name: "user", Role: auth.RoleUser})

	rec := doTokenRequest(t, router, "GET", "/api/audit-logs", "", sid, csrf)
	assert.Equal(t, http.StatusForbidden, rec.Code)
}

func TestAuditList_ReturnsRedactedRecords(t *testing.T) {
	h, audit, sessions := newAuditFixture(t)
	actor := int64(1)
	audit.infos = []channel.AuditLogInfo{{
		ID: 7, ActorUserID: &actor, Action: "channel.update",
		ObjectType: "channel", ObjectID: "3",
		Before:    json.RawMessage(`{"name":"old"}`),
		After:     json.RawMessage(`{"name":"new"}`),
		IP:        "127.0.0.1",
		CreatedAt: time.Date(2026, 11, 1, 10, 0, 0, 0, time.UTC),
	}}
	router, sid, csrf := auditAdmin(t, h, sessions)

	rec := doTokenRequest(t, router, "GET", "/api/audit-logs", "", sid, csrf)
	require.Equal(t, http.StatusOK, rec.Code)
	data := decodeData(t, rec)
	assert.EqualValues(t, 1, data["total"])
	assert.EqualValues(t, 1, data["page"])
	assert.EqualValues(t, 50, data["page_size"])
	item := data["items"].([]any)[0].(map[string]any)
	assert.EqualValues(t, 7, item["id"])
	assert.EqualValues(t, 1, item["actor_user_id"])
	assert.Equal(t, "channel.update", item["action"])
	assert.Equal(t, "channel", item["object_type"])
	assert.Equal(t, "3", item["object_id"])
	assert.Equal(t, map[string]any{"name": "old"}, item["before"])
	assert.Equal(t, map[string]any{"name": "new"}, item["after"])
	assert.Equal(t, "127.0.0.1", item["ip"])
	assert.Equal(t, "2026-11-01T10:00:00Z", item["created_at"])
	assert.NotContains(t, rec.Body.String(), "api_key")
}

func TestAuditList_NullableFields(t *testing.T) {
	h, audit, sessions := newAuditFixture(t)
	audit.infos = []channel.AuditLogInfo{{
		ID: 1, Action: "setting.update", ObjectType: "setting", ObjectID: "relay.max_retries",
		After: json.RawMessage(`{"value":3}`), CreatedAt: time.Now(),
	}}
	router, sid, csrf := auditAdmin(t, h, sessions)

	rec := doTokenRequest(t, router, "GET", "/api/audit-logs", "", sid, csrf)
	require.Equal(t, http.StatusOK, rec.Code)
	item := decodeData(t, rec)["items"].([]any)[0].(map[string]any)
	assert.Nil(t, item["actor_user_id"])
	assert.Nil(t, item["before"])
	assert.Equal(t, "", item["ip"])
}

func TestAuditList_FiltersPassedThrough(t *testing.T) {
	h, audit, sessions := newAuditFixture(t)
	router, sid, csrf := auditAdmin(t, h, sessions)

	rec := doTokenRequest(t, router, "GET",
		"/api/audit-logs?actor_user_id=2&object_type=channel&object_id=3"+
			"&start=2026-11-01T00:00:00Z&end=2026-11-02T00:00:00Z&page=2&page_size=10",
		"", sid, csrf)
	require.Equal(t, http.StatusOK, rec.Code)

	f := audit.lastList
	require.NotNil(t, f.ActorUserID)
	assert.EqualValues(t, 2, *f.ActorUserID)
	assert.Equal(t, "channel", f.ObjectType)
	assert.Equal(t, "3", f.ObjectID)
	require.NotNil(t, f.Start)
	require.NotNil(t, f.End)
	assert.Equal(t, time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC), f.Start.UTC())
	assert.Equal(t, time.Date(2026, 11, 2, 0, 0, 0, 0, time.UTC), f.End.UTC())
	assert.Equal(t, 2, f.Page)
	assert.Equal(t, 10, f.Size)

	data := decodeData(t, rec)
	assert.EqualValues(t, 2, data["page"])
	assert.EqualValues(t, 10, data["page_size"])
}

func TestAuditList_InvalidFilters(t *testing.T) {
	cases := []struct {
		name  string
		query string
	}{
		{"actor not a number", "?actor_user_id=abc"},
		{"actor zero", "?actor_user_id=0"},
		{"bad start", "?start=yesterday"},
		{"bad end", "?end=tomorrow"},
		{"end before start", "?start=2026-11-02T00:00:00Z&end=2026-11-01T00:00:00Z"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h, _, sessions := newAuditFixture(t)
			router, sid, csrf := auditAdmin(t, h, sessions)
			rec := doTokenRequest(t, router, "GET", "/api/audit-logs"+tc.query, "", sid, csrf)
			assert.Equal(t, http.StatusBadRequest, rec.Code)
		})
	}
}

func TestAuditList_StoreError(t *testing.T) {
	h, audit, sessions := newAuditFixture(t)
	audit.listErr = errors.New("db down")
	router, sid, csrf := auditAdmin(t, h, sessions)

	rec := doTokenRequest(t, router, "GET", "/api/audit-logs", "", sid, csrf)
	assert.Equal(t, http.StatusInternalServerError, rec.Code)
}

func TestAuditList_RequireSession(t *testing.T) {
	h, _, sessions := newAuditFixture(t)
	router, _, _ := auditAdmin(t, h, sessions)

	rec := doTokenRequest(t, router, "GET", "/api/audit-logs", "", "", "")
	assert.Equal(t, http.StatusUnauthorized, rec.Code)
}
