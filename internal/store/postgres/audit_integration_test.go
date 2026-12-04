package postgres

import (
	"context"
	"encoding/json"
	"strconv"
	"testing"
	"time"

	"github.com/fishpond-studio/Weirgate/internal/auth"
	"github.com/fishpond-studio/Weirgate/internal/channel"
	"github.com/fishpond-studio/Weirgate/internal/cryptox"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func seedAuditRows(t *testing.T, store *Store) (*auth.User, *auth.User) {
	t.Helper()
	ctx := context.Background()
	admin := seedManagedUser(t, store, "admin-1", auth.RoleAdmin, 1)
	user := seedManagedUser(t, store, "user-1", auth.RoleUser, 1)

	_, hash, err := cryptox.GenerateToken()
	require.NoError(t, err)
	_, err = store.CreateTokenWithAudit(ctx, user.ID, hash, "k", nil, 0,
		channel.AuditEntry{ActorUserID: admin.ID, Action: "token.create", IP: "127.0.0.1"})
	require.NoError(t, err)

	_, err = store.SetUserRoleWithAudit(ctx, user.ID, auth.RoleAdmin,
		channel.AuditEntry{ActorUserID: admin.ID, Action: "user.role"})
	require.NoError(t, err)

	require.NoError(t, store.UpsertSettingWithAudit(ctx, "relay.max_retries", json.RawMessage(`3`), user.ID,
		channel.AuditEntry{ActorUserID: user.ID, Action: "setting.update"}))
	return admin, user
}

func TestListAuditLogs_AllNewestFirst(t *testing.T) {
	db := newTestSchema(t)
	store := NewStore(db)
	ctx := context.Background()
	seedAuditRows(t, store)

	infos, total, err := store.ListAuditLogs(ctx, channel.AuditFilter{})
	require.NoError(t, err)
	assert.EqualValues(t, 3, total)
	require.Len(t, infos, 3)
	assert.Equal(t, "setting.update", infos[0].Action)
	assert.Equal(t, "user.role", infos[1].Action)
	assert.Equal(t, "token.create", infos[2].Action)
	assert.Equal(t, "127.0.0.1", infos[2].IP)
	assert.Greater(t, infos[0].ID, infos[2].ID)
}

func TestListAuditLogs_Filters(t *testing.T) {
	db := newTestSchema(t)
	store := NewStore(db)
	ctx := context.Background()
	_, user := seedAuditRows(t, store)

	infos, total, err := store.ListAuditLogs(ctx, channel.AuditFilter{ObjectType: "token"})
	require.NoError(t, err)
	assert.EqualValues(t, 1, total)
	require.Len(t, infos, 1)
	assert.Equal(t, "token.create", infos[0].Action)
	assert.Equal(t, "token", infos[0].ObjectType)

	infos, total, err = store.ListAuditLogs(ctx, channel.AuditFilter{ActorUserID: &user.ID})
	require.NoError(t, err)
	assert.EqualValues(t, 1, total)
	require.Len(t, infos, 1)
	assert.Equal(t, "setting.update", infos[0].Action)
	require.NotNil(t, infos[0].ActorUserID)
	assert.Equal(t, user.ID, *infos[0].ActorUserID)

	infos, total, err = store.ListAuditLogs(ctx, channel.AuditFilter{ObjectType: "user", ObjectID: strconv.FormatInt(user.ID, 10)})
	require.NoError(t, err)
	assert.EqualValues(t, 1, total)
	require.Len(t, infos, 1)
	assert.Equal(t, "user.role", infos[0].Action)
}

func TestListAuditLogs_TimeWindowAndPagination(t *testing.T) {
	db := newTestSchema(t)
	store := NewStore(db)
	ctx := context.Background()
	seedAuditRows(t, store)

	start := time.Now().Add(-time.Hour)
	end := time.Now().Add(time.Hour)
	_, total, err := store.ListAuditLogs(ctx, channel.AuditFilter{Start: &start, End: &end})
	require.NoError(t, err)
	assert.EqualValues(t, 3, total)

	past := time.Now().Add(-30 * time.Minute)
	_, total, err = store.ListAuditLogs(ctx, channel.AuditFilter{End: &past})
	require.NoError(t, err)
	assert.EqualValues(t, 0, total)

	page1, total, err := store.ListAuditLogs(ctx, channel.AuditFilter{Page: 1, Size: 2})
	require.NoError(t, err)
	assert.EqualValues(t, 3, total)
	require.Len(t, page1, 2)
	page2, total, err := store.ListAuditLogs(ctx, channel.AuditFilter{Page: 2, Size: 2})
	require.NoError(t, err)
	assert.EqualValues(t, 3, total)
	require.Len(t, page2, 1)
	assert.Equal(t, "token.create", page2[0].Action)
}

func TestListAuditLogs_RedactedPayloads(t *testing.T) {
	db := newTestSchema(t)
	store := NewStore(db)
	ctx := context.Background()
	seedAuditRows(t, store)

	infos, _, err := store.ListAuditLogs(ctx, channel.AuditFilter{ObjectType: "token"})
	require.NoError(t, err)
	require.Len(t, infos, 1)
	require.NotNil(t, infos[0].After)
	var after map[string]any
	require.NoError(t, json.Unmarshal(infos[0].After, &after))
	assert.Equal(t, "k", after["name"])
	assert.NotContains(t, string(infos[0].After), "key_hash")

	infos, _, err = store.ListAuditLogs(ctx, channel.AuditFilter{ObjectType: "setting"})
	require.NoError(t, err)
	require.Len(t, infos, 1)
	assert.Nil(t, infos[0].Before, "first setting write has no previous value")
	require.NoError(t, json.Unmarshal(infos[0].After, &after))
	assert.EqualValues(t, 3, after["value"])
}
