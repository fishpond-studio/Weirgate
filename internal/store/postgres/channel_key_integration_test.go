package postgres

import (
	"context"
	"database/sql"
	"strconv"
	"testing"
	"time"

	"github.com/fishpond-studio/Weirgate/internal/channel"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func createPoolChannel(t *testing.T, store *Store, ownerID int64, name string, keys []channel.KeyChange) *channel.Record {
	t.Helper()
	rec, err := store.CreateChannel(context.Background(), channel.CreateParams{
		OwnerID:      ownerID,
		Name:         name,
		Type:         "openai",
		BaseURL:      "https://up.example.com/v1",
		Keys:         keys,
		Models:       []string{"gpt-4o"},
		ModelMapping: map[string]string{},
		Priority:     10,
		Weight:       100,
		Status:       channel.StatusEnabled,
		KeyPolicy:    channel.KeyPolicy{Strategy: channel.KeyStrategyRoundRobin},
		Audit:        channel.AuditEntry{ActorUserID: ownerID, Action: "channel.create"},
	})
	require.NoError(t, err)
	return rec
}

func TestCreateChannel_StoresKeyPoolInOrder(t *testing.T) {
	db := newTestSchema(t)
	store := NewStore(db)
	owner := seedUser(t, store)

	rec := createPoolChannel(t, store, owner, "pool", []channel.KeyChange{
		{Label: "primary", KeyEncrypted: []byte{1}, Weight: 10},
		{Label: "backup", KeyEncrypted: []byte{2}, Weight: 0},
		{Label: "spare", KeyEncrypted: []byte{3}, Weight: 5},
	})

	require.Len(t, rec.Keys, 3)
	assert.Equal(t, "primary", rec.Keys[0].Label)
	assert.Equal(t, "backup", rec.Keys[1].Label)
	assert.Equal(t, "spare", rec.Keys[2].Label)
	for i, k := range rec.Keys {
		assert.Equal(t, i, k.Position, "position must follow the submitted order")
		assert.Equal(t, channel.StatusEnabled, k.Status)
	}
	assert.Equal(t, []byte{1}, rec.Keys[0].KeyEncrypted)
	assert.Equal(t, 10, rec.Keys[0].Weight)
}

func TestCreateChannel_RejectsEmptyKeyPool(t *testing.T) {
	db := newTestSchema(t)
	store := NewStore(db)
	ctx := context.Background()
	owner := seedUser(t, store)

	_, err := store.CreateChannel(ctx, channel.CreateParams{
		OwnerID:   owner,
		Name:      "nokeys",
		Type:      "openai",
		BaseURL:   "https://up.example.com/v1",
		Models:    []string{"gpt-4o"},
		Status:    channel.StatusEnabled,
		KeyPolicy: channel.KeyPolicy{}.Normalize(),
		Audit:     channel.AuditEntry{ActorUserID: owner, Action: "channel.create"},
	})
	assert.ErrorIs(t, err, channel.ErrNoKeys)
}

func TestUpdateChannel_SyncsKeyPool(t *testing.T) {
	db := newTestSchema(t)
	store := NewStore(db)
	ctx := context.Background()
	owner := seedUser(t, store)

	rec := createPoolChannel(t, store, owner, "sync", []channel.KeyChange{
		{Label: "keep", KeyEncrypted: []byte{1}},
		{Label: "replace", KeyEncrypted: []byte{2}},
		{Label: "drop", KeyEncrypted: []byte{3}},
	})
	keepID := rec.Keys[0].ID
	replaceID := rec.Keys[1].ID

	// Full sync: keep one secret, replace another, add a new one, drop the
	// third, and reorder so the new key comes first.
	updated, err := store.UpdateChannel(ctx, rec.ID, channel.UpdateParams{
		Keys: []channel.KeyChange{
			{Label: "added", KeyEncrypted: []byte{9}, Weight: 7},
			{ID: keepID, Label: "keep", Weight: 0},
			{ID: replaceID, Label: "replaced", KeyEncrypted: []byte{22}},
		},
		Audit: channel.AuditEntry{ActorUserID: owner, Action: "channel.update"},
	})
	require.NoError(t, err)

	require.Len(t, updated.Keys, 3)
	assert.Equal(t, "added", updated.Keys[0].Label)
	assert.Equal(t, []byte{9}, updated.Keys[0].KeyEncrypted)
	assert.Equal(t, 7, updated.Keys[0].Weight)
	assert.Equal(t, 0, updated.Keys[0].Position)

	assert.Equal(t, keepID, updated.Keys[1].ID)
	assert.Equal(t, []byte{1}, updated.Keys[1].KeyEncrypted, "an entry without a secret keeps the stored one")

	assert.Equal(t, replaceID, updated.Keys[2].ID)
	assert.Equal(t, []byte{22}, updated.Keys[2].KeyEncrypted)
	assert.Equal(t, "replaced", updated.Keys[2].Label)

	var dropped int
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT count(*) FROM channel_keys WHERE channel_id = $1 AND label = 'drop'`, rec.ID).Scan(&dropped))
	assert.Zero(t, dropped, "a key missing from the sync must be deleted")
}

func TestUpdateChannel_NilKeysLeavesPoolAlone(t *testing.T) {
	db := newTestSchema(t)
	store := NewStore(db)
	ctx := context.Background()
	owner := seedUser(t, store)

	rec := createPoolChannel(t, store, owner, "untouched", []channel.KeyChange{
		{Label: "a", KeyEncrypted: []byte{1}},
		{Label: "b", KeyEncrypted: []byte{2}},
	})

	updated, err := store.UpdateChannel(ctx, rec.ID, channel.UpdateParams{
		Name:  ptrString("untouched-renamed"),
		Audit: channel.AuditEntry{ActorUserID: owner, Action: "channel.update"},
	})
	require.NoError(t, err)
	require.Len(t, updated.Keys, 2)
	assert.Equal(t, rec.Keys[0].ID, updated.Keys[0].ID)
	assert.Equal(t, []byte{1}, updated.Keys[0].KeyEncrypted)
}

func TestUpdateChannel_RejectsEmptyKeySync(t *testing.T) {
	db := newTestSchema(t)
	store := NewStore(db)
	ctx := context.Background()
	owner := seedUser(t, store)

	rec := createPoolChannel(t, store, owner, "drain", []channel.KeyChange{
		{Label: "a", KeyEncrypted: []byte{1}},
	})

	_, err := store.UpdateChannel(ctx, rec.ID, channel.UpdateParams{
		Keys:  []channel.KeyChange{},
		Audit: channel.AuditEntry{ActorUserID: owner, Action: "channel.update"},
	})
	assert.ErrorIs(t, err, channel.ErrNoKeys)
}

func TestUpdateChannel_RejectsForeignKeyID(t *testing.T) {
	db := newTestSchema(t)
	store := NewStore(db)
	ctx := context.Background()
	owner := seedUser(t, store)

	mine := createPoolChannel(t, store, owner, "mine", []channel.KeyChange{{KeyEncrypted: []byte{1}}})
	theirs := createPoolChannel(t, store, owner, "theirs", []channel.KeyChange{{KeyEncrypted: []byte{2}}})

	_, err := store.UpdateChannel(ctx, mine.ID, channel.UpdateParams{
		Keys:  []channel.KeyChange{{ID: theirs.Keys[0].ID, KeyEncrypted: []byte{5}}},
		Audit: channel.AuditEntry{ActorUserID: owner, Action: "channel.update"},
	})
	assert.ErrorIs(t, err, channel.ErrKeyNotFound, "a key of another channel must not be movable")
}

func TestDisableChannelKey_CooldownThenReap(t *testing.T) {
	db := newTestSchema(t)
	store := NewStore(db)
	ctx := context.Background()
	owner := seedUser(t, store)

	rec := createPoolChannel(t, store, owner, "cooldown", []channel.KeyChange{
		{Label: "a", KeyEncrypted: []byte{1}},
		{Label: "b", KeyEncrypted: []byte{2}},
	})
	keyID := rec.Keys[0].ID

	channelDown, err := store.DisableChannelKey(ctx, rec.ID, keyID, 15*time.Minute,
		channel.AuditEntry{Action: "channel_key.auto_disable"})
	require.NoError(t, err)
	assert.False(t, channelDown, "one key of two must not take the channel down")

	after, err := store.GetChannel(ctx, rec.ID)
	require.NoError(t, err)
	disabled, ok := after.KeyByID(keyID)
	require.True(t, ok)
	assert.Equal(t, channel.StatusDisabled, disabled.Status)
	require.NotNil(t, disabled.DisabledAt)
	require.NotNil(t, disabled.DisabledUntil)
	assert.WithinDuration(t, time.Now().Add(15*time.Minute), *disabled.DisabledUntil, time.Minute)

	// Not yet expired: nothing to reap.
	reaped, err := store.ReapExpiredKeys(ctx)
	require.NoError(t, err)
	assert.Zero(t, reaped)

	_, err = db.ExecContext(ctx,
		`UPDATE channel_keys SET disabled_until = now() - interval '1 second' WHERE id = $1`, keyID)
	require.NoError(t, err)

	reaped, err = store.ReapExpiredKeys(ctx)
	require.NoError(t, err)
	assert.Equal(t, int64(1), reaped)

	restored, err := store.GetChannel(ctx, rec.ID)
	require.NoError(t, err)
	key, ok := restored.KeyByID(keyID)
	require.True(t, ok)
	assert.Equal(t, channel.StatusEnabled, key.Status)
	assert.Nil(t, key.DisabledAt)
	assert.Nil(t, key.DisabledUntil)
}

func TestDisableChannelKey_ZeroCooldownStaysDown(t *testing.T) {
	db := newTestSchema(t)
	store := NewStore(db)
	ctx := context.Background()
	owner := seedUser(t, store)

	rec := createPoolChannel(t, store, owner, "manual", []channel.KeyChange{
		{Label: "a", KeyEncrypted: []byte{1}},
		{Label: "b", KeyEncrypted: []byte{2}},
	})

	_, err := store.DisableChannelKey(ctx, rec.ID, rec.Keys[0].ID, 0,
		channel.AuditEntry{Action: "channel_key.auto_disable"})
	require.NoError(t, err)

	after, err := store.GetChannel(ctx, rec.ID)
	require.NoError(t, err)
	key, ok := after.KeyByID(rec.Keys[0].ID)
	require.True(t, ok)
	assert.Equal(t, channel.StatusDisabled, key.Status)
	assert.Nil(t, key.DisabledUntil, "cooldown 0 means recovery is manual")

	reaped, err := store.ReapExpiredKeys(ctx)
	require.NoError(t, err)
	assert.Zero(t, reaped)
}

func TestDisableChannelKey_IsIdempotent(t *testing.T) {
	db := newTestSchema(t)
	store := NewStore(db)
	ctx := context.Background()
	owner := seedUser(t, store)

	rec := createPoolChannel(t, store, owner, "idem", []channel.KeyChange{
		{Label: "a", KeyEncrypted: []byte{1}},
		{Label: "b", KeyEncrypted: []byte{2}},
	})
	keyID := rec.Keys[0].ID

	_, err := store.DisableChannelKey(ctx, rec.ID, keyID, 0, channel.AuditEntry{Action: "channel_key.auto_disable"})
	require.NoError(t, err)
	// Concurrent requests tripping the same key must not each write an entry.
	_, err = store.DisableChannelKey(ctx, rec.ID, keyID, 0, channel.AuditEntry{Action: "channel_key.auto_disable"})
	require.NoError(t, err)

	var audits int
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT count(*) FROM audit_logs WHERE object_type = 'channel_key'`).Scan(&audits))
	assert.Equal(t, 1, audits)
}

