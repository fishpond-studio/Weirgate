package relay

import (
	"context"
	"encoding/json"
	"net/http"
	"time"

	"github.com/fishpond-studio/Weirgate/internal/channel"
	"github.com/fishpond-studio/Weirgate/internal/rules"
	"github.com/fishpond-studio/Weirgate/protocol/canon"
)

// EntryProtocol identifies the inbound wire protocol spoken by the client.
type EntryProtocol string

const (
	EntryOpenAI          EntryProtocol = "openai"
	EntryAnthropic       EntryProtocol = "anthropic"
	EntryOpenAIResponses EntryProtocol = "openai_responses"
)

// Capability identifies the AI operation requested by the client.
type Capability string

const (
	CapabilityChat       Capability = "chat"
	CapabilityEmbeddings Capability = "embeddings"
)

// RequestContext holds the immutable input constructed once per inbound request.
type RequestContext struct {
	RequestID       string
	EntryProtocol   EntryProtocol
	Capability      Capability
	RawBody         []byte
	Parsed          any // *dto.ChatRequest | *dto.EmbeddingRequest | *dto.ClaudeRequest
	CanonChat       *canon.ChatRequest
	CanonEmbed      *canon.EmbeddingRequest
	RequestedModel  string
	Model           string // resolved public model in abilities
	IsStream        bool
	IsTest          bool // true for POST /api/channels/{id}/test
	UserID          int64
	TokenID         int64
	DailyTokenLimit int64
	ClientIP        string
	StartedAt       time.Time
}

// AttemptState holds mutable state for a single upstream attempt.
// A fresh AttemptState is constructed on every retry so stale state never leaks.
type AttemptState struct {
	Index         int
	Channel       *channel.Channel
	KeyID         int64
	APIKey        string
	Priority      int64
	UpstreamModel string
	UpstreamURL   string
	StartedAt     time.Time
	RuleLeases    []RuleLease
	// ProbeID is non-zero when this attempt is the half-open cooldown probe.
	ProbeID uint64
	// OutputBudget is the output-token budget resolved at admission; forwarding
	// uses this exact value so admission and forwarding cannot disagree.
	OutputBudget int
	Err          *GatewayError
}

// ReleaseLeases releases all rule leases acquired for this attempt.
func (a *AttemptState) ReleaseLeases() {
	for _, l := range a.RuleLeases {
		if l != nil {
			l.Release()
		}
	}
	a.RuleLeases = nil
}

// UsageRecord is the write-once summary emitted when a request finishes.
type UsageRecord struct {
	RequestID        string
	UserID           int64
	TokenID          int64
	DailyTokenLimit  int64 // daily budget at request time; quota-only, not stored in usage_logs
	ChannelID        int64
	EntryProtocol    string
	Kind             string
	Model            string
	UpstreamModel    string
	IsStream         bool
	PromptTokens     int
	CompletionTokens int
	CacheReadTokens  int
	CacheWriteTokens int
	StatusCode       int
	ErrorCode        string
	EndReason        string
	LatencyMs        int
	FirstTokenMs     int
	RetryCount       int
	UpstreamError    string
	CreatedAt        time.Time
}

// UsageRecorder accepts completed UsageRecords asynchronously.
type UsageRecorder interface {
	Enqueue(rec UsageRecord)
}

// NoopUsageRecorder discards usage records (used before M5 lands).
type NoopUsageRecorder struct{}

func (NoopUsageRecorder) Enqueue(UsageRecord) {}

// RuleLease represents an acquired rule resource (such as a concurrency slot)
// that must be released when an attempt finishes.
type RuleLease interface {
	Release()
}

// RuleRequestMeta summarizes a request for rule admission checks.
type RuleRequestMeta struct {
	Model                 string
	IsStream              bool
	RawBodyBytes          int
	EstimatedPromptTokens int
	Capability            rules.Capability
	// MaxOutputTokens is only meaningful when MaxOutputTokensSet is true, so the
	// channel rule's default applies when the caller omitted it.
	MaxOutputTokens    int
	MaxOutputTokensSet bool
	// GlobalDefaultMaxOutputTokens is the last-resort output budget, used when
	// neither the caller nor the channel rule specifies one.
	GlobalDefaultMaxOutputTokens int
}

