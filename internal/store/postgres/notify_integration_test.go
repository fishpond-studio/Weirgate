package postgres

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/fishpond-studio/Weirgate/internal/auth"
	"github.com/fishpond-studio/Weirgate/internal/channel"
	"github.com/fishpond-studio/Weirgate/internal/notify"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestListNotifySettings_EmptyThenOrderedRows(t *testing.T) {
	db := newTestSchema(t)
	store := NewStore(db)
	ctx := context.Background()

	rows, err := store.ListNotifySettings(ctx)
	require.NoError(t, err)
	require.NotNil(t, rows)
	assert.Empty(t, rows)

	admin := seedManagedUser(t, store, "admin-1", auth.RoleAdmin, 1)
	seed := func(scene notify.Scene, ch notify.Channel) {
		_, err := store.UpsertNotifySettingWithAudit(ctx,
			notify.Setting{Scene: scene, Channel: ch, Enabled: true, Config: json.RawMessage(`{"k":1}`)},
			admin.ID, channel.AuditEntry{ActorUserID: admin.ID, Action: "notify_setting.update"})
		require.NoError(t, err)
	}
	seed(notify.SceneRuleTrigger, notify.ChannelSlack)
	seed(notify.SceneErrorRate, notify.ChannelFeishu)
	seed(notify.SceneErrorRate, notify.ChannelTelegram)

	rows, err = store.ListNotifySettings(ctx)
	require.NoError(t, err)
	require.Len(t, rows, 3)
	// Ordered by scene, then channel.
	assert.Equal(t, notify.SceneErrorRate, rows[0].Scene)
	assert.Equal(t, notify.ChannelFeishu, rows[0].Channel)
	assert.Equal(t, notify.SceneErrorRate, rows[1].Scene)
	assert.Equal(t, notify.ChannelTelegram, rows[1].Channel)
	assert.Equal(t, notify.SceneRuleTrigger, rows[2].Scene)
	assert.Equal(t, notify.ChannelSlack, rows[2].Channel)
	assert.NotZero(t, rows[0].ID)
	require.NotNil(t, rows[0].UpdatedBy)
	assert.Equal(t, admin.ID, *rows[0].UpdatedBy)
	assert.False(t, rows[0].UpdatedAt.IsZero())
}

func TestUpsertNotifySetting_InsertThenUpdate(t *testing.T) {
	db := newTestSchema(t)
	store := NewStore(db)
	ctx := context.Background()
	admin := seedManagedUser(t, store, "admin-1", auth.RoleAdmin, 1)

	created, err := store.UpsertNotifySettingWithAudit(ctx,
		notify.Setting{Scene: notify.SceneErrorRate, Channel: notify.ChannelFeishu, Enabled: true,
			Config: json.RawMessage(`{"threshold":0.1}`)},
		admin.ID, channel.AuditEntry{ActorUserID: admin.ID, Action: "notify_setting.update", IP: "127.0.0.1"})
	require.NoError(t, err)
	assert.NotZero(t, created.ID)
	assert.True(t, created.Enabled)

	// First write records no Before.
	var before sql.NullString
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT before FROM audit_logs WHERE object_type = 'notify_setting' AND object_id = 'error_rate:feishu'`).
		Scan(&before))
	assert.False(t, before.Valid)

	updated, err := store.UpsertNotifySettingWithAudit(ctx,
		notify.Setting{Scene: notify.SceneErrorRate, Channel: notify.ChannelFeishu, Enabled: false,
			Config: json.RawMessage(`{"threshold":0.25}`)},
		admin.ID, channel.AuditEntry{ActorUserID: admin.ID, Action: "notify_setting.update"})
	require.NoError(t, err)
	assert.Equal(t, created.ID, updated.ID, "upsert keeps the row id")
	assert.False(t, updated.Enabled)
	assert.JSONEq(t, `{"threshold":0.25}`, string(updated.Config))

	// Second write carries the previous state.
	var beforeJSON, afterJSON string
	require.NoError(t, db.QueryRowContext(ctx, `
SELECT before, after FROM audit_logs
WHERE object_type = 'notify_setting' AND object_id = 'error_rate:feishu'
ORDER BY id DESC LIMIT 1`).Scan(&beforeJSON, &afterJSON))
	// Both snapshots carry updated_by: Before shows who made the *previous*
	// change, which is the one thing an audit reader cannot get elsewhere.
	assert.JSONEq(t, fmt.Sprintf(
		`{"scene":"error_rate","channel":"feishu","enabled":true,"config":{"threshold":0.1},"updated_by":%d}`, admin.ID),
		beforeJSON)
	assert.JSONEq(t, fmt.Sprintf(
		`{"scene":"error_rate","channel":"feishu","enabled":false,"config":{"threshold":0.25},"updated_by":%d}`, admin.ID),
		afterJSON)
}

func TestUpsertNotifySetting_AuditSharesTransaction(t *testing.T) {
	db := newTestSchema(t)
	store := NewStore(db)
	ctx := context.Background()
	admin := seedManagedUser(t, store, "admin-1", auth.RoleAdmin, 1)

	// A malformed audit payload cannot be produced through the public API,
	// but a failing insertAudit must roll the setting write back with it.
	// Use an oversized IP to make the inet cast fail inside the transaction.
	_, err := store.UpsertNotifySettingWithAudit(ctx,
		notify.Setting{Scene: notify.SceneUsageDaily, Channel: notify.ChannelWecom, Enabled: true,
			Config: json.RawMessage(`{}`)},
		admin.ID, channel.AuditEntry{ActorUserID: admin.ID, Action: "notify_setting.update", IP: "not-an-ip"})
	require.Error(t, err, "invalid inet should fail the audit insert")

	var count int
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT count(*) FROM notify_settings WHERE scene = 'usage_daily' AND channel = 'wecom'`).Scan(&count))
	assert.Zero(t, count, "the setting write must roll back with the failed audit")
}

