package httpapi

import (
	"context"
	"log/slog"
	"time"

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

// quotaQueueSize bounds the pending quota writes. A full queue drops the
// update: the budget check is best-effort by design (usage_logs is the
// ledger), and dropping a counter update is always preferable to stalling a
// request.
const (
	quotaQueueSize    = 1024
	quotaWriteTimeout = 5 * time.Second
)

type quotaAdd struct {
	tokenID int64
	tokens  int64
}

// quotaRecorder wraps a relay usage recorder and mirrors each record's token
// spend into the daily quota counter.
//
// Doing this at the recorder rather than per handler means every entry point —
// chat, responses, embeddings, messages, streaming or not — is covered once.
// The counter drives admission only; usage_logs stays the accounting source of
// truth, so a Redis failure here degrades the budget check, never the record.
//
// Enqueue never touches Redis: it hands the update to a background worker
// through a buffered channel. The usage Recorder contract says Enqueue must
// not block the request path, and a synchronous round trip here would stall
// a request goroutine (and hold a connection) whenever Redis is slow.
type quotaRecorder struct {
	inner  relay.UsageRecorder
	logger *slog.Logger
	ch     chan quotaAdd
}

// NewQuotaRecorder wraps inner so token spend also feeds q. It starts a single
// background worker for the process lifetime; pending updates at shutdown are
// dropped, which is acceptable for a budget counter that usage_logs can
// reconcile.
func NewQuotaRecorder(inner relay.UsageRecorder, q DailyQuotaWriter, logger *slog.Logger) relay.UsageRecorder {
	if q == nil || inner == nil {
		return inner
	}
	if logger == nil {
		logger = slog.Default()
	}
	r := &quotaRecorder{inner: inner, logger: logger, ch: make(chan quotaAdd, quotaQueueSize)}
	go r.run(q)
	return r
}

func (r *quotaRecorder) Enqueue(rec relay.UsageRecord) {
	r.inner.Enqueue(rec)
	// Unlimited tokens never query the counter at admission, so mirroring
	// their spend would only burn Redis writes and crowd out tokens that do
	// have a daily budget on the shared single-worker queue.
	if rec.TokenID <= 0 || rec.DailyTokenLimit <= 0 {
		return
	}
	spent := int64(rec.PromptTokens + rec.CompletionTokens)
	// A request that reported no usage must not grow the counter, and a
	// negative here would be a bug rather than a refund.
	if spent <= 0 {
		return
	}
	select {
	case r.ch <- quotaAdd{tokenID: rec.TokenID, tokens: spent}:
	default:
		// Queue full: drop rather than block. The next request's spend is
		// still recorded, so the budget can under-count but never stall.
		r.logger.Warn("daily quota queue full, dropping update", "token_id", rec.TokenID)
	}
}

func (r *quotaRecorder) run(q DailyQuotaWriter) {
	for add := range r.ch {
		// The request context is gone by the time the worker runs; derive a
		// bounded context so a stalled Redis call cannot block the sole worker
		// indefinitely and fill the queue.
		ctx, cancel := context.WithTimeout(context.Background(), quotaWriteTimeout)
		err := q.Add(ctx, add.tokenID, add.tokens)
		cancel()
		if err != nil {
			r.logger.Warn("daily quota write failed", "token_id", add.tokenID, "err", err)
		}
	}
}
