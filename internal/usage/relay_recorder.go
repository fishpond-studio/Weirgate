package usage

import "github.com/fishpond-studio/Weirgate/internal/relay"

// RelayRecorder adapts the Recorder to relay.UsageRecorder without making the
// relay package depend on usage internals.
type RelayRecorder struct {
	Recorder *Recorder
}

// Enqueue implements relay.UsageRecorder.
func (r RelayRecorder) Enqueue(rec relay.UsageRecord) {
	r.Recorder.Enqueue(Record{
		RequestID:        rec.RequestID,
		UserID:           rec.UserID,
		TokenID:          rec.TokenID,
		ChannelID:        rec.ChannelID,
		EntryProtocol:    rec.EntryProtocol,
		Kind:             rec.Kind,
		Model:            rec.Model,
		UpstreamModel:    rec.UpstreamModel,
		IsStream:         rec.IsStream,
		PromptTokens:     rec.PromptTokens,
		CompletionTokens: rec.CompletionTokens,
		CacheReadTokens:  rec.CacheReadTokens,
		CacheWriteTokens: rec.CacheWriteTokens,
		StatusCode:       rec.StatusCode,
		ErrorCode:        rec.ErrorCode,
		EndReason:        rec.EndReason,
		LatencyMs:        rec.LatencyMs,
		FirstTokenMs:     rec.FirstTokenMs,
		RetryCount:       rec.RetryCount,
		UpstreamError:    rec.UpstreamError,
		CreatedAt:        rec.CreatedAt,
	})
}
