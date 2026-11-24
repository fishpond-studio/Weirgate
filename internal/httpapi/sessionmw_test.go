package httpapi

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/fishpond-studio/Weirgate/internal/auth"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type userAuthState struct{ role, status int }

// fakeUserLookup stands in for the users table in middleware tests.
type fakeUserLookup struct {
	states map[int64]userAuthState
	err    error
}

func (f *fakeUserLookup) UserAuthState(_ context.Context, id int64) (int, int, error) {
	if f.err != nil {
		return 0, 0, f.err
	}
	st, ok := f.states[id]
	if !ok {
		return 0, 0, auth.ErrUserNotFound
	}
	return st.role, st.status, nil
}

// lookupFor builds a lookup mirroring the given users as active, so existing
// handler tests keep the roles their sessions were created with.
func lookupFor(users ...*auth.User) *fakeUserLookup {
	f := &fakeUserLookup{states: make(map[int64]userAuthState, len(users))}
	for _, u := range users {
		f.states[u.ID] = userAuthState{role: u.Role, status: 1}
	}
	return f
}

func sessionFor(t *testing.T, u *auth.User) (*auth.SessionManager, string) {
	t.Helper()
	sessions := auth.NewSessionManager(&memSessions{items: map[string]*auth.Session{}}, []byte("k"), time.Hour)
	sid, _, err := sessions.NewSession(context.Background(), u)
	require.NoError(t, err)
	return sessions, sid
}

func serveSession(t *testing.T, h http.Handler, sid string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/api/x", nil)
	req.AddCookie(&http.Cookie{Name: sessionCookie, Value: sid})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// A disabled user's existing session must be rejected even though the session
// itself is still valid and sliding-renewed.
func TestSessionMiddleware_DisabledUserRejected(t *testing.T) {
	sessions, sid := sessionFor(t, &auth.User{ID: 1, Name: "admin", Role: auth.RoleAdmin})
	lookup := &fakeUserLookup{states: map[int64]userAuthState{1: {role: auth.RoleAdmin, status: 2}}}
	h := SessionMiddleware(sessions, lookup)(http.HandlerFunc(okHandler))

	rec := serveSession(t, h, sid)
	assert.Equal(t, http.StatusUnauthorized, rec.Code)
}

// A demoted admin's session carries Role=admin, but the live role must win:
// admin routes reject, and the context user reflects the demotion.
func TestSessionMiddleware_DemotedAdminLosesAdminImmediately(t *testing.T) {
	sessions, sid := sessionFor(t, &auth.User{ID: 1, Name: "admin", Role: auth.RoleAdmin})
	lookup := &fakeUserLookup{states: map[int64]userAuthState{1: {role: auth.RoleUser, status: 1}}}

	adminRoute := SessionMiddleware(sessions, lookup)(RequireAdmin(http.HandlerFunc(okHandler)))
	assert.Equal(t, http.StatusForbidden, serveSession(t, adminRoute, sid).Code)

	var liveRole int
	echo := SessionMiddleware(sessions, lookup)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u, _ := UserFrom(r.Context())
		liveRole = u.Role
		w.WriteHeader(http.StatusOK)
	}))
	require.Equal(t, http.StatusOK, serveSession(t, echo, sid).Code)
	assert.Equal(t, auth.RoleUser, liveRole, "context user must carry the live role, not the session snapshot")
}

// Promotion takes effect without re-login, symmetrically.
func TestSessionMiddleware_PromotionTakesEffectImmediately(t *testing.T) {
	sessions, sid := sessionFor(t, &auth.User{ID: 1, Name: "user", Role: auth.RoleUser})
	lookup := &fakeUserLookup{states: map[int64]userAuthState{1: {role: auth.RoleAdmin, status: 1}}}
	h := SessionMiddleware(sessions, lookup)(RequireAdmin(http.HandlerFunc(okHandler)))

	assert.Equal(t, http.StatusOK, serveSession(t, h, sid).Code)
}

func TestSessionMiddleware_DeletedUserRejected(t *testing.T) {
	sessions, sid := sessionFor(t, &auth.User{ID: 1, Role: auth.RoleAdmin})
	lookup := &fakeUserLookup{states: map[int64]userAuthState{}}
	h := SessionMiddleware(sessions, lookup)(http.HandlerFunc(okHandler))

	assert.Equal(t, http.StatusUnauthorized, serveSession(t, h, sid).Code)
}

// A lookup failure must fail closed: no access when authorization cannot be
// established.
func TestSessionMiddleware_LookupErrorFailsClosed(t *testing.T) {
	sessions, sid := sessionFor(t, &auth.User{ID: 1, Role: auth.RoleAdmin})
	lookup := &fakeUserLookup{err: errors.New("db down")}
	h := SessionMiddleware(sessions, lookup)(http.HandlerFunc(okHandler))

	assert.Equal(t, http.StatusInternalServerError, serveSession(t, h, sid).Code)
}

func TestSessionMiddleware_ActiveAdminUnchanged(t *testing.T) {
	sessions, sid := sessionFor(t, &auth.User{ID: 1, Role: auth.RoleAdmin})
	h := SessionMiddleware(sessions, lookupFor(&auth.User{ID: 1, Role: auth.RoleAdmin}))(
		RequireAdmin(http.HandlerFunc(okHandler)))

	assert.Equal(t, http.StatusOK, serveSession(t, h, sid).Code)
}
