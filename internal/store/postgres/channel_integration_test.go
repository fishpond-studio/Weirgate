package postgres

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/fishpond-studio/Weirgate/internal/auth"
	"github.com/fishpond-studio/Weirgate/internal/channel"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func seedUser(t *testing.T, store *Store) int64 {
	t.Helper()
	u, _, err := store.UpsertOIDCUser(context.Background(), auth.OIDCIdentity{
		Issuer: "https://idp.test", Subject: "owner-1", Email: "owner@example.com", Name: "Owner",
	})
	require.NoError(t, err)
	return u.ID
}

func createTestChannel(t *testing.T, store *Store, ownerID int64, name string, models []string) *channel.Record {
	t.Helper()
	rec, err := store.CreateChannel(context.Background(), channel.CreateParams{
		OwnerID:      ownerID,
		Name:         name,
		Type:         "openai",
		BaseURL:      "https://up.example.com/v1",
		Keys:         []channel.KeyChange{{KeyEncrypted: []byte{1, 2, 3}}},
		Models:       models,
		ModelMapping: map[string]string{"gpt-4o": "gpt-4o-2024-08-06"},
		Priority:     10,
		Weight:       100,
		Status:       channel.StatusEnabled,
		Audit:        channel.AuditEntry{ActorUserID: ownerID, Action: "channel.create"},
	})
	require.NoError(t, err)
	return rec
}

func TestCreateChannel_WritesAbilities(t *testing.T) {
	db := newTestSchema(t)
	store := NewStore(db)
	ctx := context.Background()
	owner := seedUser(t, store)

	rec := createTestChannel(t, store, owner, "primary", []string{"gpt-4o", "gpt-4o-mini"})

	var count int
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT count(*) FROM abilities WHERE channel_id = $1 AND enabled`, rec.ID).Scan(&count))
	assert.Equal(t, 2, count)

	// Abilities carry the channel's priority and weight.
	var priority int64
	var weight int
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT priority, weight FROM abilities WHERE channel_id = $1 AND model = 'gpt-4o'`, rec.ID).
		Scan(&priority, &weight))
	assert.Equal(t, int64(10), priority)
	assert.Equal(t, 100, weight)
}

func TestCreateChannel_RecordsAudit(t *testing.T) {
	db := newTestSchema(t)
	store := NewStore(db)
	owner := seedUser(t, store)

	_ = createTestChannel(t, store, owner, "audited", []string{"gpt-4o"})

	var action, objectType string
	var after []byte
	require.NoError(t, db.QueryRow(`SELECT action, object_type, after FROM audit_logs ORDER BY id DESC LIMIT 1`).
		Scan(&action, &objectType, &after))

	assert.Equal(t, "channel.create", action)
	assert.Equal(t, "channel", objectType)
	assert.NotContains(t, string(after), "sk-", "audit must never contain the API key")
}

func TestCreateChannel_DuplicateNameRejected(t *testing.T) {
	db := newTestSchema(t)
	store := NewStore(db)
	owner := seedUser(t, store)

	createTestChannel(t, store, owner, "dup", []string{"gpt-4o"})

	_, err := store.CreateChannel(context.Background(), channel.CreateParams{
		OwnerID: owner, Name: "dup", Type: "openai",
		BaseURL: "https://up.example.com/v1", Keys: []channel.KeyChange{{KeyEncrypted: []byte{1}}},
		Models: []string{"gpt-4o"}, Status: channel.StatusEnabled,
	})
	require.ErrorIs(t, err, channel.ErrNameTaken)
}

func TestUpdateChannel_SyncsAbilities(t *testing.T) {
	db := newTestSchema(t)
	store := NewStore(db)
	ctx := context.Background()
	owner := seedUser(t, store)

	rec := createTestChannel(t, store, owner, "sync", []string{"gpt-4o", "gpt-4o-mini"})

	newModels := []string{"gpt-4o", "claude-sonnet"}
	updated, err := store.UpdateChannel(ctx, rec.ID, channel.UpdateParams{
		Models:   newModels,
		Priority: ptrInt64(5),
		Weight:   ptrInt(50),
		Audit:    channel.AuditEntry{ActorUserID: owner, Action: "channel.update"},
	})
	require.NoError(t, err)
	assert.ElementsMatch(t, newModels, updated.Models)

	var abilities []string
	rows, err := db.QueryContext(ctx, `SELECT model FROM abilities WHERE channel_id = $1 ORDER BY model`, rec.ID)
	require.NoError(t, err)
	defer rows.Close()
	for rows.Next() {
		var m string
		require.NoError(t, rows.Scan(&m))
		abilities = append(abilities, m)
	}
	require.NoError(t, rows.Err())

	assert.ElementsMatch(t, newModels, abilities, "removed models must be pruned from abilities")
}

