package postgres

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/fishpond-studio/Weirgate/internal/channel"
	"github.com/fishpond-studio/Weirgate/internal/notify"
)

// ListNotifySettings returns every notification configuration row ordered by
// scene then channel, so the admin UI renders a stable list.
func (s *Store) ListNotifySettings(ctx context.Context) ([]notify.Setting, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT id, scene, channel, enabled, config, updated_by, updated_at
FROM notify_settings
ORDER BY scene, channel`)
	if err != nil {
		return nil, fmt.Errorf("list notify settings: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := make([]notify.Setting, 0)
	for rows.Next() {
		var row notify.Setting
		var updatedBy sql.NullInt64
		if err := rows.Scan(&row.ID, &row.Scene, &row.Channel, &row.Enabled, &row.Config, &updatedBy, &row.UpdatedAt); err != nil {
			return nil, fmt.Errorf("scan notify setting: %w", err)
		}
		if updatedBy.Valid {
			id := updatedBy.Int64
			row.UpdatedBy = &id
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

// UpsertNotifySettingWithAudit writes one (scene, channel) row and its audit
// entry in a single transaction. The caller must have validated the setting
// beforehand.
func (s *Store) UpsertNotifySettingWithAudit(ctx context.Context, setting notify.Setting, userID int64, audit channel.AuditEntry) (notify.Setting, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return notify.Setting{}, fmt.Errorf("begin upsert notify setting: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	// Lock the existing row (if any) so the audit Before snapshot matches
	// what this transaction overwrites.
	var before notify.Setting
	var beforeUpdatedBy sql.NullInt64
	err = tx.QueryRowContext(ctx, `
SELECT id, scene, channel, enabled, config, updated_by, updated_at
FROM notify_settings
WHERE scene = $1 AND channel = $2
FOR UPDATE`,
		string(setting.Scene), string(setting.Channel),
	).Scan(&before.ID, &before.Scene, &before.Channel, &before.Enabled, &before.Config, &beforeUpdatedBy, &before.UpdatedAt)
	existed := true
	if errors.Is(err, sql.ErrNoRows) {
		existed = false
	} else if err != nil {
		return notify.Setting{}, fmt.Errorf("load notify setting: %w", err)
	}

	// xmax = 0 identifies a row this statement inserted; a non-zero xmax means
	// ON CONFLICT took the UPDATE branch. That matters when two admins create
	// the same (scene, channel) concurrently: under READ COMMITTED the
	// FOR UPDATE above locks nothing for a row that does not exist yet, so
	// both see existed=false, yet the loser's write does overwrite a committed
	// row. Trusting `existed` alone would leave that audit with no Before.
	var saved notify.Setting
	var savedUpdatedBy sql.NullInt64
	var insertedFresh bool
	err = tx.QueryRowContext(ctx, `
INSERT INTO notify_settings (scene, channel, enabled, config, updated_by, updated_at)
VALUES ($1, $2, $3, $4, $5, now())
ON CONFLICT (scene, channel) DO UPDATE SET
  enabled    = EXCLUDED.enabled,
  config     = EXCLUDED.config,
  updated_by = EXCLUDED.updated_by,
  updated_at = now()
RETURNING id, scene, channel, enabled, config, updated_by, updated_at, xmax = 0`,
		string(setting.Scene), string(setting.Channel), setting.Enabled, configBytes(setting.Config), userID,
	).Scan(&saved.ID, &saved.Scene, &saved.Channel, &saved.Enabled, &saved.Config, &savedUpdatedBy, &saved.UpdatedAt, &insertedFresh)
	if err != nil {
		return notify.Setting{}, fmt.Errorf("upsert notify setting: %w", err)
	}
	if savedUpdatedBy.Valid {
		id := savedUpdatedBy.Int64
		saved.UpdatedBy = &id
	}

	audit.ObjectType = "notify_setting"
	audit.ObjectID = string(setting.Scene) + ":" + string(setting.Channel)
	switch {
	case insertedFresh:
		// This statement created the row; there is no previous state.
	case existed:
		if beforeUpdatedBy.Valid {
			id := beforeUpdatedBy.Int64
			before.UpdatedBy = &id
		}
		audit.Before = notifySettingAuditView(before)
	default:
		// Lost a concurrent create race: the row was committed by another
		// transaction after our FOR UPDATE found nothing. Its pre-image is
		// not readable here (the upsert already replaced it), so record the
		// overwrite honestly rather than claiming there was no prior state.
		audit.Before = map[string]any{"concurrent_create": true}
	}
	audit.After = notifySettingAuditView(saved)
	if err := insertAudit(ctx, tx, audit); err != nil {
		return notify.Setting{}, err
	}

	if err := tx.Commit(); err != nil {
		return notify.Setting{}, fmt.Errorf("commit upsert notify setting: %w", err)
	}
	return saved, nil
}

// configBytes normalizes an absent config to the column's own default.
// Callers validate first, so this only guards against a future caller that
// forgets: an empty []byte would reach JSONB as a syntax error (500) instead
// of a validation failure (400).
func configBytes(raw json.RawMessage) []byte {
	if len(raw) == 0 {
		return []byte("{}")
	}
	return []byte(raw)
}

// notifySettingAuditView is the JSON shape recorded in audit_logs. It is the
// API view minus its bookkeeping fields: `id` is not part of the change being
// audited (the object identity lives in audit_logs.object_id) and `updated_at`
// is the audit row's own timestamp. `updated_by` is kept because it says who
// made the *previous* change, which is only visible in the Before snapshot.
func notifySettingAuditView(s notify.Setting) map[string]any {
	return map[string]any{
		"scene":      string(s.Scene),
		"channel":    string(s.Channel),
		"enabled":    s.Enabled,
		"config":     s.Config,
		"updated_by": s.UpdatedBy,
	}
}