func TestDisableChannelKey_LastKeyTakesChannelDown(t *testing.T) {
	db := newTestSchema(t)
	store := NewStore(db)
	ctx := context.Background()
	owner := seedUser(t, store)

	rec := createPoolChannel(t, store, owner, "lastkey", []channel.KeyChange{
		{Label: "only", KeyEncrypted: []byte{1}},
	})

	channelDown, err := store.DisableChannelKey(ctx, rec.ID, rec.Keys[0].ID, 0,
		channel.AuditEntry{Action: "channel_key.auto_disable"})
	require.NoError(t, err)
	assert.True(t, channelDown)

	after, err := store.GetChannel(ctx, rec.ID)
	require.NoError(t, err)
	assert.Equal(t, channel.StatusDisabled, after.Status)

	var enabledAbilities int
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT count(*) FROM abilities WHERE channel_id = $1 AND enabled`, rec.ID).Scan(&enabledAbilities))
	assert.Zero(t, enabledAbilities, "an exhausted channel must stop being scheduled")

	// Both the key and the channel get a timeline entry.
	var actions []string
	rows, err := db.QueryContext(ctx,
		`SELECT action FROM audit_logs WHERE object_type IN ('channel_key','channel') ORDER BY id`)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var a string
		require.NoError(t, rows.Scan(&a))
		actions = append(actions, a)
	}
	require.NoError(t, rows.Err())
	assert.Contains(t, actions, "channel_key.auto_disable")
	assert.Contains(t, actions, "channel.auto_disable")
}

func TestSetChannelKeyStatus_DoesNotReenableChannel(t *testing.T) {
	db := newTestSchema(t)
	store := NewStore(db)
	ctx := context.Background()
	owner := seedUser(t, store)

	rec := createPoolChannel(t, store, owner, "recover", []channel.KeyChange{
		{Label: "only", KeyEncrypted: []byte{1}},
	})
	keyID := rec.Keys[0].ID

	channelDown, err := store.DisableChannelKey(ctx, rec.ID, keyID, 0,
		channel.AuditEntry{Action: "channel_key.auto_disable"})
	require.NoError(t, err)
	require.True(t, channelDown)

	updated, err := store.SetChannelKeyStatus(ctx, rec.ID, keyID, channel.StatusEnabled,
		channel.AuditEntry{ActorUserID: owner, Action: "channel_key.enable"})
	require.NoError(t, err)

	key, ok := updated.KeyByID(keyID)
	require.True(t, ok)
	assert.Equal(t, channel.StatusEnabled, key.Status)
	assert.Nil(t, key.DisabledAt)
	assert.Equal(t, channel.StatusDisabled, updated.Status,
		"channel recovery stays an explicit admin action")
	var enabledAbilities int
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT count(*) FROM abilities WHERE channel_id = $1 AND enabled`, rec.ID).Scan(&enabledAbilities))
	assert.Zero(t, enabledAbilities, "enabling a key must not re-enable the channel abilities")
}

