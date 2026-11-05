package auth

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/fishpond-studio/Weirgate/internal/cryptox"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeTokenStore struct {
	records map[string]*TokenRecord
	err     error
}

func (f *fakeTokenStore) FindTokenByHash(_ context.Context, hash string) (*TokenRecord, error) {
	if f.err != nil {
		return nil, f.err
	}
	return f.records[hash], nil
}

type fakeSessionStore struct {
	mu    sync.Mutex
	items map[string]*Session
}

func newFakeSessionStore() *fakeSessionStore {
	return &fakeSessionStore{items: make(map[string]*Session)}
}

func (f *fakeSessionStore) Get(_ context.Context, key string) (*Session, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.items[key], nil
}

func (f *fakeSessionStore) Put(_ context.Context, key string, s *Session, _ time.Duration) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.items[key] = s
	return nil
}

func (f *fakeSessionStore) Delete(_ context.Context, key string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.items, key)
	return nil
}

func TestAuthenticate_Valid(t *testing.T) {
	expiry := time.Now().Add(time.Hour)
	rec := &TokenRecord{TokenID: 1, UserID: 1, ExpiresAt: &expiry, User: User{ID: 1, Role: RoleAdmin}}
	store := &fakeTokenStore{records: map[string]*TokenRecord{
		hashOf("sk-plain"): rec,
	}}
	a := NewAuthenticator(store)

	got, err := a.Authenticate(context.Background(), "sk-plain")
	require.NoError(t, err)
	assert.Equal(t, int64(1), got.UserID)
	assert.True(t, got.User.IsAdmin())
}

func TestAuthenticate_MissingToken(t *testing.T) {
	a := NewAuthenticator(&fakeTokenStore{})
	_, err := a.Authenticate(context.Background(), "")
	require.ErrorIs(t, err, ErrInvalidToken)
}

func TestAuthenticate_NotFound(t *testing.T) {
	a := NewAuthenticator(&fakeTokenStore{records: map[string]*TokenRecord{}})
	_, err := a.Authenticate(context.Background(), "sk-unknown")
	require.ErrorIs(t, err, ErrInvalidToken)
}

func TestAuthenticate_Expired(t *testing.T) {
	expiry := time.Now().Add(-time.Minute)
	store := &fakeTokenStore{}
	store.records = map[string]*TokenRecord{
		hashOf("sk-expired"): {TokenID: 1, UserID: 1, ExpiresAt: &expiry, User: User{ID: 1}},
	}
	a := NewAuthenticator(store)

	_, err := a.Authenticate(context.Background(), "sk-expired")
	require.ErrorIs(t, err, ErrTokenExpired)
}

func TestAuthenticate_StoreError(t *testing.T) {
	a := NewAuthenticator(&fakeTokenStore{err: errors.New("db down")})
	_, err := a.Authenticate(context.Background(), "sk-x")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "lookup token")
}

func TestSessionManager_RoundTrip(t *testing.T) {
	store := newFakeSessionStore()
	m := NewSessionManager(store, []byte("secret"), time.Hour)

	id, s, err := m.NewSession(context.Background(), &User{ID: 7, Name: "alice", Role: RoleAdmin})
	require.NoError(t, err)
	assert.NotEmpty(t, id)
	assert.NotEmpty(t, s.CSRFToken)

	got, err := m.Get(context.Background(), id)
	require.NoError(t, err)
	assert.Equal(t, int64(7), got.UserID)
	assert.Equal(t, RoleAdmin, got.Role)

	require.NoError(t, m.Logout(context.Background(), id))
	_, err = m.Get(context.Background(), id)
	require.ErrorIs(t, err, ErrNoSession)
}

func TestSessionManager_UnknownSession(t *testing.T) {
	m := NewSessionManager(newFakeSessionStore(), []byte("secret"), time.Hour)

	_, err := m.Get(context.Background(), "unknown")
	require.ErrorIs(t, err, ErrNoSession)

	_, err = m.Get(context.Background(), "")
	require.ErrorIs(t, err, ErrNoSession)
}

func TestSessionManager_KeysAreNotRawIDs(t *testing.T) {
	store := newFakeSessionStore()
	m := NewSessionManager(store, []byte("secret"), time.Hour)

	id, _, err := m.NewSession(context.Background(), &User{ID: 1})
	require.NoError(t, err)

	for key := range store.items {
		assert.NotContains(t, key, id, "redis key must be an HMAC of the session id")
	}
}

func TestSessionManager_UniqueIDs(t *testing.T) {
	m := NewSessionManager(newFakeSessionStore(), []byte("secret"), time.Hour)

	id1, _, err := m.NewSession(context.Background(), &User{ID: 1})
	require.NoError(t, err)
	id2, _, err := m.NewSession(context.Background(), &User{ID: 1})
	require.NoError(t, err)
	assert.NotEqual(t, id1, id2)
}

func TestUserIsAdmin(t *testing.T) {
	assert.True(t, (&User{Role: RoleAdmin}).IsAdmin())
	assert.False(t, (&User{Role: RoleUser}).IsAdmin())
}

func hashOf(plain string) string {
	return cryptox.HashToken(plain)
}
