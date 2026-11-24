package httpapi

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/fishpond-studio/Weirgate/internal/auth"
	"github.com/fishpond-studio/Weirgate/internal/channel"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// --- fakes -----------------------------------------------------------------

type fakeUsers struct {
	infos     map[int64]*auth.UserInfo
	audits    []channel.AuditEntry
	listErr   error
	roleErr   error
	statusErr error
	lastList  auth.UserFilter
}

func newFakeUsers() *fakeUsers {
	return &fakeUsers{infos: map[int64]*auth.UserInfo{}}
}

func (f *fakeUsers) seed(id int64, name string, role, status int) *auth.UserInfo {
	info := &auth.UserInfo{ID: id, Name: name, Role: role, Status: status, CreatedAt: time.Now()}
	f.infos[id] = info
	return info
}

func (f *fakeUsers) ListUserInfos(_ context.Context, filter auth.UserFilter) ([]auth.UserInfo, int64, error) {
	if f.listErr != nil {
		return nil, 0, f.listErr
	}
	f.lastList = filter
	out := make([]auth.UserInfo, 0)
	for id := int64(1); id <= 100; id++ {
		info, ok := f.infos[id]
		if !ok {
			continue
		}
		if filter.Role != nil && info.Role != *filter.Role {
			continue
		}
		if filter.Status != nil && info.Status != *filter.Status {
			continue
		}
		out = append(out, *info)
	}
	return out, int64(len(out)), nil
}

func (f *fakeUsers) SetUserRoleWithAudit(_ context.Context, id int64, role int, audit channel.AuditEntry) (*auth.UserInfo, error) {
	if f.roleErr != nil {
		return nil, f.roleErr
	}
	info, ok := f.infos[id]
	if !ok {
		return nil, auth.ErrUserNotFound
	}
	info.Role = role
	f.audits = append(f.audits, audit)
	return info, nil
}

func (f *fakeUsers) SetUserStatusWithAudit(_ context.Context, id int64, status int, audit channel.AuditEntry) (*auth.UserInfo, error) {
	if f.statusErr != nil {
		return nil, f.statusErr
	}
	info, ok := f.infos[id]
	if !ok {
		return nil, auth.ErrUserNotFound
	}
	info.Status = status
	f.audits = append(f.audits, audit)
	return info, nil
}

// --- helpers ---------------------------------------------------------------

func newUserFixture(t *testing.T) (*UserHandler, *fakeUsers, *auth.SessionManager) {
	t.Helper()
	users := newFakeUsers()
	handler := &UserHandler{Users: users}
	sessions := auth.NewSessionManager(&memSessions{items: map[string]*auth.Session{}}, []byte("k"), time.Hour)
	return handler, users, sessions
}

func userMgmtRouter(t *testing.T, h *UserHandler, sessions *auth.SessionManager, u *auth.User) (http.Handler, string, string) {
	t.Helper()
	sessionID, sess, err := sessions.NewSession(context.Background(), u)
	require.NoError(t, err)

	mux := http.NewServeMux()
	h.RegisterRoutes(mux)
	router := SessionMiddleware(sessions, lookupFor(u))(CSRFMiddleware("https://gw.example.com")(mux))
	return router, sessionID, sess.CSRFToken
}

func userMgmtAdmin(t *testing.T, h *UserHandler, sessions *auth.SessionManager) (http.Handler, string, string) {
	t.Helper()
	return userMgmtRouter(t, h, sessions, &auth.User{ID: 1, Name: "admin", Role: auth.RoleAdmin})
}

func userMgmtUser(t *testing.T, h *UserHandler, sessions *auth.SessionManager) (http.Handler, string, string) {
	t.Helper()
	return userMgmtRouter(t, h, sessions, &auth.User{ID: 2, Name: "user", Role: auth.RoleUser})
}

// --- tests -----------------------------------------------------------------

func TestUserList_AdminOnly(t *testing.T) {
	h, _, sessions := newUserFixture(t)
	router, sid, csrf := userMgmtUser(t, h, sessions)

	rec := doTokenRequest(t, router, "GET", "/api/users", "", sid, csrf)
	assert.Equal(t, http.StatusForbidden, rec.Code)
}