func TestSetChannelKeyStatus_DisablingLastKeyDisablesChannelAndAbilities(t *testing.T) {
	db := newTestSchema(t)
	store := NewStore(db)
	ctx := context.Background()
	owner := seedUser(t, store)
	rec := createPoolChannel(t, store, owner, "manual-last-key", []channel.KeyChange{
		{Label: "only", KeyEncrypted: []byte{1}},
	})

	updated, err := store.SetChannelKeyStatus(ctx, rec.ID, rec.Keys[0].ID, channel.StatusDisabled,
		channel.AuditEntry{ActorUserID: owner, Action: "channel_key.disable"})
	require.NoError(t, err)
	assert.Equal(t, channel.StatusDisabled, updated.Status)

	var enabledAbilities int
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT count(*) FROM abilities WHERE channel_id = $1 AND enabled`, rec.ID).Scan(&enabledAbilities))
	assert.Zero(t, enabledAbilities, "an exhausted channel must stop being scheduled")
}

func TestReapExpiredKeys_DoesNotRecoverManuallyDisabledChannel(t *testing.T) {
	db := newTestSchema(t)
	store := NewStore(db)
	ctx := context.Background()
	owner := seedUser(t, store)
	rec := createPoolChannel(t, store, owner, "manual-disable-before-exhaustion", []channel.KeyChange{
		{Label: "cooling", KeyEncrypted: []byte{1}},
		{Label: "last-enabled", KeyEncrypted: []byte{2}},
	})

	_, err := store.DisableChannelKey(ctx, rec.ID, rec.Keys[0].ID, time.Minute,
		channel.AuditEntry{Action: "channel_key.auto_disable"})
	require.NoError(t, err)
	_, err = store.DisableChannel(ctx, rec.ID, channel.DisableReasonManual,
		channel.AuditEntry{ActorUserID: owner, Action: "channel.delete"})
	require.NoError(t, err)

	updated, err := store.SetChannelKeyStatus(ctx, rec.ID, rec.Keys[1].ID, channel.StatusDisabled,
		channel.AuditEntry{ActorUserID: owner, Action: "channel_key.disable"})
	require.NoError(t, err)
	assert.Equal(t, channel.DisableReasonManual, updated.DisabledReason,
		"exhausting keys must not replace the manual channel-disable reason")

	_, err = db.ExecContext(ctx,
		`UPDATE channel_keys SET disabled_until = now() - interval '1 second' WHERE id = $1`, rec.Keys[0].ID)
	require.NoError(t, err)
	reaped, err := store.ReapExpiredKeys(ctx)
	require.NoError(t, err)
	assert.Equal(t, int64(1), reaped)

	after, err := store.GetChannel(ctx, rec.ID)
	require.NoError(t, err)
	assert.Equal(t, channel.StatusDisabled, after.Status)
	assert.Equal(t, channel.DisableReasonManual, after.DisabledReason)
	key, ok := after.KeyByID(rec.Keys[0].ID)
	require.True(t, ok)
	assert.Equal(t, channel.StatusEnabled, key.Status, "the cooled key itself returns to the pool")
	var enabledAbilities int
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT count(*) FROM abilities WHERE channel_id = $1 AND enabled`, rec.ID).Scan(&enabledAbilities))
	assert.Zero(t, enabledAbilities, "reaping keys must not reactivate manually disabled abilities")
}

