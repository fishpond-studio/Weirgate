package postgres

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/fishpond-studio/Weirgate/internal/auth"
	"github.com/fishpond-studio/Weirgate/internal/channel"
	"github.com/fishpond-studio/Weirgate/internal/cryptox"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func seedTokenUser(t *testing.T, s *Store, subject string) *auth.User {
	t.Helper()
	u, _, err := s.UpsertOIDCUser(context.Background(), auth.OIDCIdentity{
		Issuer: "https://idp.test", Subject: subject, Name: subject,
	})
	require.NoError(t, err)
	return u
}

func TestCreateTokenWithAudit(t *testing.T) {
	db := newTestSchema(t)
	store := NewStore(db)
	ctx := context.Background()
	u := seedTokenUser(t, store, "sub-1")

	plain, hash, err := cryptox.GenerateToken()
	require.NoError(t, err)
	expiry := time.Now().Add(24 * time.Hour).UTC().Truncate(time.Second)

	id, err := store.CreateTokenWithAudit(ctx, u.ID, hash, "prod", &expiry, 0, channel.AuditEntry{
		ActorUserID: u.ID, Action: "token.create", IP: "127.0.0.1",
	})
	require.NoError(t, err)
	assert.Positive(t, id)

	// Only the hash is stored.
	var stored string
	require.NoError(t, db.QueryRowContext(ctx, `SELECT key_hash FROM tokens WHERE id = $1`, id).Scan(&stored))
	assert.Equal(t, hash, stored)
	assert.NotContains(t, stored, plain)

	// The audit row lands in the same transaction, redacted.
	var action, objectType, objectID string
	var after []byte
	require.NoError(t, db.QueryRowContext(ctx, `
		SELECT action, object_type, object_id, after FROM audit_logs`).Scan(&action, &objectType, &objectID, &after))
	assert.Equal(t, "token.create", action)
	assert.Equal(t, "token", objectType)
	assert.NotContains(t, string(after), hash)
	assert.NotContains(t, string(after), plain)

	// The token authenticates.
	rec, err := store.FindTokenByHash(ctx, hash)
	require.NoError(t, err)
	require.NotNil(t, rec)
	assert.Equal(t, id, rec.TokenID)
}

func TestCreateTokenWithAudit_UnknownOrDisabledUser(t *testing.T) {
	db := newTestSchema(t)
	store := NewStore(db)
	ctx := context.Background()

	_, err := store.CreateTokenWithAudit(ctx, 999, "hash", "k", nil, 0, channel.AuditEntry{ActorUserID: 1, Action: "token.create"})
	assert.ErrorIs(t, err, auth.ErrUserNotFound)

	u := seedTokenUser(t, store, "sub-1")
	require.NoError(t, store.SetUserStatus(ctx, u.ID, 2))
	_, err = store.CreateTokenWithAudit(ctx, u.ID, "hash", "k", nil, 0, channel.AuditEntry{ActorUserID: 1, Action: "token.create"})
	assert.ErrorIs(t, err, auth.ErrUserNotFound)

	var count int
	require.NoError(t, db.QueryRowContext(ctx, `SELECT count(*) FROM audit_logs`).Scan(&count))
	assert.Equal(t, 0, count, "rejected creates must not write audit rows")
}

func TestListTokens_PerUserNewestFirst(t *testing.T) {
	db := newTestSchema(t)
	store := NewStore(db)
	ctx := context.Background()
	alice := seedTokenUser(t, store, "alice")
	bob := seedTokenUser(t, store, "bob")

	first, err := store.CreateToken(ctx, alice.ID, "h1", "old", nil)
	require.NoError(t, err)
	second, err := store.CreateToken(ctx, alice.ID, "h2", "", nil)
	require.NoError(t, err)
	_, err = store.CreateToken(ctx, bob.ID, "h3", "bob-key", nil)
	require.NoError(t, err)

	infos, err := store.ListTokens(ctx, alice.ID)
	require.NoError(t, err)
	require.Len(t, infos, 2)
	assert.Equal(t, second, infos[0].ID)
	assert.Equal(t, first, infos[1].ID)
	assert.Equal(t, "old", infos[1].Name)
	assert.Equal(t, "", infos[0].Name, "NULL name decodes as empty string")
	assert.Nil(t, infos[0].ExpiresAt)

	infos, err = store.ListTokens(ctx, bob.ID)
	require.NoError(t, err)
	require.Len(t, infos, 1)
	assert.Equal(t, "bob-key", infos[0].Name)
}

func TestGetToken(t *testing.T) {
	db := newTestSchema(t)
	store := NewStore(db)
	ctx := context.Background()
	u := seedTokenUser(t, store, "sub-1")

	expiry := time.Now().Add(time.Hour).UTC().Truncate(time.Second)
	id, err := store.CreateToken(ctx, u.ID, "h1", "k", &expiry)
	require.NoError(t, err)

	info, err := store.GetToken(ctx, id)
	require.NoError(t, err)
	assert.Equal(t, u.ID, info.UserID)
	assert.Equal(t, 1, info.Status)
	require.NotNil(t, info.ExpiresAt)
	assert.True(t, expiry.Equal(*info.ExpiresAt))

	_, err = store.GetToken(ctx, 999)
	assert.ErrorIs(t, err, auth.ErrTokenNotFound)
}

func TestDeleteToken_PhysicalWithAudit(t *testing.T) {
	db := newTestSchema(t)
	store := NewStore(db)
	ctx := context.Background()
	u := seedTokenUser(t, store, "sub-1")

	_, hash, err := cryptox.GenerateToken()
	require.NoError(t, err)
	id, err := store.CreateToken(ctx, u.ID, hash, "k", nil)
	require.NoError(t, err)

	err = store.DeleteToken(ctx, id, channel.AuditEntry{ActorUserID: u.ID, Action: "token.delete", IP: "127.0.0.1"})
	require.NoError(t, err)

	var count int
	require.NoError(t, db.QueryRowContext(ctx, `SELECT count(*) FROM tokens WHERE id = $1`, id).Scan(&count))
	assert.Equal(t, 0, count, "delete must be physical")

	rec, err := store.FindTokenByHash(ctx, hash)
	require.NoError(t, err)
	assert.Nil(t, rec, "deleted tokens must stop authenticating")

	var before []byte
	require.NoError(t, db.QueryRowContext(ctx, `SELECT before FROM audit_logs WHERE action = 'token.delete'`).Scan(&before))
	var view map[string]any
	require.NoError(t, json.Unmarshal(before, &view))
	assert.Equal(t, "k", view["name"])
	assert.NotContains(t, string(before), hash)

	err = store.DeleteToken(ctx, id, channel.AuditEntry{ActorUserID: u.ID, Action: "token.delete"})
	assert.ErrorIs(t, err, auth.ErrTokenNotFound)
}