func TestUserList_FiltersAndPagination(t *testing.T) {
	h, users, sessions := newUserFixture(t)
	users.seed(1, "admin", auth.RoleAdmin, 1)
	users.seed(2, "alice", auth.RoleUser, 1)
	users.seed(3, "bob", auth.RoleUser, 2)
	router, sid, csrf := userMgmtAdmin(t, h, sessions)

	rec := doTokenRequest(t, router, "GET", "/api/users?role=user&status=2&page=2&page_size=10", "", sid, csrf)
	require.Equal(t, http.StatusOK, rec.Code)
	data := decodeData(t, rec)
	assert.EqualValues(t, 1, data["total"])
	assert.EqualValues(t, 2, data["page"])
	assert.EqualValues(t, 10, data["page_size"])
	item := data["items"].([]any)[0].(map[string]any)
	assert.EqualValues(t, 3, item["id"])
	assert.Equal(t, "user", item["role"])
	assert.EqualValues(t, 2, item["status"])
	assert.Nil(t, item["last_login_at"])
	require.NotNil(t, users.lastList.Role)
	assert.Equal(t, auth.RoleUser, *users.lastList.Role)
	require.NotNil(t, users.lastList.Status)
	assert.Equal(t, 2, *users.lastList.Status)
}

func TestUserList_InvalidFilters(t *testing.T) {
	h, _, sessions := newUserFixture(t)
	router, sid, csrf := userMgmtAdmin(t, h, sessions)

	for _, query := range []string{"role=root", "status=3"} {
		rec := doTokenRequest(t, router, "GET", "/api/users?"+query, "", sid, csrf)
		assert.Equal(t, http.StatusBadRequest, rec.Code, query)
	}
}

func TestUserRole_Update(t *testing.T) {
	h, users, sessions := newUserFixture(t)
	users.seed(2, "alice", auth.RoleUser, 1)
	router, sid, csrf := userMgmtAdmin(t, h, sessions)

	rec := doTokenRequest(t, router, "PUT", "/api/users/2/role", `{"role":"admin"}`, sid, csrf)
	require.Equal(t, http.StatusOK, rec.Code)
	data := decodeData(t, rec)
	assert.Equal(t, "admin", data["role"])
	assert.Equal(t, auth.RoleAdmin, users.infos[2].Role)
	require.Len(t, users.audits, 1)
	assert.Equal(t, "user.role", users.audits[0].Action)
}

func TestUserRole_CannotChangeOwnRole(t *testing.T) {
	h, users, sessions := newUserFixture(t)
	users.seed(1, "admin", auth.RoleAdmin, 1)
	router, sid, csrf := userMgmtAdmin(t, h, sessions)

	rec := doTokenRequest(t, router, "PUT", "/api/users/1/role", `{"role":"user"}`, sid, csrf)
	assert.Equal(t, http.StatusForbidden, rec.Code)
	assert.Empty(t, users.audits)
}

func TestUserRole_LastAdminConflict(t *testing.T) {
	h, users, sessions := newUserFixture(t)
	users.seed(3, "other-admin", auth.RoleAdmin, 1)
	users.roleErr = auth.ErrLastAdmin
	router, sid, csrf := userMgmtAdmin(t, h, sessions)

	rec := doTokenRequest(t, router, "PUT", "/api/users/3/role", `{"role":"user"}`, sid, csrf)
	assert.Equal(t, http.StatusConflict, rec.Code)
}

func TestUserRole_ValidationAndNotFound(t *testing.T) {
	h, _, sessions := newUserFixture(t)
	router, sid, csrf := userMgmtAdmin(t, h, sessions)

	cases := []struct {
		name, target, body string
		want               int
	}{
		{"bad role", "/api/users/2/role", `{"role":"root"}`, http.StatusBadRequest},
		{"missing role", "/api/users/2/role", `{}`, http.StatusBadRequest},
		{"malformed JSON", "/api/users/2/role", `{"role":`, http.StatusBadRequest},
		{"invalid id", "/api/users/abc/role", `{"role":"user"}`, http.StatusBadRequest},
		{"unknown user", "/api/users/99/role", `{"role":"user"}`, http.StatusNotFound},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := doTokenRequest(t, router, "PUT", tc.target, tc.body, sid, csrf)
			assert.Equal(t, tc.want, rec.Code)
		})
	}
}