func TestReapExpiredKeys_DoesNotRecoverChannelAutoDisabledForFailures(t *testing.T) {
	db := newTestSchema(t)
	store := NewStore(db)
	ctx := context.Background()
	owner := seedUser(t, store)
	rec := createPoolChannel(t, store, owner, "channel-auto-disable-before-exhaustion", []channel.KeyChange{
		{Label: "cooling", KeyEncrypted: []byte{1}},
		{Label: "last-enabled", KeyEncrypted: []byte{2}},
	})

	_, err := store.DisableChannelKey(ctx, rec.ID, rec.Keys[0].ID, time.Minute,
		channel.AuditEntry{Action: "channel_key.auto_disable"})
	require.NoError(t, err)
	_, err = store.DisableChannel(ctx, rec.ID, channel.DisableReasonAuto,
		channel.AuditEntry{Action: "channel.auto_disable"})
	require.NoError(t, err)

	updated, err := store.SetChannelKeyStatus(ctx, rec.ID, rec.Keys[1].ID, channel.StatusDisabled,
		channel.AuditEntry{ActorUserID: owner, Action: "channel_key.disable"})
	require.NoError(t, err)
	assert.Equal(t, channel.DisableReasonAuto, updated.DisabledReason,
		"key exhaustion must not replace the channel-level auto-disable reason")

	_, err = db.ExecContext(ctx,
		`UPDATE channel_keys SET disabled_until = now() - interval '1 second' WHERE id = $1`, rec.Keys[0].ID)
	require.NoError(t, err)
	_, err = store.ReapExpiredKeys(ctx)
	require.NoError(t, err)

	after, err := store.GetChannel(ctx, rec.ID)
	require.NoError(t, err)
	assert.Equal(t, channel.StatusDisabled, after.Status)
	assert.Equal(t, channel.DisableReasonAuto, after.DisabledReason)
	var enabledAbilities int
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT count(*) FROM abilities WHERE channel_id = $1 AND enabled`, rec.ID).Scan(&enabledAbilities))
	assert.Zero(t, enabledAbilities, "key recovery must not reactivate channel-level auto-disabled abilities")
}

func TestReapExpiredKeys_RecoversKeysExhaustedChannel(t *testing.T) {
	db := newTestSchema(t)
	store := NewStore(db)
	ctx := context.Background()
	owner := seedUser(t, store)
	rec := createPoolChannel(t, store, owner, "recover-exhausted", []channel.KeyChange{
		{Label: "only", KeyEncrypted: []byte{1}},
	})

	channelDown, err := store.DisableChannelKey(ctx, rec.ID, rec.Keys[0].ID, time.Minute,
		channel.AuditEntry{Action: "channel_key.auto_disable"})
	require.NoError(t, err)
	require.True(t, channelDown)

	afterDisable, err := store.GetChannel(ctx, rec.ID)
	require.NoError(t, err)
	assert.Equal(t, channel.DisableReasonKeysExhausted, afterDisable.DisabledReason)

	_, err = db.ExecContext(ctx,
		`UPDATE channel_keys SET disabled_until = now() - interval '1 second' WHERE id = $1`, rec.Keys[0].ID)
	require.NoError(t, err)
	reaped, err := store.ReapExpiredKeys(ctx)
	require.NoError(t, err)
	assert.Equal(t, int64(1), reaped)

	restored, err := store.GetChannel(ctx, rec.ID)
	require.NoError(t, err)
	assert.Equal(t, channel.StatusEnabled, restored.Status)
	assert.Empty(t, restored.DisabledReason)
	var enabledAbilities int
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT count(*) FROM abilities WHERE channel_id = $1 AND enabled`, rec.ID).Scan(&enabledAbilities))
	assert.Equal(t, 1, enabledAbilities, "recovery must restore channel routing abilities")
}

