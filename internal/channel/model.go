// Package channel holds channel data, the process-local cache, and the
// scheduling algorithm.
package channel

import (
	"errors"
	"strings"
	"time"
)

// Protocol is the upstream channel type.
type Protocol string

// Supported upstream protocols.
const (
	ProtocolOpenAI Protocol = "openai"
	ProtocolClaude Protocol = "claude"
	ProtocolGemini Protocol = "gemini"
)

// Valid reports whether p is a supported protocol.
func (p Protocol) Valid() bool {
	switch p {
	case ProtocolOpenAI, ProtocolClaude, ProtocolGemini:
		return true
	}
	return false
}

// Status values stored in channels.status.
const (
	StatusEnabled  = 1
	StatusDisabled = 2
)

// Why a channel is disabled, stored in channels.disabled_reason.
//
// Only DisableReasonKeysExhausted grants automatic recovery: when a cooldown
// returns a key to the pool, a channel that went down solely because its pool
// ran dry comes back with it. A channel an admin disabled by hand, or one the
// channel-level auto-disable policy took down, stays down until an admin acts.
const (
	DisableReasonManual        = "manual"
	DisableReasonAuto          = "auto"
	DisableReasonKeysExhausted = "keys_exhausted"
)

// RuleType enumerates the supported rule kinds.
type RuleType string

// Supported rule types.
const (
	RuleTimeWindow   RuleType = "time_window"
	RuleUsagePercent RuleType = "usage_percent"
	RuleConcurrency  RuleType = "concurrency"
	RuleContextLimit RuleType = "context_limit"
	RuleCooldown     RuleType = "cooldown"
	RuleReject       RuleType = "reject"
)

// ValidRuleType reports whether t is a known rule type.
func ValidRuleType(t RuleType) bool {
	switch t {
	case RuleTimeWindow, RuleUsagePercent, RuleConcurrency, RuleContextLimit, RuleCooldown, RuleReject:
		return true
	}
	return false
}

// Rule is one enabled rule attached to a channel.
type Rule struct {
	ID        int64
	ChannelID int64
	Type      RuleType
	Config    []byte // raw JSON, parsed by the rule engine in M4
	Enabled   bool
}

// Channel is the fully resolved channel used on the request path.
type Channel struct {
	ID           int64
	OwnerID      int64
	Name         string
	Type         Protocol
	BaseURL      string
	Keys         []Key             // pool of upstream keys, Secret decrypted
	Models       []string          // routable model names; ModelMapping resolves them upstream
	ModelMapping map[string]string // public name -> upstream name
	Priority     int64
	Weight       int
	Status       int
	AutoDisable  AutoDisable
	KeyPolicy    KeyPolicy
	ProxyURLEnc  []byte // stored ciphertext
	ProxyURL     string // decrypted; empty means direct
	QuotaConfig  QuotaConfig
	QuotaKeyEnc  []byte // stored ciphertext
	QuotaKey     string // decrypted custom quota credential
	Rules        []Rule
	CreatedAt    time.Time
	UpdatedAt    time.Time
}

// UpstreamModel resolves the model name to send upstream.
//
// Mapping is applied per channel because different channels may map the same
// public name to different upstream models.
func (c *Channel) UpstreamModel(publicModel string) string {
	if mapped, ok := c.ModelMapping[publicModel]; ok && strings.TrimSpace(mapped) != "" {
		return mapped
	}
	return publicModel
}

// UsableKeys returns the keys eligible for routing, in pool order.
func (c *Channel) UsableKeys() []Key {
	out := make([]Key, 0, len(c.Keys))
	for _, k := range c.Keys {
		if k.Status == StatusEnabled && k.Secret != "" {
			out = append(out, k)
		}
	}
	return out
}

// HasUsableKey reports whether the channel can serve a request right now.
func (c *Channel) HasUsableKey() bool {
	for i := range c.Keys {
		if c.Keys[i].Status == StatusEnabled && c.Keys[i].Secret != "" {
			return true
		}
	}
	return false
}

// PrimaryKey returns the secret used by channel-scoped operations that act on
// the upstream account rather than on a routed request: connectivity tests,
// model fetching and quota probes. Routing selects per attempt instead.
func (c *Channel) PrimaryKey() string {
	for i := range c.Keys {
		if c.Keys[i].Status == StatusEnabled && c.Keys[i].Secret != "" {
			return c.Keys[i].Secret
		}
	}
	for i := range c.Keys {
		if c.Keys[i].Secret != "" {
			return c.Keys[i].Secret
		}
	}
	return ""
}

// KeyByID finds a decrypted key of this channel.
func (c *Channel) KeyByID(id int64) (Key, bool) {
	for i := range c.Keys {
		if c.Keys[i].ID == id {
			return c.Keys[i], true
		}
	}
	return Key{}, false
}

// Errors returned by the selector.
var (
	ErrModelNotFound    = errors.New("model not found")
	ErrChannelExhausted = errors.New("all priority tiers exhausted")
	ErrTierExhausted    = errors.New("priority tier exhausted")
)

// Cache is an immutable snapshot of routing data.
//
// It is swapped wholesale, so readers never observe a partially built view.
type Cache struct {
	byModel map[string][]*Channel
	byID    map[int64]*Channel
	builtAt time.Time
}

// BuiltAt reports when the snapshot was built.
func (c *Cache) BuiltAt() time.Time { return c.builtAt }

// Channel returns the channel with the given ID.
func (c *Cache) Channel(id int64) (*Channel, bool) {
	ch, ok := c.byID[id]
	return ch, ok
}

// Candidates returns the channels serving model, ordered by priority and weight.
// The slice must not be mutated by callers.
func (c *Cache) Candidates(model string) []*Channel { return c.byModel[model] }

// Models returns every public model name present in the snapshot.
func (c *Cache) Models() []string {
	out := make([]string, 0, len(c.byModel))
	for m := range c.byModel {
		out = append(out, m)
	}
	return out
}

// Len reports how many channels the snapshot holds.
func (c *Cache) Len() int { return len(c.byID) }

// ChannelIDs returns every channel ID in the snapshot, in unspecified order.
func (c *Cache) ChannelIDs() []int64 {
	out := make([]int64, 0, len(c.byID))
	for id := range c.byID {
		out = append(out, id)
	}
	return out
}

// Build assembles a cache snapshot from resolved channels.
//
// Channels whose abilities are disabled are excluded by the caller passing
// only enabled pairs; this function only orders them.
func Build(channels []*Channel, enabled map[int64][]string, now time.Time) *Cache {
	byID := make(map[int64]*Channel, len(channels))
	for _, ch := range channels {
		byID[ch.ID] = ch
	}

	byModel := make(map[string][]*Channel)
	for id, models := range enabled {
		ch, ok := byID[id]
		if !ok {
			continue
		}
		for _, m := range models {
			byModel[m] = append(byModel[m], ch)
		}
	}
	for _, list := range byModel {
		sortChannels(list)
	}

	return &Cache{byModel: byModel, byID: byID, builtAt: now}
}

func sortChannels(list []*Channel) {
	// Insertion sort is fine here: a model is served by a handful of channels
	// and the list is already close to sorted from the query.
	for i := 1; i < len(list); i++ {
		for j := i; j > 0 && less(list[j], list[j-1]); j-- {
			list[j], list[j-1] = list[j-1], list[j]
		}
	}
}

func less(a, b *Channel) bool {
	if a.Priority != b.Priority {
		return a.Priority > b.Priority
	}
	return a.Weight > b.Weight
}
