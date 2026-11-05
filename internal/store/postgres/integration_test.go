package postgres

import (
	"context"
	"database/sql"
	"io/fs"
	"os"
	"testing"

	"github.com/fishpond-studio/Weirgate/migrations"
	"github.com/stretchr/testify/require"
)

// testDSN returns the DSN for integration tests, or skips.
func testDSN(t *testing.T) string {
	t.Helper()
	if testing.Short() {
		t.Skip("integration test skipped in -short mode")
	}
	dsn := os.Getenv("WEIRGATE_TEST_DB_DSN")
	if dsn == "" {
		t.Skip("WEIRGATE_TEST_DB_DSN not set")
	}
	return dsn
}

// newTestSchema opens a connection scoped to a fresh schema and runs migrations.
func newTestSchema(t *testing.T) *sql.DB {
	t.Helper()

	dsn := testDSN(t)
	db, err := sql.Open("pgx", dsn)
	require.NoError(t, err)

	ctx := context.Background()

	var schema string
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT 'test_' || replace(gen_random_uuid()::text, '-', '')`).Scan(&schema))
	require.NoError(t, execSchema(ctx, db, `CREATE SCHEMA `+schema))
	require.NoError(t, execSchema(ctx, db, `SET search_path TO `+schema))
	db.SetMaxOpenConns(1)

	t.Cleanup(func() {
		execSchema(context.Background(), db, `SET search_path TO public`)
		execSchema(context.Background(), db, `DROP SCHEMA `+schema+` CASCADE`)
		db.Close()
	})

	require.NoError(t, Migrate(ctx, db, migrations.FS()))
	return db
}

func execSchema(ctx context.Context, db *sql.DB, q string) error {
	_, err := db.ExecContext(ctx, q)
	return err
}

func migrationsFS(t *testing.T) fs.FS {
	t.Helper()
	return migrations.FS()
}