func TestSetChannelKeyStatus_UnknownKey(t *testing.T) {
	db := newTestSchema(t)
	store := NewStore(db)
	ctx := context.Background()
	owner := seedUser(t, store)

	rec := createPoolChannel(t, store, owner, "nokey", []channel.KeyChange{{KeyEncrypted: []byte{1}}})

	_, err := store.SetChannelKeyStatus(ctx, rec.ID, rec.Keys[0].ID+9999, channel.StatusDisabled,
		channel.AuditEntry{ActorUserID: owner, Action: "channel_key.disable"})
	assert.ErrorIs(t, err, channel.ErrKeyNotFound)
}

func TestListChannelKeys_GroupsByChannel(t *testing.T) {
	db := newTestSchema(t)
	store := NewStore(db)
	ctx := context.Background()
	owner := seedUser(t, store)

	a := createPoolChannel(t, store, owner, "list-a", []channel.KeyChange{
		{KeyEncrypted: []byte{1}}, {KeyEncrypted: []byte{2}},
	})
	b := createPoolChannel(t, store, owner, "list-b", []channel.KeyChange{
		{KeyEncrypted: []byte{3}},
	})

	grouped, err := store.ListChannelKeys(ctx)
	require.NoError(t, err)
	assert.Len(t, grouped[a.ID], 2)
	assert.Len(t, grouped[b.ID], 1)
	assert.Equal(t, []byte{3}, grouped[b.ID][0].KeyEncrypted)
}

