// Package rules implements the six-type channel rule engine:
// time_window, reject, context_limit, usage_percent, concurrency, and cooldown.
package rules

import (
	"context"
	"time"

	"github.com/fishpond-studio/Weirgate/internal/channel"
)

// Lease represents an acquired resource (such as a concurrency slot) that
// must be released when the upstream attempt completes.
type Lease interface {
	Release()
}

// Capability identifies the AI operation a request performs.
type Capability string

const (
	CapabilityChat       Capability = "chat"
	CapabilityEmbeddings Capability = "embeddings"
)

// RequestMeta carries metadata needed for admission decisions.
type RequestMeta struct {
	Model                 string
	IsStream              bool
	RawBodyBytes          int
	EstimatedPromptTokens int
	Capability            Capability
	// MaxOutputTokens is the output budget the caller asked for. It only applies
	// when MaxOutputTokensSet is true; otherwise the channel rule decides.
	MaxOutputTokens    int
	MaxOutputTokensSet bool
	// GlobalDefaultMaxOutputTokens is the last-resort budget when neither the
	// caller nor the channel rule specifies one.
	GlobalDefaultMaxOutputTokens int
}

// Decision represents the outcome of an admission check.
type Decision struct {
	Allowed    bool
	HardReject bool // true only for context_limit: fail entire request immediately
	StatusCode int
	ErrorCode  string
	Message    string
	Leases     []Lease
	// IsProbe reports that this request was admitted as a half-open cooldown
	// probe; its outcome must be reported with the matching probe identity.
	IsProbe bool
	// ProbeID identifies this admission for cooldown probe ownership.
	ProbeID uint64
	// OutputBudget is the resolved output-token budget for this request; the
	// forwarding path must reuse it so admission and forwarding agree.
	OutputBudget int
}

// Outcome represents the result of an upstream attempt reported back to the engine.
type Outcome struct {
	StatusCode int
	EndReason  string // "done", "error", "incomplete", "client_gone"
	Latency    time.Duration
	Err        error
}

// UsageProvider supplies aggregated usage snapshot data for usage_percent rules.
type UsageProvider interface {
	// ChannelUsage returns current usage for the given dimensions and snapshot timestamp.
	// metric is "tokens" (prompt + completion) or "requests".
	ChannelUsage(channelID int64, model, basis, period, metric, timezone string, now time.Time) (used int64, updatedAt time.Time, ok bool)
}

// Metrics captures rule execution metrics.
type Metrics interface {
	RecordRuleFilter(ruleType, action string)
	SetCooldownOpen(count float64)
	IncrConcurrencyInflight(channelID string)
	DecrConcurrencyInflight(channelID string)
}

// RuleEngine evaluates admission rules and accepts attempt outcomes.
type RuleEngine interface {
	Check(ctx context.Context, ch *channel.Channel, meta RequestMeta) Decision
	Report(channelID int64, outcome Outcome)
}
