package postgres

import (
	"context"
	"io/fs"
	"testing"
	"testing/fstest"

	"github.com/fishpond-studio/Weirgate/migrations"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// withoutMigration returns the embedded migrations minus one version, so a test
// can bring a schema up to the state just before that migration ran.
func withoutMigration(t *testing.T, skipUp, skipDown string) fs.FS {
	t.Helper()
	out := fstest.MapFS{}
	entries, err := fs.ReadDir(migrations.FS(), ".")
	require.NoError(t, err)
	for _, e := range entries {
		if e.Name() == skipUp || e.Name() == skipDown {
			continue
		}
		content, err := fs.ReadFile(migrations.FS(), e.Name())
		require.NoError(t, err)
		out[e.Name()] = &fstest.MapFile{Data: content}
	}
	return out
}

// TestMigration0006_BackfillsSingleKeyAndRoundTrips proves the destructive part
// of the multi-key migration: the existing single key must land in the pool as
// its first entry, the old column must be gone, and the down migration must put
// the exact same ciphertext back.
func TestMigration0006_BackfillsSingleKeyAndRoundTrips(t *testing.T) {
	ctx := context.Background()
	db := newTestSchemaDB(t)
	require.NoError(t, Migrate(ctx, db, withoutMigration(t, "0006_channel_keys.up.sql", "0006_channel_keys.down.sql")))

	// Seed the pre-0006 shape: one owner, one channel, one key.
	var ownerID int64
	require.NoError(t, db.QueryRowContext(ctx, `
INSERT INTO users (oidc_issuer, oidc_subject, email, name, role, status)
VALUES ('http://idp.example.com', 'mig', 'mig@example.com', 'mig', 1, 1) RETURNING id`).Scan(&ownerID))

	original := []byte{0xDE, 0xAD, 0xBE, 0xEF, 0x01, 0x02}
	var channelID int64
	require.NoError(t, db.QueryRowContext(ctx, `
INSERT INTO channels (owner_id, name, type, base_url, api_key_enc, models, status)
VALUES ($1, 'mig-channel', 'openai', 'https://up.example.com/v1', $2, ARRAY['m'], 1) RETURNING id`,
		ownerID, original).Scan(&channelID))

	// Apply 0006 for real.
	up, err := fs.ReadFile(migrations.FS(), "0006_channel_keys.up.sql")
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, string(up))
	require.NoError(t, err)

	var columnGone bool
	require.NoError(t, db.QueryRowContext(ctx, `
SELECT NOT EXISTS (
  SELECT 1 FROM information_schema.columns
  WHERE table_schema = current_schema() AND table_name = 'channels' AND column_name = 'api_key_enc'
)`).Scan(&columnGone))
	assert.True(t, columnGone, "0006 must drop channels.api_key_enc")

	var (
		keyID            int64
		gotEnc           []byte
		position, weight int
		status           int
		label            string
	)
	require.NoError(t, db.QueryRowContext(ctx, `
SELECT id, position, label, key_enc, weight, status FROM channel_keys WHERE channel_id = $1`, channelID).
		Scan(&keyID, &position, &label, &gotEnc, &weight, &status))
	assert.Equal(t, 0, position, "the migrated key must become the first entry of the pool")
	assert.Equal(t, "", label)
	assert.Equal(t, 0, weight)
	assert.Equal(t, 1, status)
	assert.Equal(t, original, gotEnc, "the ciphertext must survive the move byte for byte")

	// Defaults must leave existing channels on the safe side: plain round-robin
	// with key auto-disable off.
	var (
		policy       string
		keyADEnabled bool
		keyThreshold int
		cooldown     int
		statusCodes  []byte
	)
	require.NoError(t, db.QueryRowContext(ctx, `
SELECT key_policy, key_auto_disable_enabled, key_auto_disable_threshold, key_cooldown_minutes,
       array_to_json(key_auto_disable_status_codes)::text
FROM channels WHERE id = $1`, channelID).
		Scan(&policy, &keyADEnabled, &keyThreshold, &cooldown, &statusCodes))
	assert.Equal(t, "round_robin", policy)
	assert.False(t, keyADEnabled)
	assert.Equal(t, 3, keyThreshold)
	assert.Equal(t, 0, cooldown)
	assert.JSONEq(t, `[401,403]`, string(statusCodes))

	// Roll back: the single key must reappear in the old column.
	down, err := fs.ReadFile(migrations.FS(), "0006_channel_keys.down.sql")
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, string(down))
	require.NoError(t, err)

	var restored []byte
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT api_key_enc FROM channels WHERE id = $1`, channelID).Scan(&restored))
	assert.Equal(t, original, restored, "the down migration must restore the original key")

	var tableGone bool
	require.NoError(t, db.QueryRowContext(ctx, `
