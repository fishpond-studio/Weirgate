package postgres

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fishpond-studio/Weirgate/internal/channel"
	"github.com/fishpond-studio/Weirgate/internal/cryptox"
)

// Regression for issue #27: ListChannels is the routing cache's full-load
// path and must return every channel. It used to reuse the admin pagination
// query with Size: 10000, which Filter.Limit silently clamped to 50 —
// channels 51+ never entered scheduling.
func TestListChannels_ReturnsAllBeyondAdminPageCap(t *testing.T) {
	db := newTestSchema(t)
	store := NewStore(db)
	ctx := context.Background()
	owner := seedUser(t, store)

	const total = 60 // > the 50-row clamp in channel.Filter.Limit
	created := make(map[int64]string, total)
	for i := 0; i < total; i++ {
		name := fmt.Sprintf("bulk-%02d", i)
		rec := createTestChannel(t, store, owner, name, []string{"model-" + name})
		created[rec.ID] = name
	}

	got, err := store.ListChannels(ctx)
	require.NoError(t, err)
	require.Len(t, got, total, "every channel must load, not just the first admin page")

	seen := make(map[int64]bool, total)
	for _, ch := range got {
		name, ok := created[ch.ID]
		assert.True(t, ok, "unexpected channel %d", ch.ID)
		assert.False(t, seen[ch.ID], "duplicate channel %d", ch.ID)
		seen[ch.ID] = true
		assert.Equal(t, name, ch.Name)
		assert.NotEmpty(t, ch.Keys, "key pools must be attached on the full-load path too")
	}
	assert.Len(t, seen, total)
}

// The admin pagination path keeps its clamp: the fix must not widen the
// management list's page size.
func TestListRecords_StillClampsAdminPageSize(t *testing.T) {
	db := newTestSchema(t)
	store := NewStore(db)
	ctx := context.Background()
	owner := seedUser(t, store)

	for i := 0; i < 60; i++ {
		createTestChannel(t, store, owner, fmt.Sprintf("page-%02d", i), []string{"gpt-4o"})
	}

	records, totalCount, err := store.ListRecords(ctx, channel.Filter{Size: 10000})
	require.NoError(t, err)
	assert.Len(t, records, 50, "admin page cap stays at 50")
	assert.EqualValues(t, 60, totalCount, "total still reports the full count")
}

// End of the issue's acceptance criteria: after a cache Build every channel's
// model is routable, including those beyond row 50.
func TestCacheBuild_RoutesModelsBeyondFiftiethChannel(t *testing.T) {
	db := newTestSchema(t)
	store := NewStore(db)
	ctx := context.Background()
	owner := seedUser(t, store)

	cipher, err := cryptox.NewCipher(bytes.Repeat([]byte{0x42}, 32))
	require.NoError(t, err)

	const total = 60
	// Disable a few channels past row 50 so the test covers "loaded but not
	// routable" alongside "loaded and routable" — the status filter must keep
	// working on the full-load path, not just the first page.
	disabled := map[int]bool{52: true, 57: true}
	models := make([]string, 0, total)
	for i := 0; i < total; i++ {
		model := fmt.Sprintf("bulk-model-%02d", i)
		enc, err := cipher.Encrypt("sk-test-" + model)
		require.NoError(t, err)
		status := channel.StatusEnabled
		if disabled[i] {
			status = channel.StatusDisabled
		}
		_, err = store.CreateChannel(ctx, channel.CreateParams{
			OwnerID:  owner,
			Name:     fmt.Sprintf("route-%02d", i),
			Type:     "openai",
			BaseURL:  "https://up.example.com/v1",
			Keys:     []channel.KeyChange{{KeyEncrypted: enc}},
			Models:   []string{model},
			Priority: 10,
			Weight:   100,
			Status:   status,
			Audit:    channel.AuditEntry{ActorUserID: owner, Action: "channel.create"},
		})
		require.NoError(t, err)
		models = append(models, model)
	}

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	mgr := channel.NewManager(store, cipher, logger)
	require.NoError(t, mgr.Rebuild(ctx))

	// ListChannels loads every channel regardless of status; the cache then
	// filters. Both halves must see past row 50.
	all, err := store.ListChannels(ctx)
	require.NoError(t, err)
	assert.Len(t, all, total, "the store loads disabled channels too")

	cache := mgr.Get()
	assert.Equal(t, total-len(disabled), cache.Len(), "disabled channels are not routable")
	for i, model := range models {
		candidates := cache.Candidates(model)
		if disabled[i] {
			assert.Empty(t, candidates, "disabled model %s must not be routable", model)
			continue
		}
		require.Len(t, candidates, 1, "model %s must be routable after rebuild", model)
		require.NotEmpty(t, candidates[0].Keys)
		assert.NotEmpty(t, candidates[0].Keys[0].Secret, "key must be decrypted for routing")
	}
}
