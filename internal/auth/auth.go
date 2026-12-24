// Package auth implements identity: API token lookup, OIDC login, and
// browser sessions.
package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"github.com/fishpond-studio/Weirgate/internal/cryptox"
)

// Role values stored in users.role.
const (
	RoleUser  = 0
	RoleAdmin = 1
)

// Sentinel errors returned to callers so handlers can map them to status codes.
var (
	ErrInvalidToken = errors.New("invalid token")
	ErrTokenExpired = errors.New("token expired")
	ErrUserDisabled = errors.New("user disabled")
	ErrNoSession    = errors.New("no session")
)

// User is the authenticated principal.
type User struct {
	ID    int64
	Name  string
	Email string
	Role  int
}

// OIDCIdentity is the subset of an ID Token Weirgate stores.
//
// It lives here rather than in the HTTP layer so the store can depend on the
// identity concept without importing the API package.
type OIDCIdentity struct {
	Issuer        string
	Subject       string
	Email         string
	EmailVerified bool
	Name          string
}

// IsAdmin reports whether the user may manage system-wide resources.
func (u *User) IsAdmin() bool { return u.Role == RoleAdmin }

// TokenRecord is what token lookup returns.
type TokenRecord struct {
	TokenID   int64
	UserID    int64
	ExpiresAt *time.Time
	User      User
	// DailyTokenLimit is the token's per-UTC-day token ceiling; 0 is
	// unlimited. It is read on the hot path by the quota gate.
	DailyTokenLimit int64
}

// TokenStore looks up token rows by hash.
type TokenStore interface {
	FindTokenByHash(ctx context.Context, hash string) (*TokenRecord, error)
}

// Authenticator validates Bearer tokens.
type Authenticator struct {
	store TokenStore
	now   func() time.Time
}

// NewAuthenticator builds an Authenticator.
func NewAuthenticator(store TokenStore) *Authenticator {
	return &Authenticator{store: store, now: time.Now}
}

// Authenticate resolves a plaintext "sk-..." token to a token record.
//
// The token is hashed before lookup so the plaintext never reaches the store.
func (a *Authenticator) Authenticate(ctx context.Context, plain string) (*TokenRecord, error) {
	if plain == "" {
		return nil, ErrInvalidToken
	}

	rec, err := a.store.FindTokenByHash(ctx, cryptox.HashToken(plain))
	if err != nil {
		return nil, fmt.Errorf("lookup token: %w", err)
	}
	if rec == nil {
		return nil, ErrInvalidToken
	}
	if rec.ExpiresAt != nil && !rec.ExpiresAt.After(a.now()) {
		return nil, ErrTokenExpired
	}
	if rec.User.Role != RoleUser && rec.User.Role != RoleAdmin {
		return nil, ErrInvalidToken
	}
	return rec, nil
}

// Session is a browser session stored in Redis.
type Session struct {
	UserID    int64
	Role      int
	Name      string
	Email     string
	CSRFToken string
	CreatedAt time.Time
	LastSeen  time.Time
}

// SessionStore persists sessions keyed by a hashed session ID.
type SessionStore interface {
	Get(ctx context.Context, key string) (*Session, error)
	Put(ctx context.Context, key string, s *Session, ttl time.Duration) error
	Delete(ctx context.Context, key string) error
}

// SessionManager issues and reads browser sessions.
type SessionManager struct {
	store  SessionStore
	secret []byte
	ttl    time.Duration
	now    func() time.Time
}

// NewSessionManager builds a SessionManager.
func NewSessionManager(store SessionStore, secret []byte, ttl time.Duration) *SessionManager {
	return &SessionManager{store: store, secret: secret, ttl: ttl, now: time.Now}
}

// TTL is the session lifetime.
func (m *SessionManager) TTL() time.Duration { return m.ttl }

// NewSession creates a fresh session ID and CSRF token, persists the session,
// and returns the raw session ID for the cookie.
//
// The Redis key is an HMAC of the ID so a Redis dump cannot be replayed as
// cookies.
func (m *SessionManager) NewSession(ctx context.Context, u *User) (sessionID string, s *Session, err error) {
	sessionID, err = randomHex(32)
	if err != nil {
		return "", nil, err
	}
	csrf, err := randomHex(32)
	if err != nil {
		return "", nil, err
	}

	now := m.now()
	s = &Session{
		UserID:    u.ID,
		Role:      u.Role,
		Name:      u.Name,
		Email:     u.Email,
		CSRFToken: csrf,
		CreatedAt: now,
		LastSeen:  now,
	}
	if err := m.store.Put(ctx, m.key(sessionID), s, m.ttl); err != nil {
		return "", nil, fmt.Errorf("store session: %w", err)
	}
	return sessionID, s, nil
}

// Get loads a session by raw ID and refreshes its TTL.
func (m *SessionManager) Get(ctx context.Context, sessionID string) (*Session, error) {
	if sessionID == "" {
		return nil, ErrNoSession
	}
	s, err := m.store.Get(ctx, m.key(sessionID))
	if err != nil {
		return nil, err
	}
	if s == nil {
		return nil, ErrNoSession
	}

	s.LastSeen = m.now()
	_ = m.store.Put(ctx, m.key(sessionID), s, m.ttl)
	return s, nil
}

// Logout deletes a session.
func (m *SessionManager) Logout(ctx context.Context, sessionID string) error {
	if sessionID == "" {
		return nil
	}
	return m.store.Delete(ctx, m.key(sessionID))
}

func (m *SessionManager) key(sessionID string) string {
	h := sha256.New()
	h.Write(m.secret)
	h.Write([]byte(sessionID))
	return "sess:" + hex.EncodeToString(h.Sum(nil))
}

func randomHex(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}
