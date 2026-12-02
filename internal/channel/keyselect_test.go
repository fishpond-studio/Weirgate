package channel

import (
	"encoding/json"
	"math/rand"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// pool builds a channel with n enabled keys, optionally weighted.
func pool(strategy string, weights ...int) *Channel {
	keys := make([]Key, 0, len(weights))
	for i, w := range weights {
		keys = append(keys, Key{
			ID:     int64(i + 1),
			Secret: "k",
			Weight: w,
			Status: StatusEnabled,
		})
	}
	return &Channel{ID: 1, Keys: keys, KeyPolicy: KeyPolicy{Strategy: strategy}}
}

func TestKeyPicker_SingleKeyPoolSkipsStrategy(t *testing.T) {
	t.Parallel()
	p := NewKeyPicker()
	ch := pool(KeyStrategyLeastUsed, 0)

	for i := 0; i < 5; i++ {
		key, ok := p.Pick(ch, rand.New(rand.NewSource(1)))
		require.True(t, ok)
		assert.Equal(t, int64(1), key.ID)
	}
}

func TestKeyPicker_EmptyPoolReportsUnavailable(t *testing.T) {
	t.Parallel()
	p := NewKeyPicker()

	_, ok := p.Pick(pool(KeyStrategyRoundRobin), rand.New(rand.NewSource(1)))
	assert.False(t, ok)

	drained := pool(KeyStrategyRoundRobin, 0, 0)
	drained.Keys[0].Status = StatusDisabled
	drained.Keys[1].Status = StatusDisabled
	assert.False(t, drained.HasUsableKey())
	_, ok = p.Pick(drained, rand.New(rand.NewSource(1)))
	assert.False(t, ok)
}

func TestKeyPicker_RoundRobinCyclesEveryKeyInOrder(t *testing.T) {
	t.Parallel()
	p := NewKeyPicker()
	ch := pool(KeyStrategyRoundRobin, 0, 0, 0)

	seen := make([]int64, 0, 9)
	for i := 0; i < 9; i++ {
		key, ok := p.Pick(ch, rand.New(rand.NewSource(1)))
		require.True(t, ok)
		seen = append(seen, key.ID)
	}
	assert.Equal(t, []int64{1, 2, 3, 1, 2, 3, 1, 2, 3}, seen)
}

func TestKeyPicker_RoundRobinSkipsDisabledKeys(t *testing.T) {
	t.Parallel()
	p := NewKeyPicker()
	ch := pool(KeyStrategyRoundRobin, 0, 0, 0)
	ch.Keys[1].Status = StatusDisabled

	seen := make([]int64, 0, 4)
	for i := 0; i < 4; i++ {
		key, ok := p.Pick(ch, rand.New(rand.NewSource(1)))
		require.True(t, ok)
		seen = append(seen, key.ID)
	}
	assert.Equal(t, []int64{1, 3, 1, 3}, seen, "a disabled key must leave the rotation entirely")
}

func TestKeyPicker_WeightedRoundRobinIsProportional(t *testing.T) {
	t.Parallel()
	p := NewKeyPicker()
	ch := pool(KeyStrategyWeightedRoundRobin, 1, 3)

	counts := map[int64]int{}
	for i := 0; i < 400; i++ {
		key, ok := p.Pick(ch, rand.New(rand.NewSource(1)))
		require.True(t, ok)
		counts[key.ID]++
	}
	// Exact proportions, not statistical: the cursor walks the weight axis.
	assert.Equal(t, 100, counts[1])
	assert.Equal(t, 300, counts[2])
}

func TestKeyPicker_WeightedRoundRobinFallsBackWhenAllWeightsZero(t *testing.T) {
	t.Parallel()
	p := NewKeyPicker()
	ch := pool(KeyStrategyWeightedRoundRobin, 0, 0)

	first, ok := p.Pick(ch, rand.New(rand.NewSource(1)))
	require.True(t, ok)
	second, ok := p.Pick(ch, rand.New(rand.NewSource(1)))
	require.True(t, ok)
	assert.NotEqual(t, first.ID, second.ID, "zero weights must degrade to plain round-robin")
}

func TestKeyPicker_RandomCoversEveryKey(t *testing.T) {
	t.Parallel()
	p := NewKeyPicker()
	ch := pool(KeyStrategyRandom, 0, 0, 0, 0)
	rng := rand.New(rand.NewSource(42))

	seen := map[int64]int{}
	for i := 0; i < 4000; i++ {
		key, ok := p.Pick(ch, rng)
		require.True(t, ok)
		seen[key.ID]++
	}
	assert.Len(t, seen, 4)
	for id, n := range seen {
		assert.Greater(t, n, 700, "key %d was starved", id)
	}
}

func TestKeyPicker_WeightedRandomRespectsWeights(t *testing.T) {
	t.Parallel()
	p := NewKeyPicker()
	ch := pool(KeyStrategyWeightedRandom, 10, 90)
	rng := rand.New(rand.NewSource(7))

	counts := map[int64]int{}
	const trials = 20000
	for i := 0; i < trials; i++ {
		key, ok := p.Pick(ch, rng)
		require.True(t, ok)
		counts[key.ID]++
	}
	share := float64(counts[2]) / trials
	assert.InDelta(t, 0.9, share, 0.02)
}

func TestKeyPicker_LeastUsedFollowsInFlightCount(t *testing.T) {
	t.Parallel()
	p := NewKeyPicker()
	ch := pool(KeyStrategyLeastUsed, 0, 0, 0)
	rng := rand.New(rand.NewSource(1))

	// Hold two attempts on key 1: the picker must route around it.
	p.Acquire(ch.ID, 1)
	p.Acquire(ch.ID, 1)
	assert.Equal(t, 2, p.InFlight(ch.ID, 1))

	seen := map[int64]int{}
	for i := 0; i < 6; i++ {
		key, ok := p.Pick(ch, rng)
		require.True(t, ok)
		seen[key.ID]++
	}
	assert.Zero(t, seen[1], "the busiest key must not be picked while others are idle")
	assert.Equal(t, 6, seen[2]+seen[3])

	// Releasing below zero must not corrupt the counter.
	p.Release(ch.ID, 1)
	p.Release(ch.ID, 1)
	p.Release(ch.ID, 1)
	assert.Equal(t, 0, p.InFlight(ch.ID, 1))
}

func TestKeyPicker_LeastUsedRotatesWhenIdle(t *testing.T) {
	t.Parallel()
	p := NewKeyPicker()
	ch := pool(KeyStrategyLeastUsed, 0, 0, 0)
	rng := rand.New(rand.NewSource(1))

	// Sequential traffic: every attempt finishes before the next starts, so the
	// whole pool sits at zero load. A fixed tie-break would send all of it to
	// the first key and silently defeat the strategy.
	counts := map[int64]int{}
	for i := 0; i < 30; i++ {
		key, ok := p.Pick(ch, rng)
		require.True(t, ok)
		counts[key.ID]++
		p.Acquire(ch.ID, key.ID)
		p.Release(ch.ID, key.ID)
	}
	assert.Equal(t, map[int64]int{1: 10, 2: 10, 3: 10}, counts)
}

func TestKeyPicker_LeastUsedTieBreaksByWeightProportionally(t *testing.T) {
	t.Parallel()
	p := NewKeyPicker()
	ch := pool(KeyStrategyLeastUsed, 1, 9)
	rng := rand.New(rand.NewSource(1))

	counts := map[int64]int{}
	for i := 0; i < 100; i++ {
		key, ok := p.Pick(ch, rng)
		require.True(t, ok)
		counts[key.ID]++
		p.Acquire(ch.ID, key.ID)
		p.Release(ch.ID, key.ID)
	}
	assert.Equal(t, 10, counts[1], "weight still shapes the tie, proportionally")
	assert.Equal(t, 90, counts[2])
}

func TestKeyPicker_CursorSurvivesPoolChanges(t *testing.T) {
	t.Parallel()
	p := NewKeyPicker()
	ch := pool(KeyStrategyRoundRobin, 0, 0, 0)
	for i := 0; i < 5; i++ {
		_, ok := p.Pick(ch, rand.New(rand.NewSource(1)))
		require.True(t, ok)
	}

	// A rebuilt snapshot hands over a shorter pool; the cursor must wrap
	// instead of panicking or stalling on one key.
	shrunk := pool(KeyStrategyRoundRobin, 0, 0)
	shrunk.ID = ch.ID
	counts := map[int64]int{}
	for i := 0; i < 10; i++ {
		key, ok := p.Pick(shrunk, rand.New(rand.NewSource(1)))
		require.True(t, ok)
		counts[key.ID]++
	}
	assert.Len(t, counts, 2)
}

func TestKeyPolicy_NormalizeFillsDefaults(t *testing.T) {
	t.Parallel()

	assert.Equal(t, KeyStrategyRoundRobin, KeyPolicy{}.Normalize().Strategy)
	assert.Equal(t, 3, KeyPolicy{}.Normalize().AutoDisable.Threshold)
	assert.Equal(t, KeyStrategyRoundRobin, KeyPolicy{Strategy: "nonsense"}.Normalize().Strategy)
	assert.Equal(t, 0, KeyPolicy{CooldownMinutes: -5}.Normalize().CooldownMinutes)
	assert.Equal(t, []int{401, 403}, KeyPolicy{}.Normalize().AutoDisable.StatusCodes)
}

func TestKeyPolicy_NormalizeStatusCodeDefaultPreservesExplicitEmpty(t *testing.T) {
	var omitted, empty KeyPolicy
	require.NoError(t, json.Unmarshal([]byte(`{"auto_disable":{}}`), &omitted))
	require.NoError(t, json.Unmarshal([]byte(`{"auto_disable":{"status_codes":[]}}`), &empty))

	assert.Equal(t, []int{401, 403}, omitted.Normalize().AutoDisable.StatusCodes)
	assert.Empty(t, empty.Normalize().AutoDisable.StatusCodes,
		"an explicitly empty status list disables status-code matching")
}

func TestValidKeyStrategy(t *testing.T) {
	t.Parallel()

	for _, s := range []string{
		KeyStrategyRoundRobin, KeyStrategyWeightedRoundRobin,
		KeyStrategyRandom, KeyStrategyWeightedRandom, KeyStrategyLeastUsed,
	} {
		assert.True(t, ValidKeyStrategy(s), s)
	}
	assert.False(t, ValidKeyStrategy(""))
	assert.False(t, ValidKeyStrategy("sticky"))
}
