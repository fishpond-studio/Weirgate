package main

import (
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func TestResolveDataDir_Writable(t *testing.T) {
	dir := t.TempDir()

	got := resolveDataDir(dir, discardLogger())
	assert.Equal(t, dir, got)

	// The writability probe must not leave artifacts behind.
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	assert.Empty(t, entries)
}

func TestResolveDataDir_CreatesMissing(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "nested", "data")

	got := resolveDataDir(dir, discardLogger())
	assert.Equal(t, dir, got)

	st, err := os.Stat(dir)
	require.NoError(t, err)
	assert.True(t, st.IsDir())
}

// A directory that exists but is not writable (the shape of a Docker-created
// bind mount owned by root while the gateway runs as nonroot) must not be
// accepted: MkdirAll succeeds on it, only the probe catches it.
func TestResolveDataDir_ExistingNotWritable(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX permission bits only")
	}
	if os.Geteuid() == 0 {
		t.Skip("root bypasses directory permissions")
	}

	t.Run("falls back to ./data", func(t *testing.T) {
		cwd := t.TempDir()
		t.Chdir(cwd)
		locked := makeUnwritable(t, filepath.Join(cwd, "mount"))

		got := resolveDataDir(locked, discardLogger())
		assert.Equal(t, "data", got)

		st, err := os.Stat(filepath.Join(cwd, "data"))
		require.NoError(t, err)
		assert.True(t, st.IsDir())
	})

	t.Run("no usable dir", func(t *testing.T) {
		base := t.TempDir()
		locked := makeUnwritable(t, filepath.Join(base, "mount"))
		cwd := makeUnwritable(t, filepath.Join(base, "cwd"))
		t.Chdir(cwd)

		got := resolveDataDir(locked, discardLogger())
		assert.Empty(t, got)
	})
}

// makeUnwritable chmods dir to r-x and restores it for cleanup (t.TempDir
// removal fails on unwritable dirs).
func makeUnwritable(t *testing.T, dir string) string {
	t.Helper()
	require.NoError(t, os.MkdirAll(dir, 0o755))
	require.NoError(t, os.Chmod(dir, 0o555))
	t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
	return dir
}
