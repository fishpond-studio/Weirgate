package postgres

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"time"

	"github.com/fishpond-studio/Weirgate/internal/channel"
)

// queryer is satisfied by both *sql.DB and *sql.Tx so key loading works inside
// and outside a transaction.
type queryer interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

const channelKeySelect = `
SELECT id, channel_id, position, label, key_enc, weight, status, disabled_at, disabled_until, created_at, updated_at
FROM channel_keys`

func scanChannelKey(row scanner) (int64, channel.KeyRecord, error) {
	var k channel.KeyRecord
	var channelID int64
	err := row.Scan(&k.ID, &channelID, &k.Position, &k.Label, &k.KeyEncrypted, &k.Weight,
		&k.Status, &k.DisabledAt, &k.DisabledUntil, &k.CreatedAt, &k.UpdatedAt)
	return channelID, k, err
}

// loadChannelKeys returns one channel's keys in pool order.
func loadChannelKeys(ctx context.Context, q queryer, channelID int64) ([]channel.KeyRecord, error) {
	rows, err := q.QueryContext(ctx, channelKeySelect+` WHERE channel_id = $1 ORDER BY position, id`, channelID)
	if err != nil {
		return nil, fmt.Errorf("list channel keys: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := make([]channel.KeyRecord, 0, 4)
	for rows.Next() {
		_, k, err := scanChannelKey(rows)
		if err != nil {
			return nil, fmt.Errorf("scan channel key: %w", err)
		}
		out = append(out, k)
	}
	return out, rows.Err()
}

// attachKeys loads the key pools of every record in one query.
func attachKeys(ctx context.Context, q queryer, records []*channel.Record) error {
	if len(records) == 0 {
		return nil
	}
	ids := make([]int64, len(records))
	for i, rec := range records {
		ids[i] = rec.ID
		rec.Keys = nil
	}

	rows, err := q.QueryContext(ctx,
		channelKeySelect+` WHERE channel_id = ANY($1) ORDER BY channel_id, position, id`, ids)
	if err != nil {
		return fmt.Errorf("list channel keys: %w", err)
	}
	defer func() { _ = rows.Close() }()

	byChannel := make(map[int64][]channel.KeyRecord, len(records))
	for rows.Next() {
		channelID, k, err := scanChannelKey(rows)
		if err != nil {
			return fmt.Errorf("scan channel key: %w", err)
		}
		byChannel[channelID] = append(byChannel[channelID], k)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("list channel keys: %w", err)
	}
	for _, rec := range records {
		rec.Keys = byChannel[rec.ID]
	}
	return nil
}

// ListChannelKeys implements channel.Store: every stored key grouped by channel.
func (s *Store) ListChannelKeys(ctx context.Context) (map[int64][]channel.KeyRecord, error) {
	rows, err := s.db.QueryContext(ctx, channelKeySelect+` ORDER BY channel_id, position, id`)
	if err != nil {
		return nil, fmt.Errorf("list channel keys: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := make(map[int64][]channel.KeyRecord)
	for rows.Next() {
		channelID, k, err := scanChannelKey(rows)
		if err != nil {
			return nil, fmt.Errorf("scan channel key: %w", err)
		}
		out[channelID] = append(out[channelID], k)
	}
	return out, rows.Err()
}

// ReapExpiredKeys returns auto-disabled keys whose cooldown has elapsed to the
// pool, and brings back any channel that went down only because its pool ran
// dry. The relay never resurrects a key in memory, so the database stays the
// single source of truth for what is in rotation.
//
// Only channels touched by this reap are considered, and only those whose
// recorded reason is keys_exhausted: a channel an admin disabled by hand, or one
// the channel-level policy took down, must never come back on its own. A key an
// admin re-enabled by hand does not trigger this either, which keeps manual
// channel recovery an explicit action.
func (s *Store) ReapExpiredKeys(ctx context.Context) (int64, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("begin reap channel keys: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	// Lock the affected channel rows before touching their keys, which is the
	// order DisableChannelKey and SetChannelKeyStatus already use. The reverse
	// order would let a reap and a concurrent key disable deadlock.
	var lockedJSON []byte
	err = tx.QueryRowContext(ctx, `
SELECT COALESCE(array_to_json(array_agg(id)), '[]')::text FROM (
  SELECT c.id FROM channels c
  WHERE EXISTS (
    SELECT 1 FROM channel_keys k
    WHERE k.channel_id = c.id AND k.status = $1
      AND k.disabled_until IS NOT NULL AND k.disabled_until <= now()
  )
  ORDER BY c.id FOR UPDATE
) locked`, channel.StatusDisabled).Scan(&lockedJSON)
	if err != nil {
		return 0, fmt.Errorf("lock channels with expired keys: %w", err)
	}
	var locked []int64
	if err := json.Unmarshal(lockedJSON, &locked); err != nil {
		return 0, fmt.Errorf("decode locked channel ids: %w", err)
	}
	if len(locked) == 0 {
		return 0, nil
	}

	// One aggregated row instead of a cursor: the transaction has to be free for
	// the channel restoration below, and TEXT[] cannot be scanned straight into
	// []int64 through database/sql, so the ids come back as JSON like elsewhere
	// in this package. Restricting to the locked set keeps every row this
	// statement touches under a lock taken in the same order.
	var reaped int64
	var idsJSON []byte
	err = tx.QueryRowContext(ctx, `
WITH reaped AS (
  UPDATE channel_keys
  SET status = $1, disabled_at = NULL, disabled_until = NULL, updated_at = now()
  WHERE status = $2 AND disabled_until IS NOT NULL AND disabled_until <= now()
    AND channel_id = ANY($3)
  RETURNING channel_id
)
SELECT count(*), COALESCE(array_to_json(array_agg(DISTINCT channel_id)), '[]')::text FROM reaped`,
		channel.StatusEnabled, channel.StatusDisabled, locked).Scan(&reaped, &idsJSON)
	if err != nil {
		return 0, fmt.Errorf("reap expired channel keys: %w", err)
	}
	var touched []int64
	if err := json.Unmarshal(idsJSON, &touched); err != nil {
		return 0, fmt.Errorf("decode reaped channel ids: %w", err)
	}

	for _, id := range touched {
		if err := s.restoreExhaustedChannel(ctx, tx, id); err != nil {
			return 0, err
		}
	}

	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("commit reap channel keys: %w", err)
	}
	return reaped, nil
}

// restoreExhaustedChannel re-enables a channel whose pool just recovered, along
// with its abilities, and records the transition.
func (s *Store) restoreExhaustedChannel(ctx context.Context, tx *sql.Tx, channelID int64) error {
	current, err := loadChannelForUpdate(ctx, tx, channelID)
	if err != nil {
		return err
	}
	if current.Status != channel.StatusDisabled || current.DisabledReason != channel.DisableReasonKeysExhausted {
		return nil
	}

	if _, err := tx.ExecContext(ctx,
		`UPDATE channels SET status = $2, disabled_reason = NULL, updated_at = now() WHERE id = $1`,
		channelID, channel.StatusEnabled); err != nil {
		return fmt.Errorf("restore exhausted channel: %w", err)
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE abilities SET enabled = true WHERE channel_id = $1`, channelID); err != nil {
		return fmt.Errorf("restore abilities: %w", err)
	}

	updated, err := loadChannelForUpdate(ctx, tx, channelID)
	if err != nil {
		return err
	}
	return insertAudit(ctx, tx, channel.AuditEntry{
		Action:     "channel.auto_enable",
		ObjectType: "channel",
		ObjectID:   fmt.Sprint(channelID),
		Before:     auditChannelView(*current),
		After:      auditChannelView(*updated),
	})
}

// syncChannelKeys makes the stored pool match changes exactly.
//
// existing is the pool as loaded inside the same transaction; it supplies the
// stored secret for entries that keep their key and guards against IDs from
// another channel. Position follows the order of changes, so reordering the
// list in the panel reorders the pool.
func syncChannelKeys(ctx context.Context, tx *sql.Tx, channelID int64, existing []channel.KeyRecord, changes []channel.KeyChange) error {
	if len(changes) == 0 {
		return channel.ErrNoKeys
	}

	byID := make(map[int64]channel.KeyRecord, len(existing))
	for _, k := range existing {
		byID[k.ID] = k
	}

	keep := make([]int64, 0, len(changes))
	for i, change := range changes {
		enc := change.KeyEncrypted
		label := change.Label
		if change.ID != 0 {
			stored, ok := byID[change.ID]
			if !ok {
				return fmt.Errorf("%w: %d", channel.ErrKeyNotFound, change.ID)
			}
			if enc == nil {
				enc = stored.KeyEncrypted
			}
			if _, err := tx.ExecContext(ctx, `
UPDATE channel_keys SET position = $2, label = $3, key_enc = $4, weight = $5, updated_at = now()
WHERE id = $1 AND channel_id = $6`,
				change.ID, i, label, enc, change.Weight, channelID); err != nil {
				return fmt.Errorf("update channel key: %w", err)
			}
			keep = append(keep, change.ID)
			continue
		}
		if enc == nil {
			return fmt.Errorf("channel key at position %d has no secret", i)
		}
		// The new id has to join keep, or the prune below would delete the row
		// this statement just inserted: NOT (id = ANY('{}')) is true for all.
		var newID int64
		if err := tx.QueryRowContext(ctx, `
INSERT INTO channel_keys (channel_id, position, label, key_enc, weight, status)
VALUES ($1, $2, $3, $4, $5, $6) RETURNING id`,
			channelID, i, label, enc, change.Weight, channel.StatusEnabled).Scan(&newID); err != nil {
			return fmt.Errorf("insert channel key: %w", err)
		}
		keep = append(keep, newID)
	}

	if _, err := tx.ExecContext(ctx,
		`DELETE FROM channel_keys WHERE channel_id = $1 AND NOT (id = ANY($2))`, channelID, keep); err != nil {
		return fmt.Errorf("prune channel keys: %w", err)
	}
	return nil
}

// DisableChannelKey takes one key out of rotation and, when it was the last
// usable one, disables the whole channel so it stops being scheduled at all.
//
// cooldown zero leaves disabled_until NULL, which means recovery is manual.
// Disabling an already-disabled key is a no-op, so concurrent requests that
// trip the same key cannot each write an audit entry.
func (s *Store) DisableChannelKey(
	ctx context.Context,
	channelID, keyID int64,
	cooldown time.Duration,
	audit channel.AuditEntry,
) (bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("begin disable channel key: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	current, err := loadChannelForUpdate(ctx, tx, channelID)
	if err != nil {
		return false, err
	}
	stored, ok := current.KeyByID(keyID)
	if !ok {
		return false, channel.ErrKeyNotFound
	}
	if stored.Status == channel.StatusDisabled {
		return false, nil
	}

	cooldownMinutes := int(cooldown / time.Minute)
	res, err := tx.ExecContext(ctx, `
UPDATE channel_keys
SET status = $3, disabled_at = now(),
    disabled_until = CASE WHEN $4 > 0 THEN now() + make_interval(mins => $4) END,
    updated_at = now()
WHERE id = $1 AND channel_id = $2`,
		keyID, channelID, channel.StatusDisabled, cooldownMinutes)
	if err != nil {
		return false, fmt.Errorf("disable channel key: %w", err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("disable channel key: %w", err)
	}
	if affected == 0 {
		return false, nil
	}

	var remaining int
	if err := tx.QueryRowContext(ctx,
		`SELECT count(*) FROM channel_keys WHERE channel_id = $1 AND status = $2`,
		channelID, channel.StatusEnabled).Scan(&remaining); err != nil {
		return false, fmt.Errorf("count usable channel keys: %w", err)
	}

	channelDisabled := remaining == 0
	if channelDisabled && current.Status != channel.StatusDisabled {
		if _, err := tx.ExecContext(ctx,
			`UPDATE channels SET status = $2, disabled_reason = $3, updated_at = now() WHERE id = $1`,
			channelID, channel.StatusDisabled, channel.DisableReasonKeysExhausted); err != nil {
			return false, fmt.Errorf("disable exhausted channel: %w", err)
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE abilities SET enabled = false WHERE channel_id = $1`, channelID); err != nil {
			return false, fmt.Errorf("disable abilities: %w", err)
		}
	} else if channelDisabled {
		channelDisabled = false
	}

	after, err := loadChannelForUpdate(ctx, tx, channelID)
	if err != nil {
		return false, err
	}

	audit.ObjectType = "channel_key"
	audit.ObjectID = fmt.Sprint(keyID)
	audit.Before = auditKeyView(stored)
	audit.After = auditKeyView(afterKey(*after, keyID))
	if err := insertAudit(ctx, tx, audit); err != nil {
		return false, err
	}
	if channelDisabled {
		// A second entry keeps the channel timeline complete: an operator
		// reading channel history sees why it went down.
		channelAudit := audit
		channelAudit.Action = "channel.auto_disable"
		channelAudit.ObjectType = "channel"
		channelAudit.ObjectID = fmt.Sprint(channelID)
		channelAudit.Before = auditChannelView(*current)
		channelAudit.After = auditChannelView(*after)
		if err := insertAudit(ctx, tx, channelAudit); err != nil {
			return false, err
		}
	}

	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("commit disable channel key: %w", err)
	}
	return channelDisabled, nil
}

// SetChannelKeyStatus enables or disables one key by hand.
//
// Re-enabling a key does not re-enable a channel that was disabled when its
// pool ran dry; channel recovery stays an explicit admin action so the
// abilities rows and the channel status never disagree by accident.
func (s *Store) SetChannelKeyStatus(
	ctx context.Context,
	channelID, keyID int64,
	status int,
	audit channel.AuditEntry,
) (*channel.Record, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("begin set channel key status: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	current, err := loadChannelForUpdate(ctx, tx, channelID)
	if err != nil {
		return nil, err
	}
	before, ok := current.KeyByID(keyID)
	if !ok {
		return nil, channel.ErrKeyNotFound
	}
	if before.Status == status {
		return current, nil
	}

	res, err := tx.ExecContext(ctx, `
UPDATE channel_keys
SET status = $3::smallint,
    disabled_at = CASE WHEN $3::smallint = $4::smallint THEN NULL ELSE COALESCE(disabled_at, now()) END,
    disabled_until = CASE WHEN $3::smallint = $4::smallint THEN NULL ELSE disabled_until END,
    updated_at = now()
WHERE id = $1 AND channel_id = $2`,
		keyID, channelID, status, channel.StatusEnabled)
	if err != nil {
		return nil, fmt.Errorf("set channel key status: %w", err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return nil, fmt.Errorf("set channel key status: %w", err)
	}
	if affected == 0 {
		return nil, channel.ErrKeyNotFound
	}

	channelDisabled := false
	if status == channel.StatusDisabled && current.Status != channel.StatusDisabled {
		var remaining int
		if err := tx.QueryRowContext(ctx,
			`SELECT count(*) FROM channel_keys WHERE channel_id = $1 AND status = $2`,
			channelID, channel.StatusEnabled).Scan(&remaining); err != nil {
			return nil, fmt.Errorf("count usable channel keys: %w", err)
		}
		channelDisabled = remaining == 0
		if channelDisabled {
			if _, err := tx.ExecContext(ctx,
				`UPDATE channels SET status = $2, disabled_reason = $3, updated_at = now() WHERE id = $1`,
				channelID, channel.StatusDisabled, channel.DisableReasonKeysExhausted); err != nil {
				return nil, fmt.Errorf("disable exhausted channel: %w", err)
			}
			if _, err := tx.ExecContext(ctx,
				`UPDATE abilities SET enabled = false WHERE channel_id = $1`, channelID); err != nil {
				return nil, fmt.Errorf("disable abilities: %w", err)
			}
		}
	}

	updated, err := loadChannelForUpdate(ctx, tx, channelID)
	if err != nil {
		return nil, err
	}

	audit.ObjectType = "channel_key"
	audit.ObjectID = fmt.Sprint(keyID)
	audit.Before = auditKeyView(before)
	audit.After = auditKeyView(afterKey(*updated, keyID))
	if err := insertAudit(ctx, tx, audit); err != nil {
		return nil, err
	}
	if channelDisabled {
		channelAudit := audit
		channelAudit.Action = "channel.disable"
		channelAudit.ObjectType = "channel"
		channelAudit.ObjectID = fmt.Sprint(channelID)
		channelAudit.Before = auditChannelView(*current)
		channelAudit.After = auditChannelView(*updated)
		if err := insertAudit(ctx, tx, channelAudit); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit set channel key status: %w", err)
	}
	return updated, nil
}

// afterKey picks one key back out of a freshly loaded record.
func afterKey(rec channel.Record, keyID int64) channel.KeyRecord {
	if k, ok := rec.KeyByID(keyID); ok {
		return k
	}
	return channel.KeyRecord{ID: keyID}
}

// auditKeyView is the redacted shape stored in audit_logs: never the secret,
// and no ciphertext either — the label is how an operator identifies a key.
func auditKeyView(k channel.KeyRecord) map[string]any {
	view := map[string]any{
		"label":  k.Label,
		"weight": k.Weight,
		"status": k.Status,
	}
	if k.DisabledAt != nil {
		view["disabled_at"] = k.DisabledAt.UTC().Format(time.RFC3339)
	}
	if k.DisabledUntil != nil {
		view["disabled_until"] = k.DisabledUntil.UTC().Format(time.RFC3339)
	}
	return view
}