// expireCooldown moves a key's cooldown into the past so the next reap sees it.
func expireCooldown(t *testing.T, db *sql.DB, channelID int64) {
	t.Helper()
	_, err := db.ExecContext(context.Background(),
		`UPDATE channel_keys SET disabled_until = now() - interval '1 second' WHERE channel_id = $1`, channelID)
	require.NoError(t, err)
}

func enabledAbilityCount(t *testing.T, db *sql.DB, channelID int64) int {
	t.Helper()
	var n int
	require.NoError(t, db.QueryRowContext(context.Background(),
		`SELECT count(*) FROM abilities WHERE channel_id = $1 AND enabled`, channelID).Scan(&n))
	return n
}

func TestReapExpiredKeys_RestoresExhaustedChannel(t *testing.T) {
	db := newTestSchema(t)
	store := NewStore(db)
	ctx := context.Background()
	owner := seedUser(t, store)

	rec := createPoolChannel(t, store, owner, "revive", []channel.KeyChange{{KeyEncrypted: []byte{1}}})
	down, err := store.DisableChannelKey(ctx, rec.ID, rec.Keys[0].ID, 15*time.Minute,
		channel.AuditEntry{Action: "channel_key.auto_disable"})
	require.NoError(t, err)
	require.True(t, down)

	expireCooldown(t, db, rec.ID)
	reaped, err := store.ReapExpiredKeys(ctx)
	require.NoError(t, err)
	assert.Equal(t, int64(1), reaped)

	after, err := store.GetChannel(ctx, rec.ID)
	require.NoError(t, err)
	assert.Equal(t, channel.StatusEnabled, after.Status,
		"a channel that went down only because its pool ran dry must come back with its keys")
	assert.Empty(t, after.DisabledReason)
	assert.Equal(t, 1, enabledAbilityCount(t, db, rec.ID), "abilities must be routable again")

	var audits int
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT count(*) FROM audit_logs WHERE action = 'channel.auto_enable' AND object_id = $1`,
		strconv.FormatInt(rec.ID, 10)).Scan(&audits))
	assert.Equal(t, 1, audits)
}

func TestReapExpiredKeys_LeavesManualDisableAlone(t *testing.T) {
	db := newTestSchema(t)
	store := NewStore(db)
	ctx := context.Background()
	owner := seedUser(t, store)

	rec := createPoolChannel(t, store, owner, "manual-off", []channel.KeyChange{
		{KeyEncrypted: []byte{1}}, {KeyEncrypted: []byte{2}},
	})
	// One key goes into cooldown while the other still serves, so the channel is
	// still up when the admin turns it off by hand.
	_, err := store.DisableChannelKey(ctx, rec.ID, rec.Keys[0].ID, 15*time.Minute,
		channel.AuditEntry{Action: "channel_key.auto_disable"})
	require.NoError(t, err)

	_, err = store.UpdateChannel(ctx, rec.ID, channel.UpdateParams{
		Status: ptrInt(channel.StatusDisabled),
		Audit:  channel.AuditEntry{ActorUserID: owner, Action: "channel.update"},
	})
	require.NoError(t, err)

	expireCooldown(t, db, rec.ID)
	_, err = store.ReapExpiredKeys(ctx)
	require.NoError(t, err)

	after, err := store.GetChannel(ctx, rec.ID)
	require.NoError(t, err)
	key, ok := after.KeyByID(rec.Keys[0].ID)
	require.True(t, ok)
	assert.Equal(t, channel.StatusEnabled, key.Status, "the key itself still returns to the pool")
	assert.Equal(t, channel.StatusDisabled, after.Status,
		"an admin-disabled channel must never resurrect itself")
	assert.Equal(t, channel.DisableReasonManual, after.DisabledReason)
	assert.Zero(t, enabledAbilityCount(t, db, rec.ID))
}

func TestReapExpiredKeys_LeavesChannelAutoDisableAlone(t *testing.T) {
	db := newTestSchema(t)
	store := NewStore(db)
	ctx := context.Background()
	owner := seedUser(t, store)

	rec := createPoolChannel(t, store, owner, "auto-off", []channel.KeyChange{{KeyEncrypted: []byte{1}}})
	_, err := store.DisableChannelKey(ctx, rec.ID, rec.Keys[0].ID, 15*time.Minute,
		channel.AuditEntry{Action: "channel_key.auto_disable"})
	require.NoError(t, err)

	// The channel-level policy then takes it down for its own reason.
	_, err = store.DisableChannel(ctx, rec.ID, channel.DisableReasonAuto,
		channel.AuditEntry{Action: "channel.auto_disable"})
	require.NoError(t, err)

	expireCooldown(t, db, rec.ID)
	_, err = store.ReapExpiredKeys(ctx)
	require.NoError(t, err)

	after, err := store.GetChannel(ctx, rec.ID)
	require.NoError(t, err)
	assert.Equal(t, channel.StatusDisabled, after.Status,
		"channel-level auto-disable keeps its manual-recovery semantics")
	assert.Equal(t, channel.DisableReasonAuto, after.DisabledReason)
}

func TestReapExpiredKeys_ManualKeyEnableDoesNotRestoreChannel(t *testing.T) {
	db := newTestSchema(t)
	store := NewStore(db)
	ctx := context.Background()
	owner := seedUser(t, store)

	rec := createPoolChannel(t, store, owner, "manual-key", []channel.KeyChange{{KeyEncrypted: []byte{1}}})
	_, err := store.DisableChannelKey(ctx, rec.ID, rec.Keys[0].ID, 15*time.Minute,
		channel.AuditEntry{Action: "channel_key.auto_disable"})
	require.NoError(t, err)

	_, err = store.SetChannelKeyStatus(ctx, rec.ID, rec.Keys[0].ID, channel.StatusEnabled,
		channel.AuditEntry{ActorUserID: owner, Action: "channel_key.enable"})
	require.NoError(t, err)

	// Nothing left to reap, so the channel must stay as the admin left it.
	reaped, err := store.ReapExpiredKeys(ctx)
	require.NoError(t, err)
	assert.Zero(t, reaped)

	after, err := store.GetChannel(ctx, rec.ID)
	require.NoError(t, err)
	assert.Equal(t, channel.StatusDisabled, after.Status,
		"re-enabling a key by hand is not a channel recovery")
}

func TestReapExpiredKeys_HealthyChannelUntouched(t *testing.T) {
	db := newTestSchema(t)
	store := NewStore(db)
	ctx := context.Background()
	owner := seedUser(t, store)

	rec := createPoolChannel(t, store, owner, "healthy", []channel.KeyChange{
		{KeyEncrypted: []byte{1}}, {KeyEncrypted: []byte{2}},
	})
	down, err := store.DisableChannelKey(ctx, rec.ID, rec.Keys[0].ID, 15*time.Minute,
		channel.AuditEntry{Action: "channel_key.auto_disable"})
	require.NoError(t, err)
	require.False(t, down, "one key of two leaves the channel up")

	expireCooldown(t, db, rec.ID)
	reaped, err := store.ReapExpiredKeys(ctx)
	require.NoError(t, err)
	assert.Equal(t, int64(1), reaped)

	after, err := store.GetChannel(ctx, rec.ID)
	require.NoError(t, err)
	assert.Equal(t, channel.StatusEnabled, after.Status)

	var audits int
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT count(*) FROM audit_logs WHERE action = 'channel.auto_enable'`).Scan(&audits))
	assert.Zero(t, audits, "a channel that never went down needs no restoration entry")
}