func TestUpdateChannel_KeepsKeyWhenEmpty(t *testing.T) {
	db := newTestSchema(t)
	store := NewStore(db)
	ctx := context.Background()
	owner := seedUser(t, store)

	rec := createTestChannel(t, store, owner, "keepkey", []string{"gpt-4o"})
	originalKey := append([]byte(nil), rec.PrimaryKeyEncrypted()...)

	_, err := store.UpdateChannel(ctx, rec.ID, channel.UpdateParams{
		Name:  ptrString("keepkey-renamed"),
		Audit: channel.AuditEntry{ActorUserID: owner, Action: "channel.update"},
	})
	require.NoError(t, err)

	var key []byte
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT key_enc FROM channel_keys WHERE channel_id = $1`, rec.ID).Scan(&key))
	assert.Equal(t, originalKey, key, "an update without a new key must keep the stored key")
}

func TestDisableChannel_SoftDeletes(t *testing.T) {
	db := newTestSchema(t)
	store := NewStore(db)
	ctx := context.Background()
	owner := seedUser(t, store)

	rec := createTestChannel(t, store, owner, "to-disable", []string{"gpt-4o"})

	updated, err := store.DisableChannel(ctx, rec.ID, channel.DisableReasonManual, channel.AuditEntry{
		ActorUserID: owner, Action: "channel.delete",
	})
	require.NoError(t, err)
	assert.Equal(t, channel.StatusDisabled, updated.Status)

	// The row stays for usage history.
	var status int
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT status FROM channels WHERE id = $1`, rec.ID).Scan(&status))
	assert.Equal(t, channel.StatusDisabled, status)

	var enabled bool
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT enabled FROM abilities WHERE channel_id = $1`, rec.ID).Scan(&enabled))
	assert.False(t, enabled)
}

func TestListRecords_Filters(t *testing.T) {
	db := newTestSchema(t)
	store := NewStore(db)
	ctx := context.Background()
	owner := seedUser(t, store)

	createTestChannel(t, store, owner, "a", []string{"gpt-4o"})
	createTestChannel(t, store, owner, "b", []string{"claude-sonnet"})

	recs, total, err := store.ListRecords(ctx, channel.Filter{Model: "gpt-4o"})
	require.NoError(t, err)
	assert.Equal(t, int64(1), total)
	require.Len(t, recs, 1)
	assert.Equal(t, "a", recs[0].Name)

	recs, total, err = store.ListRecords(ctx, channel.Filter{})
	require.NoError(t, err)
	assert.Equal(t, int64(2), total)
	assert.Len(t, recs, 2)
}

func TestListEnabledAbilitiesAndRules(t *testing.T) {
	db := newTestSchema(t)
	store := NewStore(db)
	ctx := context.Background()
	owner := seedUser(t, store)

	rec := createTestChannel(t, store, owner, "cached", []string{"gpt-4o"})

	_, err := store.CreateRule(ctx, rec.ID, owner, channel.RuleReject,
		json.RawMessage(`{"status_code":503}`), true, channel.AuditEntry{ActorUserID: owner, Action: "rule.create"})
	require.NoError(t, err)

	abilities, err := store.ListEnabledAbilities(ctx)
	require.NoError(t, err)
	assert.Equal(t, []string{"gpt-4o"}, abilities[rec.ID])

	rules, err := store.ListEnabledRules(ctx)
	require.NoError(t, err)
	require.Len(t, rules[rec.ID], 1)
	assert.Equal(t, channel.RuleReject, rules[rec.ID][0].Type)
}

func TestRuleLifecycle(t *testing.T) {
	db := newTestSchema(t)
	store := NewStore(db)
	ctx := context.Background()
	owner := seedUser(t, store)
	ch := createTestChannel(t, store, owner, "rules", []string{"gpt-4o"})

	rule, err := store.CreateRule(ctx, ch.ID, owner, channel.RuleConcurrency,
		json.RawMessage(`{"limit":8,"action":"queue"}`), true,
		channel.AuditEntry{ActorUserID: owner, Action: "rule.create"})
	require.NoError(t, err)

	disabled := false
	updated, err := store.UpdateRule(ctx, rule.ID, nil, &disabled,
		channel.AuditEntry{ActorUserID: owner, Action: "rule.update"})
	require.NoError(t, err)
	assert.False(t, updated.Enabled)
	assert.JSONEq(t, `{"limit":8,"action":"queue"}`, string(updated.Config), "nil config must keep the old value")

	channelID, err := store.DeleteRule(ctx, rule.ID, channel.AuditEntry{ActorUserID: owner, Action: "rule.delete"})
	require.NoError(t, err)
	assert.Equal(t, ch.ID, channelID)

	_, err = store.RuleByID(ctx, rule.ID)
	require.ErrorIs(t, err, channel.ErrRuleNotFound)
}

func TestRuleAuditWritten(t *testing.T) {
	db := newTestSchema(t)
	store := NewStore(db)
	ctx := context.Background()
	owner := seedUser(t, store)
	ch := createTestChannel(t, store, owner, "audited-rule", []string{"gpt-4o"})

	_, err := store.CreateRule(ctx, ch.ID, owner, channel.RuleReject,
		json.RawMessage(`{"message":"down"}`), true,
		channel.AuditEntry{ActorUserID: owner, Action: "rule.create"})
	require.NoError(t, err)

	var count int
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT count(*) FROM audit_logs WHERE object_type = 'rule' AND action = 'rule.create'`).Scan(&count))
	assert.Equal(t, 1, count)
}

