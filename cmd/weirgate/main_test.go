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

// A directory that exists but is not writable is a mis-owned mount (the shape of
// a Docker-created bind mount owned by root while the gateway runs as nonroot).
// MkdirAll succeeds on it, so only the probe catches it. It must disable the
// fallback rather than relocate to ./data: in a container that path lives in the
// image's writable layer and the batches would be lost on the next recreate.
func TestResolveDataDir_ExistingNotWritable(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX permission bits only")
	}
	if os.Geteuid() == 0 {
		t.Skip("root bypasses directory permissions")
	}

	cwd := t.TempDir()
	t.Chdir(cwd)
	locked := makeUnwritable(t, filepath.Join(cwd, "mount"))

	got := resolveDataDir(locked, discardLogger())
	assert.Empty(t, got, "a mis-owned mount must disable the fallback, not relocate it")

	// Relocating into the (ephemeral, in-container) fallback is exactly what
	// must not happen, so ./data has to stay absent.
	_, err := os.Stat(filepath.Join(cwd, "data"))
	assert.True(t, os.IsNotExist(err), "./data must not be created for an unwritable configured dir")
}

// A configured dir that cannot be created at all (the default /var/lib/weirgate
// on a non-root workstation) keeps the ./data fallback: nothing was mounted
// there, so the fallback is as durable as the process working directory.
func TestResolveDataDir_NotCreatableFallsBack(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX permission bits only")
	}
	if os.Geteuid() == 0 {
		t.Skip("root bypasses directory permissions")
	}

	cwd := t.TempDir()
	t.Chdir(cwd)
	lockedParent := makeUnwritable(t, filepath.Join(cwd, "locked"))

	got := resolveDataDir(filepath.Join(lockedParent, "weirgate"), discardLogger())
	assert.Equal(t, "data", got)

	st, err := os.Stat(filepath.Join(cwd, "data"))
	require.NoError(t, err)
	assert.True(t, st.IsDir())
}

// Neither the configured dir nor the fallback usable: report and disable.
func TestResolveDataDir_NoUsableDir(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX permission bits only")
	}
	if os.Geteuid() == 0 {
		t.Skip("root bypasses directory permissions")
	}

	base := t.TempDir()
	lockedParent := makeUnwritable(t, filepath.Join(base, "locked"))
	cwd := makeUnwritable(t, filepath.Join(base, "cwd"))
	t.Chdir(cwd)

	got := resolveDataDir(filepath.Join(lockedParent, "weirgate"), discardLogger())
	assert.Empty(t, got)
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
