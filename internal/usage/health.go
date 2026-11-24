package usage

import (
	"context"
	"log/slog"
	"sync/atomic"
	"time"
)

// Health states reported per channel.
const (
	HealthOK       = "ok"
	HealthDegraded = "degraded"
	HealthDown     = "down"
	HealthUnknown  = "unknown"
)

// CircuitState reports whether a channel's cooldown circuit is open.
type CircuitState interface {
	IsCircuitOpen(channelID int64) bool
}

// HealthSnapshot maintains per-channel success-rate health for the management
// panel. It never influences routing; admission is the rule engine's job.
type HealthSnapshot struct {
	store   QueryStore
	circuit CircuitState
	window  func() time.Duration
	logger  *slog.Logger
	now     func() time.Time
	current atomic.Pointer[healthState]
}

type healthState struct {
	states map[int64]string
}

// NewHealthSnapshot builds an empty HealthSnapshot.
func NewHealthSnapshot(store QueryStore, circuit CircuitState, window func() time.Duration, logger *slog.Logger, now func() time.Time) *HealthSnapshot {
	if logger == nil {
		logger = slog.Default()
	}
	if now == nil {
		now = time.Now
	}
	if window == nil {
		window = func() time.Duration { return 5 * time.Minute }
	}
	h := &HealthSnapshot{store: store, circuit: circuit, window: window, logger: logger, now: now}
	h.current.Store(&healthState{states: map[int64]string{}})
	return h
}

// Health returns the current health label for channelID.
func (h *HealthSnapshot) Health(channelID int64) string {
	if h.circuit != nil && h.circuit.IsCircuitOpen(channelID) {
		return HealthDown
	}
	state, ok := h.current.Load().states[channelID]
	if !ok {
		return HealthUnknown
	}
	return state
}

// Run refreshes health immediately, then every minute until ctx is canceled.
func (h *HealthSnapshot) Run(ctx context.Context) {
	h.Refresh(ctx)
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			h.Refresh(ctx)
		}
	}
}

// Refresh recomputes success rates over the configured window. On store
// failure the previous snapshot is kept.
func (h *HealthSnapshot) Refresh(ctx context.Context) {
	window := h.window()
	if window <= 0 {
		window = 5 * time.Minute
	}
	rows, err := h.store.ChannelUsageStats(ctx, h.now().Add(-window))
	if err != nil {
		h.logger.Warn("channel health refresh failed, keeping previous", "err", err)
		return
	}
	states := make(map[int64]string, len(rows))
	for _, row := range rows {
		if row.Requests <= 0 {
			continue
		}
		rate := float64(row.Requests-row.Errors) / float64(row.Requests)
		switch {
		case rate >= 0.95:
			states[row.ChannelID] = HealthOK
		case rate >= 0.5:
			states[row.ChannelID] = HealthDegraded
		default:
			states[row.ChannelID] = HealthDown
		}
	}
	h.current.Store(&healthState{states: states})
}
