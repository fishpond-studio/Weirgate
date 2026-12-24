package postgres

import (
	"context"
	"io/fs"
	"strings"
	"testing"
	"time"

	"github.com/fishpond-studio/Weirgate/internal/auth"
	"github.com/fishpond-studio/Weirgate/internal/channel"
	"github.com/fishpond-studio/Weirgate/internal/cryptox"
	"github.com/fishpond-studio/Weirgate/migrations"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMigrate_CreatesTables(t *testing.T) {
	db := newTestSchema(t)
	ctx := context.Background()

	for _, table := range []string{
		"users", "tokens", "channels", "abilities", "channel_rules",
		"usage_logs", "usage_hourly", "notify_settings", "settings", "audit_logs",
	} {
		var exists bool
		err := db.QueryRowContext(ctx, `SELECT to_regclass($1) IS NOT NULL`, table).Scan(&exists)
		require.NoError(t, err)
		assert.True(t, exists, "table %s must exist", table)
	}

	// usage_logs must be partitioned.
	var partitioned bool
	err := db.QueryRowContext(ctx, `
		SELECT c.relkind = 'p' FROM pg_class c WHERE c.relname = 'usage_logs'`).Scan(&partitioned)
	require.NoError(t, err)
	assert.True(t, partitioned, "usage_logs must be a partitioned table")
}

func TestMigrate_IsIdempotent(t *testing.T) {
	db := newTestSchema(t)
	ctx := context.Background()

	// Running again must be a no-op.
	require.NoError(t, Migrate(ctx, db, migrations.FS()))

	// Count the embedded up-migrations rather than hard-coding a number, so
	// adding a migration does not break this test.
	entries, err := fs.ReadDir(migrations.FS(), ".")
	require.NoError(t, err)
	want := 0
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".up.sql") {
			want++
		}
	}
	require.NotZero(t, want)

	var count int
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT count(*) FROM schema_migrations`).Scan(&count))
	assert.Equal(t, want, count, "every up migration must be recorded exactly once")
}

func TestUpsertOIDCUser(t *testing.T) {
	db := newTestSchema(t)
	store := NewStore(db)
	ctx := context.Background()

	id := auth.OIDCIdentity{
		Issuer: "https://idp.test", Subject: "sub-1",
		Email: "alice@example.com", Name: "Alice", EmailVerified: true,
	}

	u, created, err := store.UpsertOIDCUser(ctx, id)
	require.NoError(t, err)
	assert.True(t, created)
	assert.Equal(t, "Alice", u.Name)
	assert.Equal(t, auth.RoleUser, u.Role)

	// Second login updates rather than creates.
	u2, created2, err := store.UpsertOIDCUser(ctx, auth.OIDCIdentity{
		Issuer: "https://idp.test", Subject: "sub-1", Email: "alice@example.com", Name: "Alice B.",
	})
	require.NoError(t, err)
	assert.False(t, created2)
	assert.Equal(t, u.ID, u2.ID)
	assert.Equal(t, "Alice B.", u2.Name)
}

func TestTokenLifecycle(t *testing.T) {
	db := newTestSchema(t)
	store := NewStore(db)
	ctx := context.Background()

	u, _, err := store.UpsertOIDCUser(ctx, auth.OIDCIdentity{
		Issuer: "https://idp.test", Subject: "sub-1", Name: "Alice",
	})
	require.NoError(t, err)

	plain, hash, err := cryptox.GenerateToken()
	require.NoError(t, err)

	expiry := time.Now().Add(time.Hour)
	_, err = store.CreateToken(ctx, u.ID, hash, "prod", &expiry)
	require.NoError(t, err)

	rec, err := store.FindTokenByHash(ctx, hash)
	require.NoError(t, err)
	require.NotNil(t, rec)
	assert.Equal(t, u.ID, rec.UserID)
	assert.Equal(t, "Alice", rec.User.Name)

	// The plaintext must never be stored.
	var stored string
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT key_hash FROM tokens LIMIT 1`).Scan(&stored))
	assert.Equal(t, hash, stored)
	assert.NotContains(t, stored, plain)
}