func TestUpsertNotifySetting_UnknownActorRejected(t *testing.T) {
	db := newTestSchema(t)
	store := NewStore(db)
	ctx := context.Background()

	_, err := store.UpsertNotifySettingWithAudit(ctx,
		notify.Setting{Scene: notify.SceneUsageHourly, Channel: notify.ChannelSlack, Enabled: true,
			Config: json.RawMessage(`{}`)},
		999999, channel.AuditEntry{ActorUserID: 999999, Action: "notify_setting.update"})
	require.Error(t, err, "updated_by has an FK to users")

	var count int
	require.NoError(t, db.QueryRowContext(ctx, `SELECT count(*) FROM notify_settings`).Scan(&count))
	assert.Zero(t, count)
}

// A caller that skips validation must not turn an absent config into a JSONB
// syntax error (500); the store normalizes it to the column default.
func TestUpsertNotifySetting_EmptyConfigNormalized(t *testing.T) {
	db := newTestSchema(t)
	store := NewStore(db)
	ctx := context.Background()
	admin := seedManagedUser(t, store, "admin-1", auth.RoleAdmin, 1)

	saved, err := store.UpsertNotifySettingWithAudit(ctx,
		notify.Setting{Scene: notify.SceneUsageHourly, Channel: notify.ChannelTelegram, Enabled: true},
		admin.ID, channel.AuditEntry{ActorUserID: admin.ID, Action: "notify_setting.update"})
	require.NoError(t, err)
	assert.JSONEq(t, `{}`, string(saved.Config))
}

// The first write has no Before; the second carries the prior state. xmax
// distinguishes the INSERT and UPDATE branches of the upsert.
func TestUpsertNotifySetting_AuditBeforeTracksInsertVsUpdate(t *testing.T) {
	db := newTestSchema(t)
	store := NewStore(db)
	ctx := context.Background()
	admin := seedManagedUser(t, store, "admin-1", auth.RoleAdmin, 1)
	setting := notify.Setting{Scene: notify.SceneRuleTrigger, Channel: notify.ChannelSlack,
		Enabled: true, Config: json.RawMessage(`{"a":1}`)}

	_, err := store.UpsertNotifySettingWithAudit(ctx, setting, admin.ID,
		channel.AuditEntry{ActorUserID: admin.ID, Action: "notify_setting.update"})
	require.NoError(t, err)
	_, err = store.UpsertNotifySettingWithAudit(ctx, setting, admin.ID,
		channel.AuditEntry{ActorUserID: admin.ID, Action: "notify_setting.update"})
	require.NoError(t, err)

	rows, err := db.QueryContext(ctx, `
SELECT before IS NULL FROM audit_logs
WHERE object_type = 'notify_setting' ORDER BY id`)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	var nulls []bool
	for rows.Next() {
		var n bool
		require.NoError(t, rows.Scan(&n))
		nulls = append(nulls, n)
	}
	require.NoError(t, rows.Err())
	require.Len(t, nulls, 2)
	assert.True(t, nulls[0], "insert has no previous state")
	assert.False(t, nulls[1], "update records what it replaced")
}

func TestUpsertNotifySetting_DBRejectsUnknownPair(t *testing.T) {
	db := newTestSchema(t)
	store := NewStore(db)
	ctx := context.Background()
	admin := seedManagedUser(t, store, "admin-1", auth.RoleAdmin, 1)

	// The handler validates before reaching the store, but the CHECK
	// constraints are the backstop and must actually be enforced.
	_, err := store.UpsertNotifySettingWithAudit(ctx,
		notify.Setting{Scene: "weekly_digest", Channel: notify.ChannelSlack, Enabled: true,
			Config: json.RawMessage(`{}`)},
		admin.ID, channel.AuditEntry{ActorUserID: admin.ID, Action: "notify_setting.update"})
	require.Error(t, err)

	_, err = store.UpsertNotifySettingWithAudit(ctx,
		notify.Setting{Scene: notify.SceneErrorRate, Channel: "email", Enabled: true,
			Config: json.RawMessage(`{}`)},
		admin.ID, channel.AuditEntry{ActorUserID: admin.ID, Action: "notify_setting.update"})
	require.Error(t, err)
}
