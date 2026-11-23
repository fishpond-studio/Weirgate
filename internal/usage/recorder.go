package usage

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	// queueCapacity bounds memory when the DB stalls; overflow is dropped.
	queueCapacity = 10000
	insertRetries = 3
	fallbackGlob  = "usage-fallback-*.jsonl"
)

// RecorderMetrics is the subset of the metrics registry the Recorder needs.
type RecorderMetrics interface {
	UsageRecorded()
	UsageDroppedInc()
	UsageFlushed(status string, batchSize int)
	UsageFallbackInc()
}

// RecorderOptions configures batching and fallback behavior.
type RecorderOptions struct {
	// BatchSize and FlushInterval are read per flush so settings hot-reload
	// applies without restarting the consumer.
	BatchSize     func() int
	FlushInterval func() time.Duration
	// FallbackDir receives JSONL files when the DB write keeps failing.
	FallbackDir string
	// OnRecovered is called after a fallback file replays successfully, with
	// the batch's CreatedAt range, so pre-aggregation can backfill buckets
	// outside the rolling window. When it returns an error the file is kept
	// for a later retry. Optional.
	OnRecovered func(ctx context.Context, from, to time.Time) error
	Logger      *slog.Logger
	Metrics     RecorderMetrics
	Now         func() time.Time
}

// Recorder consumes usage records asynchronously and writes them in batches.
type Recorder struct {
	ch      chan Record
	store   InsertStore
	opts    RecorderOptions
	logger  *slog.Logger
	metrics RecorderMetrics
	now     func() time.Time

	// fileMu serializes fallback file naming within this process.
	fileMu  sync.Mutex
	fileSeq int
}

// NewRecorder builds a Recorder. store is required; other fields default.
func NewRecorder(store InsertStore, opts RecorderOptions) *Recorder {
	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	if opts.BatchSize == nil {
		opts.BatchSize = func() int { return 100 }
	}
	if opts.FlushInterval == nil {
		opts.FlushInterval = func() time.Duration { return 500 * time.Millisecond }
	}
	return &Recorder{
		ch:      make(chan Record, queueCapacity),
		store:   store,
		opts:    opts,
		logger:  logger,
		metrics: opts.Metrics,
		now:     now,
	}
}

// Enqueue accepts a completed record without ever blocking the request path.
func (r *Recorder) Enqueue(rec Record) {
	select {
	case r.ch <- rec:
		if r.metrics != nil {
			r.metrics.UsageRecorded()
		}
	default:
		if r.metrics != nil {
			r.metrics.UsageDroppedInc()
		}
		r.logger.Warn("usage channel full, dropping record", "request_id", rec.RequestID)
	}
}

// Run consumes the queue until ctx is canceled, flushing the remainder on exit.
func (r *Recorder) Run(ctx context.Context) {
	interval := r.opts.FlushInterval()
	if interval <= 0 {
		interval = 500 * time.Millisecond
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	batch := make([]Record, 0, r.batchSize())

	flush := func() {
		if len(batch) == 0 {
			return
		}
		r.insertWithRetry(batch)
		batch = batch[:0]
	}

	for {
		select {
		case <-ctx.Done():
			// Drain whatever is already queued, then flush with a bounded
			// background context so shutdown does not lose buffered records.
			for {
				select {
				case rec := <-r.ch:
					batch = append(batch, rec)
					if len(batch) >= r.batchSize() {
						r.insertWithRetry(batch)
						batch = batch[:0]
					}
				default:
					r.flushFinal(batch)
					return
				}
			}
		case rec := <-r.ch:
			batch = append(batch, rec)
			if len(batch) >= r.batchSize() {
				flush()
			}
		case <-ticker.C:
			flush()
			if next := r.opts.FlushInterval(); next > 0 && next != interval {
				interval = next
				ticker.Reset(interval)
			}
		}
	}
}

func (r *Recorder) batchSize() int {
	size := r.opts.BatchSize()
	if size <= 0 {
		return 100
	}
	return size
}

// flushFinal writes the shutdown remainder under a fresh bounded context.
func (r *Recorder) flushFinal(batch []Record) {
	if len(batch) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := r.store.InsertUsageLogs(ctx, batch); err != nil {
		r.logger.Error("final usage flush failed", "err", err, "count", len(batch))
		r.fallbackToFile(batch)
		if r.metrics != nil {
			r.metrics.UsageFlushed("error", len(batch))
		}
		return
	}
	if r.metrics != nil {
		r.metrics.UsageFlushed("ok", len(batch))
	}
}

func (r *Recorder) insertWithRetry(batch []Record) {
	var err error
	for attempt := 0; attempt < insertRetries; attempt++ {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		err = r.store.InsertUsageLogs(ctx, batch)
		cancel()
		if err == nil {
			if r.metrics != nil {
				r.metrics.UsageFlushed("ok", len(batch))
			}
			return
		}
		r.logger.Warn("insert usage logs failed, retrying",
			"err", err, "count", len(batch), "attempt", attempt+1)
		time.Sleep(time.Duration(attempt+1) * 100 * time.Millisecond)
	}
	r.logger.Error("insert usage logs failed after retries", "err", err, "count", len(batch))
	if r.metrics != nil {
		r.metrics.UsageFlushed("error", len(batch))
	}
	r.fallbackToFile(batch)
}

// fallbackToFile persists the batch as JSONL. A disk failure is logged and the
// batch abandoned: statistics must never take the gateway down.
func (r *Recorder) fallbackToFile(batch []Record) {
	if r.opts.FallbackDir == "" {
		r.logger.Error("usage fallback dir not configured, batch lost", "count", len(batch))
		return
	}
	if err := os.MkdirAll(r.opts.FallbackDir, 0o755); err != nil {
		r.logger.Error("create usage fallback dir failed", "err", err)
		return
	}

	r.fileMu.Lock()
	r.fileSeq++
	seq := r.fileSeq
	r.fileMu.Unlock()
	path := filepath.Join(r.opts.FallbackDir,
		fmt.Sprintf("usage-fallback-%d-%d.jsonl", r.now().UnixNano(), seq))

	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		r.logger.Error("open usage fallback file failed", "err", err)
		return
	}
	enc := json.NewEncoder(f)
	for _, rec := range batch {
		if encErr := enc.Encode(rec); encErr != nil {
			r.logger.Error("encode usage fallback record failed", "err", encErr)
			_ = f.Close()
			return
		}
	}
	if err := f.Close(); err != nil {
		r.logger.Error("close usage fallback file failed", "err", err)
		return
	}
	if r.metrics != nil {
		r.metrics.UsageFallbackInc()
	}
	r.logger.Warn("usage batch written to fallback file", "path", path, "count", len(batch))
}

