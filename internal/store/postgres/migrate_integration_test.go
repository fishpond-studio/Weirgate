package postgres

import (
	"context"
	"io/fs"
	"testing"
	"testing/fstest"
	"time"

	"github.com/fishpond-studio/Weirgate/migrations"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestMigrate_UsageRequestUnique_DeduplicatesExistingRows simulates an upgrade
// from before idempotency existed: apply 0001+0002, seed duplicate
// (request_id, created_at) rows the way retried batches used to write them,
// then apply 0003. The migration must dedup before creating the unique index,
// keeping the lowest id per key, or CREATE UNIQUE INDEX fails and blocks
// startup.
func TestMigrate_UsageRequestUnique_DeduplicatesExistingRows(t *testing.T) {
	db := newTestSchemaDB(t)
	ctx := context.Background()

	full := migrations.FS()
	partial := fstest.MapFS{}
	for _, name := range []string{"0001_init.up.sql", "0002_usage_partitions.up.sql"} {
		data, err := fs.ReadFile(full, name)
		require.NoError(t, err)
		partial[name] = &fstest.MapFile{Data: data}
	}
	require.NoError(t, Migrate(ctx, db, partial))

	created := time.Now().UTC().Truncate(time.Second)
	insert := `INSERT INTO usage_logs (request_id, user_id, entry_protocol, kind, model, status_code, created_at)
		VALUES ($1, 1, 'openai', 'chat', 'gpt-4o', 200, $2)`
	_, err := db.ExecContext(ctx, insert, "dup", created)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, insert, "dup", created) // retried batch, pre-idempotency
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, insert, "solo", created)
	require.NoError(t, err)

	var minID int64
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT min(id) FROM usage_logs WHERE request_id = 'dup'`).Scan(&minID))

	require.NoError(t, Migrate(ctx, db, full)) // applies 0003

	var count int64
	require.NoError(t, db.QueryRowContext(ctx, `SELECT count(*) FROM usage_logs`).Scan(&count))
	assert.Equal(t, int64(2), count, "one row per conflict key must survive")
	var keptID int64
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT id FROM usage_logs WHERE request_id = 'dup'`).Scan(&keptID))
	assert.Equal(t, minID, keptID, "the lowest id per key must be kept")

	// The unique index must now reject a fresh duplicate.
	_, err = db.ExecContext(ctx, insert, "dup", created)
	require.Error(t, err)
}
