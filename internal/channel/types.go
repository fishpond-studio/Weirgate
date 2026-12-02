package channel

import (
	"encoding/json"
	"errors"
	"time"
)

// Persistence-facing types live here so both the store and the HTTP layer can
// depend on them without importing each other.

// Record is the stored form of a channel.
type Record struct {
	ID           int64
	OwnerID      int64
	OwnerName    string
	Name         string
	Type         string
	BaseURL      string
	Keys         []KeyRecord
	Models       []string
	ModelMapping map[string]string
	Priority     int64
	Weight       int
	Status       int
	// DisabledReason is empty while the channel is enabled; see DisableReason*.
	DisabledReason string
	AutoDisable    AutoDisable
	KeyPolicy      KeyPolicy
	ProxyURLEnc    []byte // encrypted proxy URL; nil means direct
	QuotaConfig    QuotaConfig
	QuotaKeyEnc    []byte // encrypted custom quota credential; nil means unset
	CreatedAt      time.Time
	UpdatedAt      time.Time
}

// KeyRecord is one stored upstream API key of a channel.
type KeyRecord struct {
	ID            int64
	Position      int
	Label         string
	KeyEncrypted  []byte
	Weight        int
	Status        int
	DisabledAt    *time.Time
	DisabledUntil *time.Time
	CreatedAt     time.Time
	UpdatedAt     time.Time
}

// KeyChange is one entry of a full key-list sync: ID 0 inserts, a non-zero ID
// updates that stored key, and any stored key absent from the list is deleted.
// KeyEncrypted nil on an existing key keeps the stored secret, so a form save
// never has to echo a key back. Status is deliberately not settable here:
// auto-disabled keys are recovered through the dedicated endpoint, not as a
// side effect of editing the channel.
type KeyChange struct {
	ID           int64
	Label        string
	KeyEncrypted []byte
	Weight       int
}

// Key is a decrypted key on the request path.
type Key struct {
	ID     int64
	Label  string
	Secret string
	Weight int
	Status int
}

// AutoDisable is the per-channel failure policy evaluated by the relay.
// A channel is disabled after Threshold consecutive condition-matching
// failures; recovery is manual. LatencySeconds 0 disables the latency check.
type AutoDisable struct {
	Enabled        bool     `json:"enabled"`
	Threshold      int      `json:"threshold"`
	LatencySeconds float64  `json:"latency_seconds"`
	StatusCodes    []int    `json:"status_codes"`
	Keywords       []string `json:"keywords"`
}

// Key scheduling strategies.
const (
	KeyStrategyRoundRobin         = "round_robin"
	KeyStrategyWeightedRoundRobin = "weighted_round_robin"
	KeyStrategyRandom             = "random"
	KeyStrategyWeightedRandom     = "weighted_random"
	KeyStrategyLeastUsed          = "least_used"
)

// ValidKeyStrategy reports whether s is a known key scheduling strategy.
func ValidKeyStrategy(s string) bool {
	switch s {
	case KeyStrategyRoundRobin, KeyStrategyWeightedRoundRobin,
		KeyStrategyRandom, KeyStrategyWeightedRandom, KeyStrategyLeastUsed:
		return true
	}
	return false
}

// KeyPolicy is how a channel spreads requests over its key pool and when a
// failing key is taken out of rotation.
type KeyPolicy struct {
	Strategy        string         `json:"strategy"`
	AutoDisable     KeyAutoDisable `json:"auto_disable"`
	CooldownMinutes int            `json:"cooldown_minutes"`
}

// KeyAutoDisable is the per-key failure policy. A key is disabled after
// Threshold consecutive condition-matching failures.
//
// The conditions are separate from the channel-level AutoDisable on purpose:
// the channel defaults match nothing, which would silently turn key-level
// auto-disable into a no-op, and a slow key is not a dead key so there is no
// latency condition here.
type KeyAutoDisable struct {
	Enabled     bool     `json:"enabled"`
	Threshold   int      `json:"threshold"`
	StatusCodes []int    `json:"status_codes"`
	Keywords    []string `json:"keywords"`
}

// Cooldown reports how long an auto-disabled key stays out of rotation.
// Zero means recovery is manual.
func (p KeyPolicy) Cooldown() time.Duration {
	return time.Duration(p.CooldownMinutes) * time.Minute
}

// Normalize fills defaults so stored and in-memory forms agree.
func (p KeyPolicy) Normalize() KeyPolicy {
	if !ValidKeyStrategy(p.Strategy) {
		p.Strategy = KeyStrategyRoundRobin
	}
	if p.AutoDisable.Threshold < 1 {
		p.AutoDisable.Threshold = 3
	}
	if p.AutoDisable.StatusCodes == nil {
		p.AutoDisable.StatusCodes = []int{401, 403}
	}
	if p.AutoDisable.Keywords == nil {
		p.AutoDisable.Keywords = []string{}
	}
	if p.CooldownMinutes < 0 {
		p.CooldownMinutes = 0
	}
	return p
}

// AuditEntry is a management action recorded alongside the change.
type AuditEntry struct {
	ActorUserID int64
	Action      string
	ObjectType  string
	ObjectID    string
	Before      any
	After       any
	IP          string
}