// RecoverFallback replays fallback files into the DB and deletes each file
// after a successful write. The store deduplicates on the conflict key
// (request_id, created_at), so a replay after a partially committed batch
// never double-counts.
func (r *Recorder) RecoverFallback(ctx context.Context) {
	if r.opts.FallbackDir == "" {
		return
	}
	paths, err := filepath.Glob(filepath.Join(r.opts.FallbackDir, fallbackGlob))
	if err != nil {
		r.logger.Error("scan usage fallback files failed", "err", err)
		return
	}
	for _, path := range paths {
		if ctx.Err() != nil {
			return
		}
		r.recoverFile(ctx, path)
	}
}

func (r *Recorder) recoverFile(ctx context.Context, path string) {
	f, err := os.Open(path)
	if err != nil {
		r.logger.Error("open usage fallback file failed", "err", err, "path", path)
		return
	}

	var records []Record
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	lineNo := 0
	for scanner.Scan() {
		lineNo++
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var rec Record
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			// A torn tail line from a crash must not wedge recovery forever.
			r.logger.Warn("skip malformed fallback line", "path", path, "line", lineNo, "err", err)
			continue
		}
		if rec.RequestID == "" || rec.CreatedAt.IsZero() {
			r.logger.Warn("skip incomplete fallback record", "path", path, "line", lineNo)
			continue
		}
		records = append(records, rec)
	}
	scanErr := scanner.Err()
	// Close before Remove: Windows refuses to delete a file with an open
	// handle, which would leave the file replayed on every startup.
	closeErr := f.Close()
	if scanErr != nil {
		r.logger.Error("read usage fallback file failed", "err", scanErr, "path", path)
		return
	}
	if closeErr != nil {
		r.logger.Error("close usage fallback file failed", "err", closeErr, "path", path)
		return
	}

	if len(records) > 0 {
		inserted, err := r.store.InsertUsageLogsMissing(ctx, records)
		if err != nil {
			r.logger.Warn("replay usage fallback failed, keeping file", "err", err, "path", path)
			return
		}
		r.logger.Info("usage fallback recovered", "path", path, "inserted", inserted, "skipped", len(records)-inserted)
		if r.opts.OnRecovered != nil {
			minCreated, maxCreated := records[0].CreatedAt, records[0].CreatedAt
			for _, rec := range records[1:] {
				if rec.CreatedAt.Before(minCreated) {
					minCreated = rec.CreatedAt
				}
				if rec.CreatedAt.After(maxCreated) {
					maxCreated = rec.CreatedAt
				}
			}
			if err := r.opts.OnRecovered(ctx, minCreated, maxCreated); err != nil {
				// Deleting now would leave the old hours permanently missing
				// from usage_hourly. Replay is conflict-deduplicated, so keeping
				// the file for the next startup is safe.
				r.logger.Warn("backfill aggregation failed, keeping fallback file", "err", err, "path", path)
				return
			}
		}
	}
	if err := os.Remove(path); err != nil {
		r.logger.Error("remove recovered fallback file failed", "err", err, "path", path)
	}
}