func TestChannelQuotaConfigPersistence(t *testing.T) {
	db := newTestSchema(t)
	store := NewStore(db)
	ctx := context.Background()
	u, _, err := store.UpsertOIDCUser(ctx, auth.OIDCIdentity{
		Issuer: "https://idp.test", Subject: "quota-owner", Name: "Quota Owner",
	})
	require.NoError(t, err)

	config := channel.QuotaConfig{
		Enabled: true, Mode: channel.QuotaModeDeclarative, URL: "https://quota.example.com/balance", Method: channel.QuotaMethodPost,
		TimeoutSeconds: 10, RefreshIntervalMinutes: 5,
		AuthSource: channel.QuotaAuthCustomKey, AuthHeader: "X-API-Key", AuthPrefix: "Token ",
		Headers: map[string]string{"X-Tenant": "acme"}, Body: `{"period":"month"}`,
		Items: []channel.QuotaConfigItem{{
			Key: "balance", Label: "余额", Scope: "账户", Unit: "CNY", Window: "month",
			LimitPath: "/data/limit", UsedPath: "/data/used", RemainingPath: "/data/remaining",
			UnlimitedPath: "/data/unlimited", ResetPath: "/data/reset_at", Divisor: 100,
		}},
	}
	created, err := store.CreateChannel(ctx, channel.CreateParams{
		OwnerID: u.ID, Name: "custom-quota", Type: "openai", BaseURL: "https://upstream.example.com/v1",
		Keys: []channel.KeyChange{{KeyEncrypted: []byte{0}}}, Models: []string{"m"}, Status: channel.StatusEnabled,
		QuotaConfig: config, QuotaKeyEnc: []byte("encrypted-quota-key"),
	})
	require.NoError(t, err)
	assert.Equal(t, config, created.QuotaConfig)
	assert.Equal(t, []byte("encrypted-quota-key"), created.QuotaKeyEnc)

	updated, err := store.UpdateChannel(ctx, created.ID, channel.UpdateParams{
		Name: stringPtr("renamed-quota"),
	})
	require.NoError(t, err)
	assert.Equal(t, config, updated.QuotaConfig)
	assert.Equal(t, []byte("encrypted-quota-key"), updated.QuotaKeyEnc)

	disabled := channel.QuotaConfig{}
	updated, err = store.UpdateChannel(ctx, created.ID, channel.UpdateParams{
		QuotaConfig: &disabled, QuotaKeyEnc: []byte{},
	})
	require.NoError(t, err)
	assert.False(t, updated.QuotaConfig.Enabled)
	assert.Empty(t, updated.QuotaKeyEnc)

	plain, err := store.CreateChannel(ctx, channel.CreateParams{
		OwnerID: u.ID, Name: "default-quota", Type: "openai", BaseURL: "https://upstream.example.com/v1",
		Keys: []channel.KeyChange{{KeyEncrypted: []byte{0}}}, Models: []string{"m"}, Status: channel.StatusEnabled,
	})
	require.NoError(t, err)
	assert.False(t, plain.QuotaConfig.Enabled)
	assert.Empty(t, plain.QuotaKeyEnc)
}

func stringPtr(value string) *string { return &value }

func TestFindTokenByHash_DisabledUserRejected(t *testing.T) {
	db := newTestSchema(t)
	store := NewStore(db)
	ctx := context.Background()

	u, _, err := store.UpsertOIDCUser(ctx, auth.OIDCIdentity{
		Issuer: "https://idp.test", Subject: "sub-1", Name: "Alice",
	})
	require.NoError(t, err)

	_, hash, err := cryptox.GenerateToken()
	require.NoError(t, err)
	_, err = store.CreateToken(ctx, u.ID, hash, "", nil)
	require.NoError(t, err)

	require.NoError(t, store.SetUserStatus(ctx, u.ID, 2))

	rec, err := store.FindTokenByHash(ctx, hash)
	require.NoError(t, err)
	assert.Nil(t, rec, "disabled users must not authenticate")
}

func TestListModels(t *testing.T) {
	db := newTestSchema(t)
	store := NewStore(db)
	ctx := context.Background()

	models, err := store.ListModels(ctx)
	require.NoError(t, err)
	assert.Empty(t, models)

	u, _, err := store.UpsertOIDCUser(ctx, auth.OIDCIdentity{
		Issuer: "https://idp.test", Subject: "sub-1", Name: "Alice",
	})
	require.NoError(t, err)

	_, err = db.ExecContext(ctx, `
		INSERT INTO channels (owner_id, name, type, base_url, models)
		VALUES ($1, 'ch1', 'openai', 'https://up.test/v1', ARRAY['gpt-4o', 'gpt-4o-mini'])`, u.ID)
	require.NoError(t, err)

	_, err = db.ExecContext(ctx, `
		INSERT INTO abilities (model, channel_id, enabled)
		SELECT m, id, true FROM channels, unnest(models) AS m WHERE name = 'ch1'`)
	require.NoError(t, err)

	models, err = store.ListModels(ctx)
	require.NoError(t, err)
	assert.Equal(t, []string{"gpt-4o", "gpt-4o-mini"}, models)
}

func TestCountAdmins(t *testing.T) {
	db := newTestSchema(t)
	store := NewStore(db)
	ctx := context.Background()

	n, err := store.CountAdmins(ctx)
	require.NoError(t, err)
	assert.Equal(t, 0, n)
}
