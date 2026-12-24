package postgres

import (
	"context"
	"os"
	"testing"
	"testing/fstest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLoadMigrations_SortsAndFilters(t *testing.T) {
	dir := fstest.MapFS{
		"0002_b.up.sql":   {Data: []byte("SELECT 2;")},
		"0001_a.up.sql":   {Data: []byte("SELECT 1;")},
		"0001_a.down.sql": {Data: []byte("SELECT 0;")},
		"README.md":       {Data: []byte("notes")},
	}

	got, err := loadMigrations(dir)
	require.NoError(t, err)
	require.Len(t, got, 2)
	assert.Equal(t, "0001_a", got[0].version)
	assert.Equal(t, "0002_b", got[1].version)
	assert.Equal(t, "SELECT 1;", got[0].up)
}

func TestLoadMigrations_EmptyDir(t *testing.T) {
	got, err := loadMigrations(fstest.MapFS{})
	require.NoError(t, err)
	assert.Empty(t, got)
}

func TestLoadMigrations_MissingDir(t *testing.T) {
	_, err := loadMigrations(fstest.MapFS{})
	require.NoError(t, err)

	// A nil fs.FS would panic inside io/fs; loadMigrations guards it.
	_, err = loadMigrations(nil)
	require.Error(t, err)
}

func TestOpenWithPool_DefaultsAndClamp(t *testing.T) {
	// PoolConfig fields are only applied on a real open; assert the clamping
	// logic through the public defaults constants by opening against the test
	// DSN when available.
	if testing.Short() {
		t.Skip("integration test skipped in -short mode")
	}
	dsn := os.Getenv("WEIRGATE_TEST_DB_DSN")
	if dsn == "" {
		t.Skip("WEIRGATE_TEST_DB_DSN not set")
	}
	db, err := OpenWithPool(context.Background(), dsn, PoolConfig{MaxOpen: 4, MaxIdle: 99})
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	// database/sql does not expose the configured values, so this asserts the
	// clamp does not error and the pool is usable.
	require.NoError(t, db.Ping())
}
