package channel

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestFilter_Limit(t *testing.T) {
	tests := []struct {
		size int
		want int
	}{
		{0, 50}, {-1, 50}, {200, 50}, {10, 10}, {100, 100},
	}
	for _, tt := range tests {
		assert.Equal(t, tt.want, Filter{Size: tt.size}.Limit())
	}
}

func TestFilter_Offset(t *testing.T) {
	assert.Equal(t, 0, Filter{Page: 0}.Offset())
	assert.Equal(t, 0, Filter{Page: 1, Size: 10}.Offset())
	assert.Equal(t, 10, Filter{Page: 2, Size: 10}.Offset())
	assert.Equal(t, 150, Filter{Page: 4}.Offset(), "default page size is 50")
}

func TestRecord_AsChannel(t *testing.T) {
	rec := &Record{
		ID: 7, OwnerID: 3, Name: "n", Type: "claude", BaseURL: "https://u.example.com/v1",
		Keys: []KeyRecord{{ID: 1, KeyEncrypted: []byte{1}, Status: StatusEnabled}}, Models: []string{"m"},
		Priority: 5, Weight: 20, Status: StatusEnabled,
		CreatedAt: time.Now(), UpdatedAt: time.Now(),
	}

	ch := rec.AsChannel()
	assert.Equal(t, int64(7), ch.ID)
	assert.Equal(t, ProtocolClaude, ch.Type)
	require.Len(t, ch.Keys, 1)
	assert.Equal(t, int64(1), ch.Keys[0].ID)
	assert.Empty(t, ch.Keys[0].Secret, "AsChannel must not carry plaintext")
	assert.Equal(t, []string{"m"}, ch.Models)
	assert.NotNil(t, ch.ModelMapping, "mapping must never be nil")
}

func TestRecord_AsChannel_NilMapping(t *testing.T) {
	rec := &Record{ID: 1}
	ch := rec.AsChannel()
	assert.Empty(t, ch.ModelMapping)
	assert.Equal(t, "unknown", ch.UpstreamModel("unknown"))
}

func TestCache_ModelsListsEveryModel(t *testing.T) {
	cache := makeCache([]*Channel{
		{ID: 1, Models: []string{"a", "b"}},
		{ID: 2, Models: []string{"b", "c"}},
	}, time.Now())

	models := cache.Models()
	require.Len(t, models, 3)
	assert.ElementsMatch(t, []string{"a", "b", "c"}, models)
}

func TestCache_BuiltAt(t *testing.T) {
	now := time.Date(2026, 11, 5, 10, 0, 0, 0, time.UTC)
	cache := makeCache([]*Channel{{ID: 1, Models: []string{"m"}}}, now)
	assert.Equal(t, now, cache.BuiltAt())
}

func TestManager_AgeUsesClock(t *testing.T) {
	store := &fakeStore{
		channels:  []*Channel{{ID: 1, Status: StatusEnabled, Models: []string{"m"}, Keys: []Key{{ID: 1, Status: StatusEnabled}}}},
		abilities: map[int64][]string{1: {"m"}},
	}
	base := time.Date(2026, 11, 5, 10, 0, 0, 0, time.UTC)
	m := NewManager(store, fakeCipher{}, discardLogger())
	m.now = func() time.Time { return base }

	require.NoError(t, m.Rebuild(t.Context()))
	m.now = func() time.Time { return base.Add(45 * time.Second) }
	assert.Equal(t, 45*time.Second, m.Age())
}

func TestSelector_NewSelectorWithNilRand(t *testing.T) {
	// Must not panic and must be usable.
	sel := NewSelector(nil)
	cache := makeCache([]*Channel{{ID: 1, Priority: 1, Models: []string{"m"}}}, time.Now())
	ch, err := sel.Select(cache, "m", 0)
	require.NoError(t, err)
	assert.Equal(t, int64(1), ch.ID)
}
