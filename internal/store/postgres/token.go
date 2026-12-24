package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/fishpond-studio/Weirgate/internal/auth"
	"github.com/fishpond-studio/Weirgate/internal/channel"
)

const tokenSelect = `
SELECT id, user_id, COALESCE(name, ''), status, expires_at, created_at, daily_token_limit
FROM tokens`

// ListTokens returns every token owned by userID, newest first.
func (s *Store) ListTokens(ctx context.Context, userID int64) ([]auth.TokenInfo, error) {
	rows, err := s.db.QueryContext(ctx, tokenSelect+` WHERE user_id = $1 ORDER BY id DESC`, userID)
	if err != nil {
		return nil, fmt.Errorf("list tokens: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := make([]auth.TokenInfo, 0)
	for rows.Next() {
		info, err := scanToken(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *info)
	}
	return out, rows.Err()
}

// GetToken loads one token's management view.
func (s *Store) GetToken(ctx context.Context, id int64) (*auth.TokenInfo, error) {
	info, err := scanToken(s.db.QueryRowContext(ctx, tokenSelect+` WHERE id = $1`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, auth.ErrTokenNotFound
	}
	return info, err
}

// CreateTokenWithAudit inserts a hashed token and its audit row in one
// transaction. The target user must exist and be active.
func (s *Store) CreateTokenWithAudit(ctx context.Context, userID int64, hash, name string, expiresAt *time.Time, dailyTokenLimit int64, audit channel.AuditEntry) (int64, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("begin create token: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var active bool
	err = tx.QueryRowContext(ctx, `SELECT true FROM users WHERE id = $1 AND status = 1`, userID).Scan(&active)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, auth.ErrUserNotFound
	}
	if err != nil {
		return 0, fmt.Errorf("check token user: %w", err)
	}

	var id int64
	err = tx.QueryRowContext(ctx, `
INSERT INTO tokens (user_id, key_hash, name, expires_at, daily_token_limit)
VALUES ($1, $2, $3, $4, $5) RETURNING id`,
		userID, hash, nullString(name), expiresAt, dailyTokenLimit,
	).Scan(&id)
	if err != nil {
		return 0, fmt.Errorf("create token: %w", err)
	}

	audit.ObjectType = "token"
	audit.ObjectID = fmt.Sprint(id)
	audit.After = tokenAuditView(userID, name, expiresAt, dailyTokenLimit)
	if err := insertAudit(ctx, tx, audit); err != nil {
		return 0, err
	}

	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("commit create token: %w", err)
	}
	return id, nil
}

// DeleteToken physically removes a token and writes its audit row in one
// transaction.
func (s *Store) DeleteToken(ctx context.Context, id int64, audit channel.AuditEntry) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin delete token: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	info, err := scanToken(tx.QueryRowContext(ctx, tokenSelect+` WHERE id = $1 FOR UPDATE`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return auth.ErrTokenNotFound
	}
	if err != nil {
		return err
	}

	if _, err := tx.ExecContext(ctx, `DELETE FROM tokens WHERE id = $1`, id); err != nil {
		return fmt.Errorf("delete token: %w", err)
	}

	audit.ObjectType = "token"
	audit.ObjectID = fmt.Sprint(id)
	audit.Before = tokenAuditView(info.UserID, info.Name, info.ExpiresAt, info.DailyTokenLimit)
	if err := insertAudit(ctx, tx, audit); err != nil {
		return err
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit delete token: %w", err)
	}
	return nil
}

func scanToken(row scanner) (*auth.TokenInfo, error) {
	var info auth.TokenInfo
	var expires sql.NullTime
	err := row.Scan(&info.ID, &info.UserID, &info.Name, &info.Status, &expires, &info.CreatedAt, &info.DailyTokenLimit)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		return nil, fmt.Errorf("scan token: %w", err)
	}
	if expires.Valid {
		t := expires.Time
		info.ExpiresAt = &t
	}
	return &info, nil
}

// tokenAuditView is the redacted shape stored in audit_logs: never the key
// or its hash.
func tokenAuditView(userID int64, name string, expiresAt *time.Time, dailyTokenLimit int64) map[string]any {
	v := map[string]any{
		"user_id":           userID,
		"name":              name,
		"expires_at":        nil,
		"daily_token_limit": dailyTokenLimit,
	}
	if expiresAt != nil {
		v["expires_at"] = expiresAt.UTC().Format(time.RFC3339)
	}
	return v
}

// UpdateTokenDailyLimit sets a token's per-day token ceiling and records the
// change in the audit log. A limit of 0 means unlimited.
func (s *Store) UpdateTokenDailyLimit(ctx context.Context, id int64, limit int64, audit channel.AuditEntry) (*auth.TokenInfo, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("begin update token limit: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	before, err := scanToken(tx.QueryRowContext(ctx, tokenSelect+` WHERE id = $1 FOR UPDATE`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, auth.ErrTokenNotFound
	}
	if err != nil {
		return nil, err
	}

	if _, err := tx.ExecContext(ctx,
		`UPDATE tokens SET daily_token_limit = $2 WHERE id = $1`, id, limit); err != nil {
		return nil, fmt.Errorf("update token limit: %w", err)
	}

	audit.ObjectType = "token"
	audit.ObjectID = fmt.Sprint(id)
	audit.Before = tokenAuditView(before.UserID, before.Name, before.ExpiresAt, before.DailyTokenLimit)
	audit.After = tokenAuditView(before.UserID, before.Name, before.ExpiresAt, limit)
	if err := insertAudit(ctx, tx, audit); err != nil {
		return nil, err
	}

	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit update token limit: %w", err)
	}
	before.DailyTokenLimit = limit
	return before, nil
}