func TestUserStatus_DisableAndEnable(t *testing.T) {
	h, users, sessions := newUserFixture(t)
	users.seed(2, "alice", auth.RoleUser, 1)
	router, sid, csrf := userMgmtAdmin(t, h, sessions)

	rec := doTokenRequest(t, router, "PUT", "/api/users/2/status", `{"status":2}`, sid, csrf)
	require.Equal(t, http.StatusOK, rec.Code)
	assert.EqualValues(t, 2, decodeData(t, rec)["status"])
	assert.Equal(t, 2, users.infos[2].Status)

	rec = doTokenRequest(t, router, "PUT", "/api/users/2/status", `{"status":1}`, sid, csrf)
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, 1, users.infos[2].Status)

	require.Len(t, users.audits, 2)
	assert.Equal(t, "user.status", users.audits[0].Action)
}

func TestUserStatus_LastAdminConflict(t *testing.T) {
	h, users, sessions := newUserFixture(t)
	users.seed(3, "other-admin", auth.RoleAdmin, 1)
	users.statusErr = auth.ErrLastAdmin
	router, sid, csrf := userMgmtAdmin(t, h, sessions)

	rec := doTokenRequest(t, router, "PUT", "/api/users/3/status", `{"status":2}`, sid, csrf)
	assert.Equal(t, http.StatusConflict, rec.Code)
}

func TestUserStatus_ValidationAndNotFound(t *testing.T) {
	h, _, sessions := newUserFixture(t)
	router, sid, csrf := userMgmtAdmin(t, h, sessions)

	cases := []struct {
		name, target, body string
		want               int
	}{
		{"bad status", "/api/users/2/status", `{"status":3}`, http.StatusBadRequest},
		{"missing status", "/api/users/2/status", `{}`, http.StatusBadRequest},
		{"malformed JSON", "/api/users/2/status", `{"status":`, http.StatusBadRequest},
		{"invalid id", "/api/users/abc/status", `{"status":2}`, http.StatusBadRequest},
		{"unknown user", "/api/users/99/status", `{"status":2}`, http.StatusNotFound},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := doTokenRequest(t, router, "PUT", tc.target, tc.body, sid, csrf)
			assert.Equal(t, tc.want, rec.Code)
		})
	}
}

func TestUserEndpoints_RequireSession(t *testing.T) {
	h, _, sessions := newUserFixture(t)
	router, _, _ := userMgmtAdmin(t, h, sessions)

	for _, target := range []struct{ method, path string }{
		{"GET", "/api/users"},
		{"PUT", "/api/users/2/role"},
		{"PUT", "/api/users/2/status"},
	} {
		rec := doTokenRequest(t, router, target.method, target.path, `{"role":"user"}`, "", "")
		assert.Equal(t, http.StatusUnauthorized, rec.Code, target.path)
	}
}

func TestUserWrites_RequireCSRF(t *testing.T) {
	h, _, sessions := newUserFixture(t)
	router, sid, _ := userMgmtAdmin(t, h, sessions)

	rec := doTokenRequest(t, router, "PUT", "/api/users/2/status", `{"status":2}`, sid, "")
	assert.Equal(t, http.StatusForbidden, rec.Code)
}

func TestUserMutations_ForbiddenForNonAdmin(t *testing.T) {
	h, _, sessions := newUserFixture(t)
	router, sid, csrf := userMgmtUser(t, h, sessions)

	rec := doTokenRequest(t, router, "PUT", "/api/users/1/role", `{"role":"user"}`, sid, csrf)
	assert.Equal(t, http.StatusForbidden, rec.Code)
	rec = doTokenRequest(t, router, "PUT", "/api/users/1/status", `{"status":2}`, sid, csrf)
	assert.Equal(t, http.StatusForbidden, rec.Code)
}