SELECT NOT EXISTS (
  SELECT 1 FROM information_schema.tables
  WHERE table_schema = current_schema() AND table_name = 'channel_keys'
)`).Scan(&tableGone))
	assert.True(t, tableGone)

	// And it must be re-appliable, so an operator can roll forward again.
	_, err = db.ExecContext(ctx, string(up))
	require.NoError(t, err)
}

// TestMigration0006_PicksLowestPositionOnDown guards the down migration's key
// choice when a channel accumulated several keys before rolling back.
func TestMigration0006_PicksLowestPositionOnDown(t *testing.T) {
	ctx := context.Background()
	db := newTestSchemaDB(t)
	require.NoError(t, Migrate(ctx, db, migrations.FS()))

	var ownerID int64
	require.NoError(t, db.QueryRowContext(ctx, `
INSERT INTO users (oidc_issuer, oidc_subject, email, name, role, status)
VALUES ('http://idp.example.com', 'mig2', 'mig2@example.com', 'mig2', 1, 1) RETURNING id`).Scan(&ownerID))

	var channelID int64
	require.NoError(t, db.QueryRowContext(ctx, `
INSERT INTO channels (owner_id, name, type, base_url, models, status)
VALUES ($1, 'pool', 'openai', 'https://up.example.com/v1', ARRAY['m'], 1) RETURNING id`, ownerID).
		Scan(&channelID))

	// Inserted out of order on purpose: position, not insertion order, decides.
	for _, k := range []struct {
		position int
		enc      []byte
	}{
		{2, []byte{0x03}},
		{0, []byte{0x01}},
		{1, []byte{0x02}},
	} {
		_, err := db.ExecContext(ctx, `
INSERT INTO channel_keys (channel_id, position, label, key_enc, weight, status)
VALUES ($1, $2, '', $3, 0, 1)`, channelID, k.position, k.enc)
		require.NoError(t, err)
	}

	down, err := fs.ReadFile(migrations.FS(), "0006_channel_keys.down.sql")
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, string(down))
	require.NoError(t, err)

	var restored []byte
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT api_key_enc FROM channels WHERE id = $1`, channelID).Scan(&restored))
	assert.Equal(t, []byte{0x01}, restored, "the down migration must keep the first key of the pool")
}

// TestMigration0007_BackfillsManualReasonAndDropsDuplicateIndex covers the
// provenance column: unknown history must not grant automatic recovery, and the
// index that duplicated the unique constraint must be gone.
func TestMigration0007_BackfillsManualReasonAndDropsDuplicateIndex(t *testing.T) {
	ctx := context.Background()
	db := newTestSchemaDB(t)
	require.NoError(t, Migrate(ctx, db, withoutMigration(t,
		"0007_channel_disabled_reason.up.sql", "0007_channel_disabled_reason.down.sql")))

	var ownerID int64
	require.NoError(t, db.QueryRowContext(ctx, `
INSERT INTO users (oidc_issuer, oidc_subject, email, name, role, status)
VALUES ('http://idp.example.com', 'm7', 'm7@example.com', 'm7', 1, 1) RETURNING id`).Scan(&ownerID))

	for _, c := range []struct {
		name   string
		status int
	}{{"m7-up", 1}, {"m7-down", 2}} {
		_, err := db.ExecContext(ctx, `
INSERT INTO channels (owner_id, name, type, base_url, models, status)
VALUES ($1, $2, 'openai', 'https://up.example.com/v1', ARRAY['m'], $3)`, ownerID, c.name, c.status)
		require.NoError(t, err)
	}

	up, err := fs.ReadFile(migrations.FS(), "0007_channel_disabled_reason.up.sql")
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, string(up))
	require.NoError(t, err)

	var upReason, downReason *string
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT disabled_reason FROM channels WHERE name = 'm7-up'`).Scan(&upReason))
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT disabled_reason FROM channels WHERE name = 'm7-down'`).Scan(&downReason))
	assert.Nil(t, upReason, "an enabled channel carries no reason")
	require.NotNil(t, downReason)
	assert.Equal(t, "manual", *downReason, "unknown provenance must not grant automatic recovery")

	var dupIndex int
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT count(*) FROM pg_indexes WHERE tablename = 'channel_keys' AND indexname = 'idx_channel_keys_channel'`).Scan(&dupIndex))
	assert.Zero(t, dupIndex, "the index duplicated the unique constraint")

	// The CHECK must reject a reason outside the allowlist.
	_, err = db.ExecContext(ctx, `UPDATE channels SET disabled_reason = 'whatever' WHERE name = 'm7-up'`)
	assert.Error(t, err)

	down, err := fs.ReadFile(migrations.FS(), "0007_channel_disabled_reason.down.sql")
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, string(down))
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, string(up))
	require.NoError(t, err, "0007 must be re-appliable after a rollback")
}