func ptrInt64(v int64) *int64    { return &v }
func ptrInt(v int) *int          { return &v }
func ptrString(v string) *string { return &v }

func TestChannelAutoDisable_RoundTrip(t *testing.T) {
	db := newTestSchema(t)
	store := NewStore(db)
	ctx := context.Background()
	owner := seedUser(t, store)

	ad := channel.AutoDisable{
		Enabled:        true,
		Threshold:      4,
		LatencySeconds: 2.5,
		StatusCodes:    []int{429, 503},
		Keywords:       []string{"quota", "billing"},
	}
	rec, err := store.CreateChannel(ctx, channel.CreateParams{
		OwnerID: owner, Name: "ad-roundtrip", Type: "openai", BaseURL: "https://up.example.com/v1",
		Keys: []channel.KeyChange{{KeyEncrypted: []byte{1}}}, Models: []string{"m"}, Status: channel.StatusEnabled,
		AutoDisable: ad,
		Audit:       channel.AuditEntry{ActorUserID: owner, Action: "channel.create"},
	})
	require.NoError(t, err)

	got, err := store.GetChannel(ctx, rec.ID)
	require.NoError(t, err)
	assert.Equal(t, ad, got.AutoDisable)

	updated, err := store.UpdateChannel(ctx, rec.ID, channel.UpdateParams{
		AutoDisable: &channel.AutoDisable{Enabled: false, Threshold: 9},
		Audit:       channel.AuditEntry{ActorUserID: owner, Action: "channel.update"},
	})
	require.NoError(t, err)
	assert.False(t, updated.AutoDisable.Enabled)
	assert.Equal(t, 9, updated.AutoDisable.Threshold)
	assert.Empty(t, updated.AutoDisable.StatusCodes)

	// Defaults apply when the policy is omitted at creation.
	plain := createTestChannel(t, store, owner, "ad-defaults", []string{"m"})
	assert.False(t, plain.AutoDisable.Enabled)
	assert.Equal(t, 5, plain.AutoDisable.Threshold)
	assert.NotNil(t, plain.AutoDisable.StatusCodes)
	assert.NotNil(t, plain.AutoDisable.Keywords)
}

func TestChannelProxy_RoundTripAndClear(t *testing.T) {
	db := newTestSchema(t)
	store := NewStore(db)
	ctx := context.Background()
	owner := seedUser(t, store)

	rec, err := store.CreateChannel(ctx, channel.CreateParams{
		OwnerID: owner, Name: "proxy-rt", Type: "openai", BaseURL: "https://up.example.com/v1",
		Keys: []channel.KeyChange{{KeyEncrypted: []byte{1}}}, Models: []string{"m"}, Status: channel.StatusEnabled,
		ProxyURLEnc: []byte{9, 9, 9},
		Audit:       channel.AuditEntry{ActorUserID: owner, Action: "channel.create"},
	})
	require.NoError(t, err)

	got, err := store.GetChannel(ctx, rec.ID)
	require.NoError(t, err)
	assert.Equal(t, []byte{9, 9, 9}, got.ProxyURLEnc)

	// nil keeps the existing proxy on update.
	kept, err := store.UpdateChannel(ctx, rec.ID, channel.UpdateParams{
		Audit: channel.AuditEntry{ActorUserID: owner, Action: "channel.update"},
	})
	require.NoError(t, err)
	assert.Equal(t, []byte{9, 9, 9}, kept.ProxyURLEnc)

	// Empty (non-nil) clears it.
	cleared, err := store.UpdateChannel(ctx, rec.ID, channel.UpdateParams{
		ProxyURLEnc: []byte{},
		Audit:       channel.AuditEntry{ActorUserID: owner, Action: "channel.update"},
	})
	require.NoError(t, err)
	assert.Empty(t, cleared.ProxyURLEnc)
}
