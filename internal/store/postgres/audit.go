package postgres

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/fishpond-studio/Weirgate/internal/channel"
)

// ListAuditLogs returns audit records newest first, with the total match count.
func (s *Store) ListAuditLogs(ctx context.Context, f channel.AuditFilter) ([]channel.AuditLogInfo, int64, error) {
	where := " WHERE true"
	args := make([]any, 0, 5)
	if f.ActorUserID != nil {
		args = append(args, *f.ActorUserID)
		where += fmt.Sprintf(" AND actor_user_id = $%d", len(args))
	}
	if f.ObjectType != "" {
		args = append(args, f.ObjectType)
		where += fmt.Sprintf(" AND object_type = $%d", len(args))
	}
	if f.ObjectID != "" {
		args = append(args, f.ObjectID)
		where += fmt.Sprintf(" AND object_id = $%d", len(args))
	}
	if f.Start != nil {
		args = append(args, *f.Start)
		where += fmt.Sprintf(" AND created_at >= $%d", len(args))
	}
	if f.End != nil {
		args = append(args, *f.End)
		where += fmt.Sprintf(" AND created_at < $%d", len(args))
	}

	var total int64
	if err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM audit_logs`+where, args...).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("count audit logs: %w", err)
	}

	args = append(args, f.Limit(), f.Offset())
	rows, err := s.db.QueryContext(ctx, `
SELECT id, actor_user_id, action, object_type, object_id, before, after, ip, created_at
FROM audit_logs`+where+fmt.Sprintf(` ORDER BY created_at DESC, id DESC LIMIT $%d OFFSET $%d`, len(args)-1, len(args)),
		args...)
	if err != nil {
		return nil, 0, fmt.Errorf("list audit logs: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := make([]channel.AuditLogInfo, 0)
	for rows.Next() {
		var info channel.AuditLogInfo
		var actor sql.NullInt64
		var ip sql.NullString
		var before, after []byte
		if err := rows.Scan(&info.ID, &actor, &info.Action, &info.ObjectType, &info.ObjectID,
			&before, &after, &ip, &info.CreatedAt); err != nil {
			return nil, 0, fmt.Errorf("scan audit log: %w", err)
		}
		info.Before = before
		info.After = after
		if actor.Valid {
			id := actor.Int64
			info.ActorUserID = &id
		}
		if ip.Valid {
			info.IP = ip.String
		}
		out = append(out, info)
	}
	return out, total, rows.Err()
}
