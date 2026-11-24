package postgres

import (
	"context"
	"database/sql"
	"encoding/json"
	"testing"

	"github.com/fishpond-studio/Weirgate/internal/auth"
	"github.com/fishpond-studio/Weirgate/internal/channel"
	"github.com/fishpond-studio/Weirgate/internal/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestListSettings_EmptyThenSortedRows(t *testing.T) {
	db := newTestSchema(t)
	store := NewStore(db)
	ctx := context.Background()

	rows, err := store.ListSettings(ctx)
	require.NoError(t, err)
	require.NotNil(t, rows)
	assert.Empty(t, rows)

	admin := seedManagedUser(t, store, "admin-1", auth.RoleAdmin, 1)
	require.NoError(t, store.UpsertSettingWithAudit(ctx, "usage.retain_days", json.RawMessage(`30`), admin.ID,
		channel.AuditEntry{ActorUserID: admin.ID, Action: "setting.update"}))
	require.NoError(t, store.UpsertSettingWithAudit(ctx, "relay.max_retries", json.RawMessage(`3`), admin.ID,
		channel.AuditEntry{ActorUserID: admin.ID, Action: "setting.update"}))

	rows, err = store.ListSettings(ctx)
	require.NoError(t, err)
	require.Len(t, rows, 2)
	assert.Equal(t, "relay.max_retries", rows[0].Key)
	assert.JSONEq(t, `3`, string(rows[0].Value))
	require.NotNil(t, rows[0].UpdatedBy)
	assert.Equal(t, admin.ID, *rows[0].UpdatedBy)
	assert.False(t, rows[0].UpdatedAt.IsZero())
	assert.Equal(t, "usage.retain_days", rows[1].Key)
	assert.JSONEq(t, `30`, string(rows[1].Value))
}

func TestUpsertSettingWithAudit_InsertThenUpdate(t *testing.T) {
	db := newTestSchema(t)
	store := NewStore(db)
	ctx := context.Background()

	admin := seedManagedUser(t, store, "admin-1", auth.RoleAdmin, 1)

	require.NoError(t, store.UpsertSettingWithAudit(ctx, "relay.max_retries", json.RawMessage(`3`), admin.ID,
		channel.AuditEntry{ActorUserID: admin.ID, Action: "setting.update", IP: "127.0.0.1"}))

	var before, after sql.NullString
	var objectType, objectID string
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT before, after, object_type, object_id FROM audit_logs WHERE action = 'setting.update'`).
		Scan(&before, &after, &objectType, &objectID))
	assert.False(t, before.Valid, "first write has no previous value")
	assert.Equal(t, "setting", objectType)
	assert.Equal(t, "relay.max_retries", objectID)
	var a map[string]any
	require.NoError(t, json.Unmarshal([]byte(after.String), &a))
	assert.EqualValues(t, 3, a["value"])

	require.NoError(t, store.UpsertSettingWithAudit(ctx, "relay.max_retries", json.RawMessage(`4`), admin.ID,
		channel.AuditEntry{ActorUserID: admin.ID, Action: "setting.update"}))

	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT before, after FROM audit_logs WHERE action = 'setting.update' ORDER BY id DESC LIMIT 1`).
		Scan(&before, &after))
	var b map[string]any
	require.NoError(t, json.Unmarshal([]byte(before.String), &b))
	require.NoError(t, json.Unmarshal([]byte(after.String), &a))
	assert.EqualValues(t, 3, b["value"])
	assert.EqualValues(t, 4, a["value"])

	raw, err := store.LoadSettings(ctx)
	require.NoError(t, err)
	assert.JSONEq(t, `4`, string(raw["relay.max_retries"]))

	var count int
	require.NoError(t, db.QueryRowContext(ctx, `SELECT count(*) FROM settings`).Scan(&count))
	assert.Equal(t, 1, count, "upsert must not duplicate the key")
}

func TestUpsertSettingWithAudit_ReloadsManagerSnapshot(t *testing.T) {
	db := newTestSchema(t)
	store := NewStore(db)
	ctx := context.Background()

	admin := seedManagedUser(t, store, "admin-1", auth.RoleAdmin, 1)
	m := config.NewManager(store)
	require.NoError(t, m.Reload(ctx))
	assert.Equal(t, 2, m.Get().Relay.MaxRetries)

	require.NoError(t, m.ValidateUpdate("relay.max_retries", json.RawMessage(`5`)))
	require.NoError(t, store.UpsertSettingWithAudit(ctx, "relay.max_retries", json.RawMessage(`5`), admin.ID,
		channel.AuditEntry{ActorUserID: admin.ID, Action: "setting.update"}))
	require.NoError(t, m.Reload(ctx))
	assert.Equal(t, 5, m.Get().Relay.MaxRetries, "reload after write must pick up the new value")
}
