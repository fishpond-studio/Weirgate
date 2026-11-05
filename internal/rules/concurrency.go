package rules

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strconv"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"
)

type concurrencyConfig struct {
	Limit               int    `json:"limit"`
	Action              string `json:"action"`
	QueueTimeoutSeconds int    `json:"queue_timeout_seconds"`
}

type concurrencyLease struct {
	once    sync.Once
	release func()
}

func (l *concurrencyLease) Release() {
	l.once.Do(l.release)
}

// ConcurrencyLimiter manages concurrent in-flight requests per channel.
type ConcurrencyLimiter struct {
	rdb     *redis.Client
	metrics Metrics
	logger  *slog.Logger
	localMu sync.Mutex
	local   map[int64]int64
}

// NewConcurrencyLimiter builds a ConcurrencyLimiter.
func NewConcurrencyLimiter(rdb *redis.Client, m Metrics, logger *slog.Logger) *ConcurrencyLimiter {
	if logger == nil {
		logger = slog.Default()
	}
	return &ConcurrencyLimiter{
		rdb:     rdb,
		metrics: m,
		logger:  logger,
		local:   make(map[int64]int64),
	}
}

// Acquire attempts to acquire a concurrency slot for the given channel.
func (cl *ConcurrencyLimiter) Acquire(ctx context.Context, channelID int64, raw []byte) (allowed bool, lease Lease, err error) {
	var cfg concurrencyConfig
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return false, nil, fmt.Errorf("decode concurrency config: %w", err)
	}

	limit := cfg.Limit
	if limit <= 0 {
		return true, nil, nil
	}

	queueTimeout := time.Duration(cfg.QueueTimeoutSeconds) * time.Second
	if cfg.Action == "queue" && queueTimeout > 0 {
		return cl.acquireWithQueue(ctx, channelID, limit, queueTimeout)
	}

	return cl.tryAcquire(ctx, channelID, limit)
}

func (cl *ConcurrencyLimiter) acquireWithQueue(ctx context.Context, channelID int64, limit int, timeout time.Duration) (bool, Lease, error) {
	// First immediate try
	allowed, lease, err := cl.tryAcquire(ctx, channelID, limit)
	if err != nil || allowed {
		return allowed, lease, err
	}

	// Queue polling
	timer := time.NewTimer(timeout)
	defer timer.Stop()

	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return false, nil, ctx.Err()
		case <-timer.C:
			return false, nil, nil
		case <-ticker.C:
			allowed, lease, err := cl.tryAcquire(ctx, channelID, limit)
			if err != nil {
				return false, nil, err
			}
			if allowed {
				return true, lease, nil
			}
		}
	}
}

func (cl *ConcurrencyLimiter) tryAcquire(ctx context.Context, channelID int64, limit int) (bool, Lease, error) {
	key := fmt.Sprintf("rule:conc:%d", channelID)
	chIDStr := strconv.FormatInt(channelID, 10)

	if cl.rdb != nil {
		val, err := cl.rdb.Incr(ctx, key).Result()
		if err == nil {
			if val == 1 {
				_ = cl.rdb.Expire(ctx, key, 10*time.Minute).Err()
			}
			if val <= int64(limit) {
				if cl.metrics != nil {
					cl.metrics.IncrConcurrencyInflight(chIDStr)
				}
				lease := &concurrencyLease{
					release: func() {
						_ = cl.rdb.Decr(context.Background(), key).Err()
						if cl.metrics != nil {
							cl.metrics.DecrConcurrencyInflight(chIDStr)
						}
					},
				}
				return true, lease, nil
			}
			// Exceeded limit: rollback increment
			_ = cl.rdb.Decr(ctx, key).Err()
			return false, nil, nil
		}
		cl.logger.Warn("redis concurrency incr failed, falling back to local counter", "channel_id", channelID, "err", err)
	}

	// Fallback to local in-memory counter
	cl.localMu.Lock()
	defer cl.localMu.Unlock()

	cur := cl.local[channelID]
	if cur < int64(limit) {
		cl.local[channelID] = cur + 1
		if cl.metrics != nil {
			cl.metrics.IncrConcurrencyInflight(chIDStr)
		}
		lease := &concurrencyLease{
			release: func() {
				cl.localMu.Lock()
				defer cl.localMu.Unlock()
				cl.local[channelID]--
				if cl.local[channelID] <= 0 {
					delete(cl.local, channelID)
				}
				if cl.metrics != nil {
					cl.metrics.DecrConcurrencyInflight(chIDStr)
				}
			},
		}
		return true, lease, nil
	}

	return false, nil, nil
}
