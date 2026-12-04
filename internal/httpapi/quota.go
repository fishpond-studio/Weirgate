package httpapi

import (
	"context"
	"log/slog"

	"github.com/fishpond-studio/Weirgate/internal/relay"
)

// DailyQuotaGate decides whether a token may start a request. It is checked
// once before the relay runs; the spend itself is recorded from the usage
// record afterwards (see quotaRecorder).
type DailyQuotaGate interface {
	// Exhausted reports whether the token has met its daily ceiling. A token
	// id with no configured limit is never exhausted.
	Exhausted(ctx context.Context, tokenID int64, limit int64) (bool, error)
}

// DailyQuotaWriter adds a request's token spend to the token's daily counter.
type DailyQuotaWriter interface {
	Add(ctx context.Context, tokenID int64, tokens int64) error
}

// quotaRecorder wraps a relay usage recorder and mirrors each record's token
// spend into the daily quota counter.
//
// Doing this at the recorder rather than per handler means every entry point —
// chat, responses, embeddings, messages, streaming or not — is covered once.
// The counter drives admission only; usage_logs stays the accounting source of
// truth, so a Redis failure here degrades the budget check, never the record.
type quotaRecorder struct {
	inner  relay.UsageRecorder
	quota  DailyQuotaWriter
	logger *slog.Logger
}

// NewQuotaRecorder wraps inner so token spend also feeds q.
func NewQuotaRecorder(inner relay.UsageRecorder, q DailyQuotaWriter, logger *slog.Logger) relay.UsageRecorder {
	if q == nil || inner == nil {
		return inner
	}
	if logger == nil {
		logger = slog.Default()
	}
	return &quotaRecorder{inner: inner, quota: q, logger: logger}
}

func (r *quotaRecorder) Enqueue(rec relay.UsageRecord) {
	r.inner.Enqueue(rec)
	if rec.TokenID <= 0 {
		return
	}
	spent := int64(rec.PromptTokens + rec.CompletionTokens)
	// A request that reported no usage must not grow the counter, and a
	// negative here would be a bug rather than a refund.
	if spent <= 0 {
		return
	}
	// The request context is being torn down by the time the record enqueues
	// in some paths; use a background context so the counter write is not
	// canceled mid-flight. Redis is fast and the write is fire-and-forget.
	if err := r.quota.Add(context.Background(), rec.TokenID, spent); err != nil {
		r.logger.Warn("daily quota write failed", "token_id", rec.TokenID, "err", err)
	}
}
