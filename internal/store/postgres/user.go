package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/fishpond-studio/Weirgate/internal/auth"
	"github.com/fishpond-studio/Weirgate/internal/channel"
)

const userSelect = `
SELECT id, name, COALESCE(email, ''), role, status, created_at, last_login_at
FROM users`

// UserAuthState returns the live role and status of a user for per-request
// session revalidation. Primary-key lookup; the management plane is low-QPS.
func (s *Store) UserAuthState(ctx context.Context, id int64) (int, int, error) {
	var role, status int
	err := s.db.QueryRowContext(ctx, `SELECT role, status FROM users WHERE id = $1`, id).Scan(&role, &status)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, 0, auth.ErrUserNotFound
	}
	if err != nil {
		return 0, 0, fmt.Errorf("user auth state: %w", err)
	}
	return role, status, nil
}

// ListUserInfos returns a filtered, paginated user listing ordered by id.
func (s *Store) ListUserInfos(ctx context.Context, f auth.UserFilter) ([]auth.UserInfo, int64, error) {
	where := " WHERE true"
	args := []any{}
	if f.Role != nil {
		args = append(args, *f.Role)
		where += fmt.Sprintf(" AND role = $%d", len(args))
	}
	if f.Status != nil {
		args = append(args, *f.Status)
		where += fmt.Sprintf(" AND status = $%d", len(args))
	}

	var total int64
	if err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM users`+where, args...).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("count users: %w", err)
	}

	pageSQL := userSelect + where + fmt.Sprintf(" ORDER BY id LIMIT $%d OFFSET $%d", len(args)+1, len(args)+2)
	args = append(args, f.Limit(), f.Offset())
	rows, err := s.db.QueryContext(ctx, pageSQL, args...)
	if err != nil {
		return nil, 0, fmt.Errorf("list users: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := make([]auth.UserInfo, 0)
	for rows.Next() {
		info, err := scanUserInfo(rows)
		if err != nil {
			return nil, 0, err
		}
		out = append(out, *info)
	}
	return out, total, rows.Err()
}

// SetUserRoleWithAudit changes a user's role and writes the audit row in one
// transaction. Demoting the last active admin is rejected.
func (s *Store) SetUserRoleWithAudit(ctx context.Context, id int64, role int, audit channel.AuditEntry) (*auth.UserInfo, error) {
	return s.mutateUser(ctx, id, audit, func(tx *sql.Tx, info *auth.UserInfo) error {
		if info.Role == auth.RoleAdmin && info.Status == 1 && role != auth.RoleAdmin {
			if err := guardLastAdmin(ctx, tx); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `UPDATE users SET role = $2 WHERE id = $1`, id, role); err != nil {
			return fmt.Errorf("set user role: %w", err)
		}
		info.Role = role
		return nil
	})
}

// SetUserStatusWithAudit enables or disables a user and writes the audit row
// in one transaction. Disabling the last active admin is rejected. Disabling
// invalidates the user's tokens immediately: FindTokenByHash checks
// users.status on every request.
func (s *Store) SetUserStatusWithAudit(ctx context.Context, id int64, status int, audit channel.AuditEntry) (*auth.UserInfo, error) {
	return s.mutateUser(ctx, id, audit, func(tx *sql.Tx, info *auth.UserInfo) error {
		if info.Role == auth.RoleAdmin && info.Status == 1 && status != 1 {
			if err := guardLastAdmin(ctx, tx); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `UPDATE users SET status = $2 WHERE id = $1`, id, status); err != nil {
			return fmt.Errorf("set user status: %w", err)
		}
		info.Status = status
		return nil
	})
}

// mutateUser retries the whole transaction on a PostgreSQL deadlock. The
// target row is locked before guardLastAdmin locks the admin set, so two
// concurrent mutations of different admins can acquire those locks in opposite
// orders; PostgreSQL aborts one victim (40P01) and the retry then serializes
// behind the winner. The guard re-runs on fresh state, so the last-admin
// invariant still holds.
func (s *Store) mutateUser(ctx context.Context, id int64, audit channel.AuditEntry, apply func(*sql.Tx, *auth.UserInfo) error) (*auth.UserInfo, error) {
	var info *auth.UserInfo
	err := retryOnDeadlock(ctx, func() error {
		var err error
		info, err = s.mutateUserOnce(ctx, id, audit, apply)
		return err
	})
	return info, err
}

func (s *Store) mutateUserOnce(ctx context.Context, id int64, audit channel.AuditEntry, apply func(*sql.Tx, *auth.UserInfo) error) (*auth.UserInfo, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("begin user update: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	info, err := scanUserInfo(tx.QueryRowContext(ctx, userSelect+` WHERE id = $1 FOR UPDATE`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, auth.ErrUserNotFound
	}
	if err != nil {
		return nil, err
	}

	before := userAuditView(info)
	if err := apply(tx, info); err != nil {
		return nil, err
	}

	audit.ObjectType = "user"
	audit.ObjectID = fmt.Sprint(id)
	audit.Before = before
	audit.After = userAuditView(info)
	if err := insertAudit(ctx, tx, audit); err != nil {
		return nil, err
	}

	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit user update: %w", err)
	}
	return info, nil
}

// pgDeadlockDetected is PostgreSQL SQLSTATE 40P01 (deadlock_detected). pgx v5
// surfaces server errors as *pgconn.PgError with the code as a string.
const pgDeadlockDetected = "40P01"

// deadlockRetries bounds retries after the deadlock victim is aborted; the
// winning transaction has committed by then, so a retry serializes cleanly.
const deadlockRetries = 2

func retryOnDeadlock(ctx context.Context, fn func() error) error {
	var err error
	for attempt := 0; ; attempt++ {
		err = fn()
		if err == nil || !isDeadlock(err) || attempt >= deadlockRetries || ctx.Err() != nil {
			return err
		}
	}
}

func isDeadlock(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == pgDeadlockDetected
}

// guardLastAdmin locks every active admin row so concurrent demotions or
// disables serialize, then rejects the change when only one admin remains.
func guardLastAdmin(ctx context.Context, tx *sql.Tx) error {
	rows, err := tx.QueryContext(ctx, `SELECT id FROM users WHERE role = 1 AND status = 1 FOR UPDATE`)
	if err != nil {
		return fmt.Errorf("lock admins: %w", err)
	}
	defer func() { _ = rows.Close() }()
	n := 0
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return err
		}
		n++
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if n <= 1 {
		return auth.ErrLastAdmin
	}
	return nil
}

func scanUserInfo(row scanner) (*auth.UserInfo, error) {
	var info auth.UserInfo
	var lastLogin sql.NullTime
	err := row.Scan(&info.ID, &info.Name, &info.Email, &info.Role, &info.Status, &info.CreatedAt, &lastLogin)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		return nil, fmt.Errorf("scan user: %w", err)
	}
	if lastLogin.Valid {
		t := lastLogin.Time
		info.LastLoginAt = &t
	}
	return &info, nil
}

func userAuditView(info *auth.UserInfo) map[string]any {
	return map[string]any{
		"name":   info.Name,
		"role":   info.Role,
		"status": info.Status,
	}
}