// AuditLogInfo is one persisted audit record. Before/After are redacted
// at write time and served as-is.
type AuditLogInfo struct {
	ID          int64
	ActorUserID *int64
	Action      string
	ObjectType  string
	ObjectID    string
	Before      json.RawMessage
	After       json.RawMessage
	IP          string
	CreatedAt   time.Time
}

// AuditFilter narrows an audit log listing.
type AuditFilter struct {
	ActorUserID *int64
	ObjectType  string
	ObjectID    string
	Start       *time.Time
	End         *time.Time
	Page        int
	Size        int
}

// Limit returns the effective page size.
func (f AuditFilter) Limit() int {
	if f.Size <= 0 || f.Size > 100 {
		return 50
	}
	return f.Size
}

// Offset returns the row offset for the requested page.
func (f AuditFilter) Offset() int {
	if f.Page <= 1 {
		return 0
	}
	return (f.Page - 1) * f.Limit()
}

// CreateParams carries a validated channel create request.
type CreateParams struct {
	OwnerID      int64
	Name         string
	Type         string
	BaseURL      string
	Keys         []KeyChange
	Models       []string
	ModelMapping map[string]string
	Priority     int64
	Weight       int
	Status       int
	AutoDisable  AutoDisable
	KeyPolicy    KeyPolicy
	ProxyURLEnc  []byte
	QuotaConfig  QuotaConfig
	QuotaKeyEnc  []byte
	Audit        AuditEntry
}

// UpdateParams carries a partial update; nil fields are unchanged.
type UpdateParams struct {
	Name         *string
	BaseURL      *string
	Keys         []KeyChange // nil keeps the existing pool; otherwise a full sync
	Models       []string
	ModelMapping map[string]string
	Priority     *int64
	Weight       *int
	Status       *int
	AutoDisable  *AutoDisable
	KeyPolicy    *KeyPolicy
	ProxyURLEnc  []byte // nil means keep the existing proxy
	QuotaConfig  *QuotaConfig
	QuotaKeyEnc  []byte // nil means keep the existing quota credential
	Audit        AuditEntry
}

// Filter narrows a channel listing.
type Filter struct {
	Type   string
	Model  string
	Status *int
	Owner  *int64
	Page   int
	Size   int
}

// Limit returns the effective page size.
func (f Filter) Limit() int {
	if f.Size <= 0 || f.Size > 100 {
		return 50
	}
	return f.Size
}

// Offset returns the row offset for the requested page.
func (f Filter) Offset() int {
	if f.Page <= 1 {
		return 0
	}
	return (f.Page - 1) * f.Limit()
}

// Repository errors surfaced to handlers.
var (
	ErrNameTaken    = errors.New("channel name already exists")
	ErrNotFound     = errors.New("channel not found")
	ErrRuleNotFound = errors.New("rule not found")
	// ErrNoKeys means a write would leave a channel without any upstream key.
	ErrNoKeys = errors.New("channel requires at least one API key")
	// ErrKeyNotFound means the key does not belong to the channel.
	ErrKeyNotFound = errors.New("channel key not found")
)

// PrimaryKeyRecord returns the first usable key, falling back to the first key
// of any status.
//
// Channel-scoped operations that act on the upstream account rather than on a
// routed request (connectivity test, model fetch, quota probe) use it; routing
// selects per attempt instead.
func (r *Record) PrimaryKeyRecord() (KeyRecord, bool) {
	if len(r.Keys) == 0 {
		return KeyRecord{}, false
	}
	for _, k := range r.Keys {
		if k.Status == StatusEnabled {
			return k, true
		}
	}
	return r.Keys[0], true
}

// PrimaryKeyEncrypted returns the ciphertext of the primary key.
func (r *Record) PrimaryKeyEncrypted() []byte {
	k, ok := r.PrimaryKeyRecord()
	if !ok {
		return nil
	}
	return k.KeyEncrypted
}

// KeyByID finds a stored key of this channel.
func (r *Record) KeyByID(id int64) (KeyRecord, bool) {
	for _, k := range r.Keys {
		if k.ID == id {
			return k, true
		}
	}
	return KeyRecord{}, false
}

// AsChannel converts a stored record into the request-path form.
//
// Key secrets stay encrypted here; the cache decrypts them because it is the
// only place that holds a Decrypter on the routing path.
func (r *Record) AsChannel() *Channel {
	mapping := r.ModelMapping
	if mapping == nil {
		mapping = map[string]string{}
	}
	keys := make([]Key, 0, len(r.Keys))
	for _, k := range r.Keys {
		keys = append(keys, Key{
			ID:     k.ID,
			Label:  k.Label,
			Weight: k.Weight,
			Status: k.Status,
		})
	}
	return &Channel{
		ID:           r.ID,
		OwnerID:      r.OwnerID,
		Name:         r.Name,
		Type:         Protocol(r.Type),
		BaseURL:      r.BaseURL,
		Keys:         keys,
		Models:       r.Models,
		ModelMapping: mapping,
		Priority:     r.Priority,
		Weight:       r.Weight,
		Status:       r.Status,
		AutoDisable:  r.AutoDisable,
		KeyPolicy:    r.KeyPolicy,
		ProxyURLEnc:  r.ProxyURLEnc,
		QuotaConfig:  r.QuotaConfig,
		QuotaKeyEnc:  r.QuotaKeyEnc,
		CreatedAt:    r.CreatedAt,
		UpdatedAt:    r.UpdatedAt,
	}
}
