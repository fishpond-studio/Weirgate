package channel

import (
	"math/rand"
	"sync"
)

// KeyPicker chooses one key from a channel's pool for a single attempt.
//
// Rotation state lives here instead of in the cache: the cache snapshot is
// rebuilt wholesale every few seconds, and a rebuild must not restart the
// rotation or drain a key's share of the traffic. In-flight counts are
// process-local, so least_used balances within one replica's view.
type KeyPicker struct {
	mu       sync.Mutex
	cursors  map[int64]uint64
	inflight map[int64]map[int64]int // channel ID -> key ID -> in-flight attempts
}

// NewKeyPicker returns a picker with no rotation state.
func NewKeyPicker() *KeyPicker {
	return &KeyPicker{
		cursors:  map[int64]uint64{},
		inflight: map[int64]map[int64]int{},
	}
}

// Pick selects one usable key according to the channel's strategy.
//
// It reports false only when the pool has no usable key, so a caller that
// checked HasUsableKey on the same immutable snapshot can treat the key as
// always available.
func (p *KeyPicker) Pick(ch *Channel, rng *rand.Rand) (Key, bool) {
	usable := ch.UsableKeys()
	if len(usable) == 0 {
		return Key{}, false
	}
	if len(usable) == 1 {
		return usable[0], true
	}

	switch ch.KeyPolicy.Strategy {
	case KeyStrategyWeightedRoundRobin:
		if k, ok := p.pickWeightedRoundRobin(ch.ID, usable); ok {
			return k, true
		}
		return p.pickRoundRobin(ch.ID, usable), true
	case KeyStrategyRandom:
		return usable[rng.Intn(len(usable))], true
	case KeyStrategyWeightedRandom:
		return usable[pickWeightedRandom(usable, rng)], true
	case KeyStrategyLeastUsed:
		return p.pickLeastUsed(ch.ID, usable), true
	default:
		return p.pickRoundRobin(ch.ID, usable), true
	}
}

// Acquire marks one in-flight attempt against a key.
func (p *KeyPicker) Acquire(channelID, keyID int64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	byKey, ok := p.inflight[channelID]
	if !ok {
		byKey = map[int64]int{}
		p.inflight[channelID] = byKey
	}
	byKey[keyID]++
}

// Release ends one in-flight attempt. Releasing an unknown key is a no-op so a
// double release cannot drive a counter negative.
func (p *KeyPicker) Release(channelID, keyID int64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	byKey, ok := p.inflight[channelID]
	if !ok {
		return
	}
	if byKey[keyID] <= 1 {
		delete(byKey, keyID)
		if len(byKey) == 0 {
			delete(p.inflight, channelID)
		}
		return
	}
	byKey[keyID]--
}

// InFlight reports how many attempts a key currently has outstanding.
func (p *KeyPicker) InFlight(channelID, keyID int64) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.inflight[channelID][keyID]
}

func (p *KeyPicker) nextCursor(channelID int64) uint64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	cur := p.cursors[channelID]
	p.cursors[channelID] = cur + 1
	return cur
}

func (p *KeyPicker) pickRoundRobin(channelID int64, usable []Key) Key {
	return usable[p.nextCursor(channelID)%uint64(len(usable))]
}

// pickWeightedRoundRobin maps a monotonic cursor onto the cumulative weight
// axis, which spreads requests in exact proportion to the weights.
//
// It reports false when every weight is zero, leaving the caller to fall back
// to plain round-robin.
func (p *KeyPicker) pickWeightedRoundRobin(channelID int64, usable []Key) (Key, bool) {
	total := 0
	for i := range usable {
		total += usable[i].Weight
	}
	if total <= 0 {
		return Key{}, false
	}
	slot := int(p.nextCursor(channelID) % uint64(total))
	for i := range usable {
		slot -= usable[i].Weight
		if slot < 0 {
			return usable[i], true
		}
	}
	return usable[len(usable)-1], true
}

// pickLeastUsed takes the key with the fewest outstanding attempts.
//
// Keys tied at the minimum load rotate instead of falling back to pool order:
// an idle pool has every key at zero, so a fixed tie-break would send all
// sequential traffic to the first key and silently defeat the strategy. Weight
// still shapes the tie, proportionally, when it is set.
func (p *KeyPicker) pickLeastUsed(channelID int64, usable []Key) Key {
	p.mu.Lock()
	byKey := p.inflight[channelID]
	minLoad := byKey[usable[0].ID]
	for i := 1; i < len(usable); i++ {
		if load := byKey[usable[i].ID]; load < minLoad {
			minLoad = load
		}
	}
	tied := make([]Key, 0, len(usable))
	for _, k := range usable {
		if byKey[k.ID] == minLoad {
			tied = append(tied, k)
		}
	}
	p.mu.Unlock()

	if len(tied) == 1 {
		return tied[0]
	}
	if k, ok := p.pickWeightedRoundRobin(channelID, tied); ok {
		return k
	}
	return p.pickRoundRobin(channelID, tied)
}

// pickWeightedRandom samples an index proportionally to weight.
//
// Zero total weight means "all equal". A low average weight is scaled up so
// integer sampling keeps enough resolution; relative probabilities are
// unchanged. Mirrors selectByWeight for channels.
func pickWeightedRandom(keys []Key, rng *rand.Rand) int {
	sum := 0
	for i := range keys {
		sum += keys[i].Weight
	}

	scale, adjustment := 1, 0
	switch {
	case sum == 0:
		sum = len(keys) * 100
		adjustment = 100
	case sum/len(keys) < 10:
		scale = 100
	}

	r := rng.Intn(sum * scale)
	for i := range keys {
		r -= keys[i].Weight*scale + adjustment
		if r < 0 {
			return i
		}
	}
	return len(keys) - 1
}