// A full sync is the third way the last usable key can disappear, so it needs
// the same closing check as the two disable paths.
func TestUpdateChannel_SyncDrainingUsablePoolDisablesChannel(t *testing.T) {
	db := newTestSchema(t)
	store := NewStore(db)
	ctx := context.Background()
	owner := seedUser(t, store)

	rec := createPoolChannel(t, store, owner, "drain-sync", []channel.KeyChange{
		{Label: "a", KeyEncrypted: []byte{1}},
		{Label: "b", KeyEncrypted: []byte{2}},
	})
	_, err := store.SetChannelKeyStatus(ctx, rec.ID, rec.Keys[1].ID, channel.StatusDisabled,
		channel.AuditEntry{ActorUserID: owner, Action: "channel_key.disable"})
	require.NoError(t, err)

	// Keep only the disabled key: reachable from the panel by deleting the
	// enabled row and saving.
	updated, err := store.UpdateChannel(ctx, rec.ID, channel.UpdateParams{
		Keys:  []channel.KeyChange{{ID: rec.Keys[1].ID, Label: "b"}},
		Audit: channel.AuditEntry{ActorUserID: owner, Action: "channel.update"},
	})
	require.NoError(t, err)
	assert.Equal(t, channel.StatusDisabled, updated.Status,
		"an enabled channel with no usable key must not report itself up")
	assert.Equal(t, channel.DisableReasonKeysExhausted, updated.DisabledReason)
	assert.Zero(t, enabledAbilityCount(t, db, rec.ID))
}

