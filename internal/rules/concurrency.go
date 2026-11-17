package rules

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/redis/go-redis/v9"
)

type concurrencyConfig struct {
	Limit               int    `json:"limit"`
	Action              string `json:"action"`
	QueueTimeoutSeconds int    `json:"queue_timeout_seconds"`
}

const (
	// concurrencyKeyTTL bounds how long the whole key may live once no lease
	// refreshes it. It is a coarse backstop; per-member expiry is what actually
	// reclaims abandoned leases.
	concurrencyKeyTTL = 10 * time.Minute
	// concurrencyLeaseTTL is how long a single member survives without a
	// heartbeat. A live lease refreshes its own member every TTL/3.
	concurrencyLeaseTTL = 30 * time.Second
)

// ConcurrencyLimiter tracks in-flight requests per channel.
//
// The in-process map is always authoritative, so a Redis failure mid-flight
// still accounts for leases acquired through Redis. Redis holds a sorted set of
// live lease members used as an additional cross-restart guard.
type ConcurrencyLimiter struct {
	rdb     *redis.Client
	metrics Metrics
	logger  *slog.Logger

	localMu sync.Mutex
	local   map[int64]map[uint64]time.Time

	nextLeaseID atomic.Uint64
}

type concurrencyLease struct {
	once    sync.Once
	release func()
}

func (l *concurrencyLease) Release() {
	l.once.Do(l.release)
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
		local:   make(map[int64]map[uint64]time.Time),
	}
}

// Acquire attempts to acquire a concurrency slot for the given channel.
func (cl *ConcurrencyLimiter) Acquire(ctx context.Context, channelID int64, raw []byte) (allowed bool, lease Lease, err error) {
	var cfg concurrencyConfig
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return false, nil, fmt.Errorf("decode concurrency config: %w", err)
	}
	return cl.AcquireLimit(ctx, channelID, cfg.Limit, cfg.Action, time.Duration(cfg.QueueTimeoutSeconds)*time.Second)
}

// AcquireLimit acquires a slot against an explicit limit, letting the engine
// merge several rules on one channel into a single acquisition.
func (cl *ConcurrencyLimiter) AcquireLimit(ctx context.Context, channelID int64, limit int, action string, queueTimeout time.Duration) (bool, Lease, error) {
	if limit <= 0 {
		return true, nil, nil
	}
	if action == "queue" && queueTimeout > 0 {
		return cl.acquireWithQueue(ctx, channelID, limit, queueTimeout)
	}
	return cl.tryAcquire(ctx, channelID, limit)
}

func (cl *ConcurrencyLimiter) acquireWithQueue(ctx context.Context, channelID int64, limit int, timeout time.Duration) (bool, Lease, error) {
	allowed, lease, err := cl.tryAcquire(ctx, channelID, limit)
	if err != nil || allowed {
		return allowed, lease, err
	}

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
	leaseID := cl.nextLeaseID.Add(1)
	now := time.Now()

	localCount := cl.addLocal(channelID, leaseID, now)
	if localCount > limit {
		cl.removeLocal(channelID, leaseID)
		return false, nil, nil
	}

	chIDStr := strconv.FormatInt(channelID, 10)
	redisCount, redisErr := cl.addRedis(ctx, channelID, leaseID, limit, now)
	if redisErr != nil {
		// Redis is unavailable: the in-process map is authoritative and already
		// includes leases acquired through Redis before the failure.
		cl.logger.Warn("redis concurrency unavailable, using local counter",
			"channel_id", channelID, "err", redisErr)
	} else if redisCount > int64(limit) {
		cl.removeRedis(channelID, leaseID)
		cl.removeLocal(channelID, leaseID)
		return false, nil, nil
	}

	// Keep this lease's own member alive while the request runs, so a long
	// stream is never pruned while abandoned members still expire normally.
	var stopHeartbeat chan struct{}
	if redisErr == nil && cl.rdb != nil {
		stopHeartbeat = make(chan struct{})
		go cl.heartbeat(channelID, leaseID, stopHeartbeat)
	}

	if cl.metrics != nil {
		cl.metrics.IncrConcurrencyInflight(chIDStr)
	}

	lease := &concurrencyLease{release: func() {
		if stopHeartbeat != nil {
			close(stopHeartbeat)
		}
		cl.removeLocal(channelID, leaseID)
		if redisErr == nil {
			cl.removeRedis(channelID, leaseID)
		}
		if cl.metrics != nil {
			cl.metrics.DecrConcurrencyInflight(chIDStr)
		}
	}}
	return true, lease, nil
}

