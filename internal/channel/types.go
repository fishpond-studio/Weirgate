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
	KeyEncrypted []byte
	Models       []string
	ModelMapping map[string]string
	Priority     int64
	Weight       int
	Status       int
	AutoDisable  AutoDisable
	ProxyURLEnc  []byte // encrypted proxy URL; nil means direct
	QuotaConfig  QuotaConfig
	QuotaKeyEnc  []byte // encrypted custom quota credential; nil means unset
	CreatedAt    time.Time
	UpdatedAt    time.Time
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
	KeyEncrypted []byte
	Models       []string
	ModelMapping map[string]string
	Priority     int64
	Weight       int
	Status       int
	AutoDisable  AutoDisable
	ProxyURLEnc  []byte
	QuotaConfig  QuotaConfig
	QuotaKeyEnc  []byte
	Audit        AuditEntry
}

// UpdateParams carries a partial update; nil fields are unchanged.
type UpdateParams struct {
	Name         *string
	BaseURL      *string
	KeyEncrypted []byte // nil means keep the existing key
	Models       []string
	ModelMapping map[string]string
	Priority     *int64
	Weight       *int
	Status       *int
	AutoDisable  *AutoDisable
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
)

// AsChannel converts a stored record into the request-path form.
func (r *Record) AsChannel() *Channel {
	mapping := r.ModelMapping
	if mapping == nil {
		mapping = map[string]string{}
	}
	return &Channel{
		ID:           r.ID,
		OwnerID:      r.OwnerID,
		Name:         r.Name,
		Type:         Protocol(r.Type),
		BaseURL:      r.BaseURL,
		KeyEncrypted: r.KeyEncrypted,
		Models:       r.Models,
		ModelMapping: mapping,
		Priority:     r.Priority,
		Weight:       r.Weight,
		Status:       r.Status,
		AutoDisable:  r.AutoDisable,
		ProxyURLEnc:  r.ProxyURLEnc,
		QuotaConfig:  r.QuotaConfig,
		QuotaKeyEnc:  r.QuotaKeyEnc,
		CreatedAt:    r.CreatedAt,
		UpdatedAt:    r.UpdatedAt,
	}
}