// The panel form submits status on every save, so re-sending the value a
// channel already has must not be treated as a fresh disable decision.
func TestUpdateChannel_UnchangedStatusKeepsCooldownRecovery(t *testing.T) {
	db := newTestSchema(t)
	store := NewStore(db)
	ctx := context.Background()
	owner := seedUser(t, store)

	rec := createPoolChannel(t, store, owner, "resend-status", []channel.KeyChange{{KeyEncrypted: []byte{1}}})
	_, err := store.DisableChannelKey(ctx, rec.ID, rec.Keys[0].ID, 15*time.Minute,
		channel.AuditEntry{Action: "channel_key.auto_disable"})
	require.NoError(t, err)

	// Editing something unrelated still sends status=2.
	updated, err := store.UpdateChannel(ctx, rec.ID, channel.UpdateParams{
		Status: ptrInt(channel.StatusDisabled),
		Name:   ptrString("resend-status-renamed"),
		Audit:  channel.AuditEntry{ActorUserID: owner, Action: "channel.update"},
	})
	require.NoError(t, err)
	assert.Equal(t, channel.DisableReasonKeysExhausted, updated.DisabledReason,
		"an unchanged status must not cancel cooldown recovery")

	expireCooldown(t, db, rec.ID)
	_, err = store.ReapExpiredKeys(ctx)
	require.NoError(t, err)

	after, err := store.GetChannel(ctx, rec.ID)
	require.NoError(t, err)
	assert.Equal(t, channel.StatusEnabled, after.Status, "self-healing must survive an unrelated edit")
}

// A genuine enabled -> disabled transition still marks the reason manual.
func TestUpdateChannel_DisablingEnabledChannelMarksManual(t *testing.T) {
	db := newTestSchema(t)
	store := NewStore(db)
	ctx := context.Background()
	owner := seedUser(t, store)

	rec := createPoolChannel(t, store, owner, "turn-off", []channel.KeyChange{{KeyEncrypted: []byte{1}}})
	updated, err := store.UpdateChannel(ctx, rec.ID, channel.UpdateParams{
		Status: ptrInt(channel.StatusDisabled),
		Audit:  channel.AuditEntry{ActorUserID: owner, Action: "channel.update"},
	})
	require.NoError(t, err)
	assert.Equal(t, channel.DisableReasonManual, updated.DisabledReason)
	assert.Equal(t, channel.StatusDisabled, updated.Status)
}
