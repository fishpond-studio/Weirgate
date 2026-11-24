package postgres

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/fishpond-studio/Weirgate/internal/channel"
	"github.com/fishpond-studio/Weirgate/internal/config"
)

// ListSettings returns every settings row ordered by key.
func (s *Store) ListSettings(ctx context.Context) ([]config.SettingRow, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT key, value, updated_at, updated_by FROM settings ORDER BY key`)
	if err != nil {
		return nil, fmt.Errorf("list settings: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := make([]config.SettingRow, 0)
	for rows.Next() {
		var row config.SettingRow
		var updatedBy sql.NullInt64
		if err := rows.Scan(&row.Key, &row.Value, &row.UpdatedAt, &updatedBy); err != nil {
			return nil, fmt.Errorf("scan setting: %w", err)
		}
		if updatedBy.Valid {
			id := updatedBy.Int64
			row.UpdatedBy = &id
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

// UpsertSettingWithAudit writes one setting and its audit row in one
// transaction. The caller must have validated key and value beforehand.
func (s *Store) UpsertSettingWithAudit(ctx context.Context, key string, value json.RawMessage, userID int64, audit channel.AuditEntry) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin upsert setting: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var before json.RawMessage
	err = tx.QueryRowContext(ctx, `SELECT value FROM settings WHERE key = $1 FOR UPDATE`, key).Scan(&before)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("load setting: %w", err)
	}

	if _, err := tx.ExecContext(ctx, `
INSERT INTO settings (key, value, updated_by, updated_at)
VALUES ($1, $2, $3, now())
ON CONFLICT (key) DO UPDATE SET
  value      = EXCLUDED.value,
  updated_by = EXCLUDED.updated_by,
  updated_at = now()`,
		key, []byte(value), userID,
	); err != nil {
		return fmt.Errorf("upsert setting: %w", err)
	}

	audit.ObjectType = "setting"
	audit.ObjectID = key
	if before != nil {
		audit.Before = map[string]any{"value": before}
	}
	audit.After = map[string]any{"value": value}
	if err := insertAudit(ctx, tx, audit); err != nil {
		return err
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit upsert setting: %w", err)
	}
	return nil
}