// RuleDecision is the admission result returned by RuleEngine.Check.
type RuleDecision struct {
	Allowed    bool
	HardReject bool
	Error      *GatewayError
	Leases     []RuleLease
	// IsProbe marks a request admitted as a half-open cooldown probe.
	IsProbe bool
	// ProbeID identifies the admission for probe ownership.
	ProbeID uint64
	// OutputBudget is the resolved output-token budget used for admission; the
	// forwarding path must use the same value.
	OutputBudget int
}

// AttemptOutcome reports the result of an upstream attempt back to RuleEngine.
type AttemptOutcome struct {
	StatusCode int
	EndReason  StreamEndReason
	Latency    time.Duration
	Err        error
}

// RuleEngine evaluates per-channel admission rules and records attempt outcomes.
type RuleEngine interface {
	Check(ctx context.Context, ch *channel.Channel, meta RuleRequestMeta) RuleDecision
	Report(channelID int64, outcome AttemptOutcome)
}

// NoopRuleEngine allows every channel and ignores outcomes (used before M4 lands).
type NoopRuleEngine struct{}

func (NoopRuleEngine) Check(context.Context, *channel.Channel, RuleRequestMeta) RuleDecision {
	return RuleDecision{Allowed: true}
}

func (NoopRuleEngine) Report(int64, AttemptOutcome) {}

// GatewayError represents a structured error produced or normalized by the gateway.
type GatewayError struct {
	Code            string // e.g. "invalid_request", "model_not_found", "upstream_error"
	Status          int    // HTTP status returned to client
	Message         string // client-safe message
	UpstreamType    string // optional upstream error type for 4xx passthrough
	Retryable       bool   // whether another priority tier may be tried
	Cause           error  // internal cause for logs only
	UpstreamSummary string // sanitized summary for usage_logs.upstream_error
}

func (e *GatewayError) Error() string {
	if e == nil {
		return ""
	}
	if e.Cause != nil {
		return e.Code + ": " + e.Cause.Error()
	}
	return e.Code + ": " + e.Message
}

// Safe5xxMessage is the generic client-facing message for all 5xx upstream failures.
const Safe5xxMessage = "The upstream service is temporarily unavailable. Please retry later."

// WriteProtocolError writes gwErr in the error envelope expected by entry.
func WriteProtocolError(w http.ResponseWriter, entry EntryProtocol, gwErr *GatewayError) {
	status := gwErr.Status
	if status <= 0 {
		status = http.StatusInternalServerError
	}
	msg := gwErr.Message
	if status >= 500 && gwErr.Code != "rule_rejected" {
		if msg == "" {
			msg = Safe5xxMessage
		}
	}

	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)

	switch entry {
	case EntryAnthropic:
		_ = json.NewEncoder(w).Encode(map[string]any{
			"type": "error",
			"error": map[string]any{
				"type":    claudeErrorType(gwErr.Code, status),
				"message": msg,
			},
		})
	default:
		_ = json.NewEncoder(w).Encode(map[string]any{
			"error": map[string]any{
				"message": msg,
				"type":    openAIErrorType(gwErr.Code, status, gwErr.UpstreamType),
				"code":    gwErr.Code,
				"param":   nil,
			},
		})
	}
}

func openAIErrorType(code string, status int, upstreamType string) string {
	if status >= 400 && status < 500 && upstreamType != "" {
		return upstreamType
	}
	switch code {
	case "invalid_request", "context_limit_exceeded", "model_not_found":
		return "invalid_request_error"
	case "unauthorized":
		return "authentication_error"
	case "forbidden", "csrf_rejected":
		return "permission_error"
	case "rate_limited":
		return "rate_limit_error"
	case "rule_rejected":
		return "api_error"
	default:
		return "server_error"
	}
}

func claudeErrorType(code string, status int) string {
	switch code {
	case "invalid_request", "context_limit_exceeded":
		return "invalid_request_error"
	case "unauthorized":
		return "authentication_error"
	case "forbidden", "csrf_rejected":
		return "permission_error"
	case "model_not_found":
		return "not_found_error"
	case "rate_limited":
		return "rate_limit_error"
	default:
		if status == http.StatusNotFound {
			return "not_found_error"
		}
		return "api_error"
	}
}
