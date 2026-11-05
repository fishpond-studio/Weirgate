package postgres

import (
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
