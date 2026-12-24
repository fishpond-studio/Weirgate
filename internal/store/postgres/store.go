package postgres

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/fishpond-studio/Weirgate/internal/auth"
)

// ErrNotFound is returned when a row does not exist.
var ErrNotFound = errors.New("not found")

// Store provides data access primitives. It contains no business logic.
type Store struct {
	db *sql.DB
}

// NewStore wraps a database handle.
func NewStore(db *sql.DB) *Store { return &Store{db: db} }

// DB exposes the underlying handle for migrations and health checks.
func (s *Store) DB() *sql.DB { return s.db }

// FindTokenByHash implements auth.TokenStore.
func (s *Store) FindTokenByHash(ctx context.Context, hash string) (*auth.TokenRecord, error) {
	const q = `
SELECT t.id, t.user_id, t.expires_at, t.daily_token_limit,
       u.id, u.name, COALESCE(u.email, ''), u.role
FROM tokens t
JOIN users u ON u.id = t.user_id
WHERE t.key_hash = $1 AND t.status = 1 AND u.status = 1
LIMIT 1`

	var rec auth.TokenRecord
	var expires sql.NullTime
	var email string

	err := s.db.QueryRowContext(ctx, q, hash).Scan(
		&rec.TokenID, &rec.UserID, &expires, &rec.DailyTokenLimit,
		&rec.User.ID, &rec.User.Name, &email, &rec.User.Role,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("query token: %w", err)
	}

	if expires.Valid {
		t := expires.Time
		rec.ExpiresAt = &t
	}
	rec.User.Email = email
	return &rec, nil
}

// UpsertOIDCUser creates or updates the user for an OIDC identity.
// The second return value reports whether the user was newly created.
func (s *Store) UpsertOIDCUser(ctx context.Context, id auth.OIDCIdentity) (*auth.User, bool, error) {
	const q = `
INSERT INTO users (oidc_issuer, oidc_subject, email, name, last_login_at)
VALUES ($1, $2, NULLIF($3, ''), $4, now())
ON CONFLICT (oidc_issuer, oidc_subject) DO UPDATE SET
  email         = COALESCE(EXCLUDED.email, users.email),
  name          = EXCLUDED.name,
  last_login_at = now()
RETURNING id, name, COALESCE(email, ''), role, (xmax = 0) AS created`

	var u auth.User
	err := s.db.QueryRowContext(ctx, q,
		id.Issuer, id.Subject, id.Email, id.Name,
	).Scan(&u.ID, &u.Name, &u.Email, &u.Role, new(bool))
	if err != nil {
		return nil, false, fmt.Errorf("upsert user: %w", err)
	}

	// Determine created separately: xmax = 0 only holds for a plain insert,
	// which is unreliable under concurrent upserts. Query by identity instead.
	var created bool
	err = s.db.QueryRowContext(ctx, `
		SELECT (created_at = last_login_at) FROM users
		WHERE oidc_issuer = $1 AND oidc_subject = $2`, id.Issuer, id.Subject).Scan(&created)
	if err != nil {
		return nil, false, fmt.Errorf("check user creation: %w", err)
	}
	return &u, created, nil
}

// GetUser returns a user by id.
func (s *Store) GetUser(ctx context.Context, id int64) (*auth.User, error) {
	var u auth.User
	err := s.db.QueryRowContext(ctx,
		`SELECT id, name, COALESCE(email, ''), role FROM users WHERE id = $1`, id,
	).Scan(&u.ID, &u.Name, &u.Email, &u.Role)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("get user: %w", err)
	}
	return &u, nil
}

// ListUsers returns all users ordered by id.
func (s *Store) ListUsers(ctx context.Context) ([]auth.User, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, name, COALESCE(email, ''), role FROM users ORDER BY id`)
	if err != nil {
		return nil, fmt.Errorf("list users: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []auth.User
	for rows.Next() {
		var u auth.User
		if err := rows.Scan(&u.ID, &u.Name, &u.Email, &u.Role); err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

// SetUserRole updates a user's role.
func (s *Store) SetUserRole(ctx context.Context, id int64, role int) error {
	_, err := s.db.ExecContext(ctx, `UPDATE users SET role = $2 WHERE id = $1`, id, role)
	if err != nil {
		return fmt.Errorf("set user role: %w", err)
	}
	return nil
}

// SetUserStatus enables (1) or disables (2) a user.
func (s *Store) SetUserStatus(ctx context.Context, id int64, status int) error {
	_, err := s.db.ExecContext(ctx, `UPDATE users SET status = $2 WHERE id = $1`, id, status)
	if err != nil {
		return fmt.Errorf("set user status: %w", err)
	}
	return nil
}

// CountAdmins returns the number of active admin users.
func (s *Store) CountAdmins(ctx context.Context) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx,
		`SELECT count(*) FROM users WHERE role = 1 AND status = 1`).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("count admins: %w", err)
	}
	return n, nil
}

// CreateToken inserts a hashed token and returns its id.
func (s *Store) CreateToken(ctx context.Context, userID int64, hash, name string, expiresAt *time.Time) (int64, error) {
	var id int64
	err := s.db.QueryRowContext(ctx, `
		INSERT INTO tokens (user_id, key_hash, name, expires_at)
		VALUES ($1, $2, $3, $4) RETURNING id`,
		userID, hash, nullString(name), expiresAt,
	).Scan(&id)
	if err != nil {
		return 0, fmt.Errorf("create token: %w", err)
	}
	return id, nil
}

// ListModels returns the enabled public model names.
func (s *Store) ListModels(ctx context.Context) ([]string, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT DISTINCT model FROM abilities WHERE enabled = true ORDER BY model`)
	if err != nil {
		return nil, fmt.Errorf("list models: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []string
	for rows.Next() {
		var m string
		if err := rows.Scan(&m); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// LoadSettings returns every settings row as raw JSON.
func (s *Store) LoadSettings(ctx context.Context) (map[string]json.RawMessage, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT key, value FROM settings`)
	if err != nil {
		return nil, fmt.Errorf("query settings: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := make(map[string]json.RawMessage)
	for rows.Next() {
		var k string
		var v json.RawMessage
		if err := rows.Scan(&k, &v); err != nil {
			return nil, err
		}
		out[k] = v
	}
	return out, rows.Err()
}

// Ping reports PostgreSQL availability.
func (s *Store) Ping(ctx context.Context) error { return s.db.PingContext(ctx) }

func nullString(s string) any {
	if s == "" {
		return nil
	}
	return s
}