// addLocal registers a lease and returns the number of live leases.
//
// Leases are only removed when the request releases them. A long-running stream
// may legitimately hold a slot far longer than any safety TTL, so age must never
// evict a live lease.
func (cl *ConcurrencyLimiter) addLocal(channelID int64, leaseID uint64, now time.Time) int {
	cl.localMu.Lock()
	defer cl.localMu.Unlock()

	leases, ok := cl.local[channelID]
	if !ok {
		leases = make(map[uint64]time.Time)
		cl.local[channelID] = leases
	}
	leases[leaseID] = now
	return len(leases)
}

func (cl *ConcurrencyLimiter) removeLocal(channelID int64, leaseID uint64) {
	cl.localMu.Lock()
	defer cl.localMu.Unlock()

	leases, ok := cl.local[channelID]
	if !ok {
		return
	}
	delete(leases, leaseID)
	if len(leases) == 0 {
		delete(cl.local, channelID)
	}
}

// addRedis records the lease as a sorted-set member and returns the live count.
//
// The score is the member's own expiry time, and expired members are pruned on
// every acquisition. A member left behind by a crashed process therefore expires
// on its own schedule: healthy traffic refreshing the key cannot extend it.
//
// A live lease is kept alive by refreshing only its own member (see heartbeat),
// so a long-running stream is never pruned while it is still running.
func (cl *ConcurrencyLimiter) addRedis(ctx context.Context, channelID int64, leaseID uint64, limit int, now time.Time) (int64, error) {
	if cl.rdb == nil {
		return 0, nil
	}

	key := fmt.Sprintf("rule:conc:%d", channelID)
	member := strconv.FormatUint(leaseID, 10)

	// Drop members whose own lease expiry has passed.
	if err := cl.rdb.ZRemRangeByScore(ctx, key, "-inf", strconv.FormatInt(now.UnixNano(), 10)).Err(); err != nil {
		return 0, err
	}
	expiry := now.Add(concurrencyLeaseTTL)
	if err := cl.rdb.ZAdd(ctx, key, redis.Z{Score: float64(expiry.UnixNano()), Member: member}).Err(); err != nil {
		return 0, err
	}
	_ = cl.rdb.Expire(ctx, key, concurrencyKeyTTL).Err()
	return cl.rdb.ZCard(ctx, key).Result()
}

// heartbeat refreshes this lease's own member until stop is closed.
//
// Only the owning lease is touched, so an abandoned member still expires on its
// original schedule.
func (cl *ConcurrencyLimiter) heartbeat(channelID int64, leaseID uint64, stop <-chan struct{}) {
	if cl.rdb == nil {
		// Without Redis there is no lease member to refresh; touching the nil
		// client would panic the goroutine and take the whole process down.
		return
	}
	key := fmt.Sprintf("rule:conc:%d", channelID)
	member := strconv.FormatUint(leaseID, 10)

	ticker := time.NewTicker(concurrencyLeaseTTL / 3)
	defer ticker.Stop()

	for {
		select {
		case <-stop:
			return
		case <-ticker.C:
			expiry := time.Now().Add(concurrencyLeaseTTL)
			_ = cl.rdb.ZAdd(context.Background(), key,
				redis.Z{Score: float64(expiry.UnixNano()), Member: member}).Err()
		}
	}
}

func (cl *ConcurrencyLimiter) removeRedis(channelID int64, leaseID uint64) {
	if cl.rdb == nil {
		return
	}
	key := fmt.Sprintf("rule:conc:%d", channelID)
	member := strconv.FormatUint(leaseID, 10)
	_ = cl.rdb.ZRem(context.Background(), key, member).Err()
}
