package channel

import (
	"math/rand"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func makeCache(channels []*Channel, now time.Time) *Cache {
	enabled := make(map[int64][]string, len(channels))
	for _, ch := range channels {
		enabled[ch.ID] = ch.Models
	}
	return Build(channels, enabled, now)
}

func TestBuild_OrdersByPriorityThenWeight(t *testing.T) {
	cache := makeCache([]*Channel{
		{ID: 1, Priority: 5, Weight: 100, Models: []string{"m"}},
		{ID: 2, Priority: 10, Weight: 10, Models: []string{"m"}},
		{ID: 3, Priority: 10, Weight: 50, Models: []string{"m"}},
	}, time.Now())

	got := cache.Candidates("m")
	require.Len(t, got, 3)
	assert.Equal(t, int64(3), got[0].ID, "higher weight first within priority")
	assert.Equal(t, int64(2), got[1].ID)
	assert.Equal(t, int64(1), got[2].ID)
}

func TestBuild_IndexesByID(t *testing.T) {
	cache := makeCache([]*Channel{
		{ID: 7, Models: []string{"m"}},
	}, time.Now())

	ch, ok := cache.Channel(7)
	require.True(t, ok)
	assert.Equal(t, int64(7), ch.ID)

	_, ok = cache.Channel(8)
	assert.False(t, ok)
}

func TestBuild_ExcludesChannelsWithoutAbility(t *testing.T) {
	// Only channel 2 has an enabled ability; channel 1 is resolved but must
	// never appear as a routing candidate.
	cache := Build([]*Channel{
		{ID: 1, Models: []string{"m"}},
		{ID: 2, Models: []string{"m"}},
	}, map[int64][]string{2: {"m"}}, time.Now())

	got := cache.Candidates("m")
	require.Len(t, got, 1)
	assert.Equal(t, int64(2), got[0].ID)

	// It is still resolvable by ID so request-path lookups keep working.
	_, ok := cache.Channel(1)
	assert.True(t, ok)
}

func TestBuild_Empty(t *testing.T) {
	cache := Build(nil, nil, time.Now())
	assert.Equal(t, 0, cache.Len())
	assert.Empty(t, cache.Models())
}

func TestUpstreamModel(t *testing.T) {
	ch := &Channel{
		Models:       []string{"gpt-4o"},
		ModelMapping: map[string]string{"gpt-4o": "gpt-4o-2024-08-06"},
	}
	assert.Equal(t, "gpt-4o-2024-08-06", ch.UpstreamModel("gpt-4o"))
	assert.Equal(t, "unknown", ch.UpstreamModel("unknown"))
}

func TestUpstreamModel_BlankMappingFallsBack(t *testing.T) {
	ch := &Channel{ModelMapping: map[string]string{"gpt-4o": "   "}}
	assert.Equal(t, "gpt-4o", ch.UpstreamModel("gpt-4o"))
}

func TestProtocolValid(t *testing.T) {
	assert.True(t, ProtocolOpenAI.Valid())
	assert.True(t, ProtocolClaude.Valid())
	assert.True(t, ProtocolGemini.Valid())
	assert.False(t, Protocol("anthropic").Valid())
	assert.False(t, Protocol("").Valid())
}

func TestValidRuleType(t *testing.T) {
	for _, rt := range []RuleType{RuleTimeWindow, RuleUsagePercent, RuleConcurrency, RuleContextLimit, RuleCooldown, RuleReject} {
		assert.True(t, ValidRuleType(rt), string(rt))
	}
	assert.False(t, ValidRuleType("bogus"))
}

func TestSelector_SingleChannel(t *testing.T) {
	cache := makeCache([]*Channel{
		{ID: 1, Priority: 10, Models: []string{"m"}},
	}, time.Now())

	sel := NewSelector(rand.New(rand.NewSource(1)))
	ch, err := sel.Select(cache, "m", 0)
	require.NoError(t, err)
	assert.Equal(t, int64(1), ch.ID)
}

func TestSelector_ModelNotFound(t *testing.T) {
	cache := makeCache([]*Channel{{ID: 1, Models: []string{"m"}}}, time.Now())

	sel := NewSelector(rand.New(rand.NewSource(1)))
	_, err := sel.Select(cache, "missing", 0)
	require.ErrorIs(t, err, ErrModelNotFound)
}

func TestSelector_TierBeyondRange(t *testing.T) {
	cache := makeCache([]*Channel{
		{ID: 1, Priority: 10, Models: []string{"m"}},
		{ID: 2, Priority: 5, Models: []string{"m"}},
	}, time.Now())

	sel := NewSelector(rand.New(rand.NewSource(1)))
	_, err := sel.Select(cache, "m", 2)
	require.ErrorIs(t, err, ErrChannelExhausted)
}

func TestSelector_HighestPriorityFirst(t *testing.T) {
	cache := makeCache([]*Channel{
		{ID: 1, Priority: 10, Models: []string{"m"}},
		{ID: 2, Priority: 5, Models: []string{"m"}},
	}, time.Now())

	sel := NewSelector(rand.New(rand.NewSource(1)))
	for i := 0; i < 20; i++ {
		ch, err := sel.Select(cache, "m", 0)
		require.NoError(t, err)
		assert.Equal(t, int64(1), ch.ID, "tier 0 must only use the highest priority")
	}

	ch, err := sel.Select(cache, "m", 1)
	require.NoError(t, err)
	assert.Equal(t, int64(2), ch.ID)
}

func TestSelector_WeightDistribution(t *testing.T) {
	cache := makeCache([]*Channel{
		{ID: 1, Priority: 10, Weight: 100, Models: []string{"m"}},
		{ID: 2, Priority: 10, Weight: 50, Models: []string{"m"}},
		{ID: 3, Priority: 10, Weight: 50, Models: []string{"m"}},
	}, time.Now())

	sel := NewSelector(rand.New(rand.NewSource(42)))
	counts := map[int64]int{}
	const iterations = 100000
	for i := 0; i < iterations; i++ {
		ch, err := sel.Select(cache, "m", 0)
		require.NoError(t, err)
		counts[ch.ID]++
	}

	assert.InDelta(t, 0.50, float64(counts[1])/iterations, 0.02)
	assert.InDelta(t, 0.25, float64(counts[2])/iterations, 0.02)
	assert.InDelta(t, 0.25, float64(counts[3])/iterations, 0.02)
}

func TestSelector_AllZeroWeightsAreEqual(t *testing.T) {
	cache := makeCache([]*Channel{
		{ID: 1, Priority: 10, Weight: 0, Models: []string{"m"}},
		{ID: 2, Priority: 10, Weight: 0, Models: []string{"m"}},
		{ID: 3, Priority: 10, Weight: 0, Models: []string{"m"}},
	}, time.Now())

	sel := NewSelector(rand.New(rand.NewSource(7)))
	counts := map[int64]int{}
	const iterations = 30000
	for i := 0; i < iterations; i++ {
		ch, err := sel.Select(cache, "m", 0)
		require.NoError(t, err)
		counts[ch.ID]++
	}

	for id := int64(1); id <= 3; id++ {
		assert.InDelta(t, 10000, counts[id], 600, "channel %d should get roughly a third", id)
	}
}

func TestSelector_LowWeightsKeepRatio(t *testing.T) {
	// Average weight 2 < 10 triggers the x100 smoothing.
	cache := makeCache([]*Channel{
		{ID: 1, Priority: 10, Weight: 1, Models: []string{"m"}},
		{ID: 2, Priority: 10, Weight: 2, Models: []string{"m"}},
		{ID: 3, Priority: 10, Weight: 3, Models: []string{"m"}},
	}, time.Now())

	sel := NewSelector(rand.New(rand.NewSource(3)))
	counts := map[int64]int{}
	const iterations = 60000
	for i := 0; i < iterations; i++ {
		ch, err := sel.Select(cache, "m", 0)
		require.NoError(t, err)
		counts[ch.ID]++
	}

	assert.InDelta(t, 1.0/6.0, float64(counts[1])/iterations, 0.02)
	assert.InDelta(t, 2.0/6.0, float64(counts[2])/iterations, 0.02)
	assert.InDelta(t, 3.0/6.0, float64(counts[3])/iterations, 0.02)
}

func TestSelector_SkipMovesWithinTier(t *testing.T) {
	cache := makeCache([]*Channel{
		{ID: 1, Priority: 10, Weight: 100, Models: []string{"m"}},
		{ID: 2, Priority: 10, Weight: 50, Models: []string{"m"}},
	}, time.Now())

	sel := NewSelector(rand.New(rand.NewSource(1)))
	sel.Skip = func(ch *Channel) bool { return ch.ID == 1 }

	for i := 0; i < 50; i++ {
		ch, err := sel.Select(cache, "m", 0)
		require.NoError(t, err)
		assert.Equal(t, int64(2), ch.ID)
	}
}

func TestSelector_WholeTierSkipped(t *testing.T) {
	cache := makeCache([]*Channel{
		{ID: 1, Priority: 10, Models: []string{"m"}},
		{ID: 2, Priority: 10, Models: []string{"m"}},
		{ID: 3, Priority: 5, Models: []string{"m"}},
	}, time.Now())

	sel := NewSelector(rand.New(rand.NewSource(1)))
	sel.Skip = func(ch *Channel) bool { return ch.Priority == 10 }

	_, err := sel.Select(cache, "m", 0)
	require.ErrorIs(t, err, ErrTierExhausted)

	ch, err := sel.Select(cache, "m", 1)
	require.NoError(t, err)
	assert.Equal(t, int64(3), ch.ID)
}

func TestSelector_SkipDoesNotRepeatChannels(t *testing.T) {
	cache := makeCache([]*Channel{
		{ID: 1, Priority: 10, Models: []string{"m"}},
		{ID: 2, Priority: 10, Models: []string{"m"}},
	}, time.Now())

	var seen []int64
	sel := NewSelector(rand.New(rand.NewSource(1)))
	sel.Skip = func(ch *Channel) bool {
		seen = append(seen, ch.ID)
		return ch.ID == 1
	}

	ch, err := sel.Select(cache, "m", 0)
	require.NoError(t, err)
	assert.Equal(t, int64(2), ch.ID)
	// Channel 1 must be considered exactly once before channel 2 is returned.
	assert.LessOrEqual(t, len(seen), 2)
}

func TestTiers(t *testing.T) {
	cache := makeCache([]*Channel{
		{ID: 1, Priority: 10, Models: []string{"m"}},
		{ID: 2, Priority: 5, Models: []string{"m"}},
		{ID: 3, Priority: 5, Models: []string{"m"}},
	}, time.Now())

	assert.Equal(t, 2, Tiers(cache, "m"))
	assert.Equal(t, 0, Tiers(cache, "missing"))
}
