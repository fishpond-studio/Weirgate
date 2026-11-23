package postgres

import (
	"context"
	"database/sql"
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
	db := newTestSchemaDB(t)
	require.NoError(t, Migrate(context.Background(), db, migrations.FS()))
	return db
}

// newTestSchemaDB is newTestSchema without migrations, so a test can apply a
// subset of migrations, seed data, then apply the rest.
func newTestSchemaDB(t *testing.T) *sql.DB {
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
		_ = execSchema(context.Background(), db, `SET search_path TO public`)
		_ = execSchema(context.Background(), db, `DROP SCHEMA `+schema+` CASCADE`)
		db.Close()
	})

	return db
}

func execSchema(ctx context.Context, db *sql.DB, q string) error {
	_, err := db.ExecContext(ctx, q)
	return err
}
