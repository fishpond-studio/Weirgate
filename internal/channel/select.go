package channel

import (
	"math/rand"
	"time"
)

// Selector picks a channel for a model at a given priority tier.
type Selector struct {
	// Skip reports whether a channel must be skipped for this request.
	// Nil means no filtering (M2; the rule engine plugs in here in M4).
	Skip func(ch *Channel) bool
	// Rand is the source of randomness; tests inject a deterministic one.
	Rand *rand.Rand
}

// NewSelector returns a Selector using the given random source.
func NewSelector(r *rand.Rand) *Selector {
	if r == nil {
		r = rand.New(rand.NewSource(time.Now().UnixNano()))
	}
	return &Selector{Rand: r}
}

// Select returns a channel for model at the given tier.
//
// Within the tier channels are sampled by weight without replacement, so a
// channel skipped by Skip does not get picked twice. Skipped channels do not
// consume an upstream attempt: the caller keeps the same tier and retries
// Select, or moves to the next tier when ErrTierExhausted is returned.
func (s *Selector) Select(cache *Cache, model string, tier int) (*Channel, error) {
	candidates := cache.Candidates(model)
	if len(candidates) == 0 {
		return nil, ErrModelNotFound
	}

	tiers := groupByPriority(candidates)
	if tier < 0 || tier >= len(tiers) {
		return nil, ErrChannelExhausted
	}

	pool := append([]*Channel(nil), tiers[tier]...)
	for len(pool) > 0 {
		ch := s.selectByWeight(pool)
		if s.Skip == nil || !s.Skip(ch) {
			return ch, nil
		}
		pool = removeChannel(pool, ch)
	}
	return nil, ErrTierExhausted
}

// Tiers reports how many priority tiers serve model.
func Tiers(cache *Cache, model string) int {
	return len(groupByPriority(cache.Candidates(model)))
}

// groupByPriority splits an ordered list into priority tiers.
func groupByPriority(sorted []*Channel) [][]*Channel {
	var tiers [][]*Channel
	var last int64
	for i, ch := range sorted {
		if i == 0 || ch.Priority != last {
			tiers = append(tiers, nil)
			last = ch.Priority
		}
		tiers[len(tiers)-1] = append(tiers[len(tiers)-1], ch)
	}
	return tiers
}

func removeChannel(pool []*Channel, target *Channel) []*Channel {
	for i, ch := range pool {
		if ch == target {
			return append(pool[:i], pool[i+1:]...)
		}
	}
	return pool
}

// selectByWeight samples one channel proportionally to weight.
//
// Two edge cases matter:
//   - every weight is zero: treat all channels as equal (100 each)
//   - the average weight is below 10: scale by 100 so the integer sampling
//     has enough resolution; relative probabilities are unchanged
func (s *Selector) selectByWeight(channels []*Channel) *Channel {
	sumWeight := 0
	for _, ch := range channels {
		sumWeight += ch.Weight
	}

	smoothingFactor := 1
	smoothingAdjustment := 0
	switch {
	case sumWeight == 0:
		sumWeight = len(channels) * 100
		smoothingAdjustment = 100
	case sumWeight/len(channels) < 10:
		smoothingFactor = 100
	}

	total := sumWeight * smoothingFactor
	r := s.Rand.Intn(total)
	for _, ch := range channels {
		r -= ch.Weight*smoothingFactor + smoothingAdjustment
		if r < 0 {
			return ch
		}
	}
	// Unreachable unless the weights changed under us; fall back to the last.
	return channels[len(channels)-1]
}
