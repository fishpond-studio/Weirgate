package usage

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeInsertStore struct {
	mu       sync.Mutex
	batches  [][]Record
	failN    int // fail the first N InsertUsageLogs calls
	inserted map[string]bool
	missing  [][]Record
}

func (f *fakeInsertStore) InsertUsageLogs(_ context.Context, records []Record) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failN > 0 {
		f.failN--
		return errors.New("db down")
	}
	cp := append([]Record(nil), records...)
	f.batches = append(f.batches, cp)
	if f.inserted == nil {
		f.inserted = make(map[string]bool)
	}
	for _, rec := range records {
		f.inserted[rec.RequestID] = true
	}
	return nil
}

func (f *fakeInsertStore) InsertUsageLogsMissing(_ context.Context, records []Record) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	cp := append([]Record(nil), records...)
	f.missing = append(f.missing, cp)
	if f.inserted == nil {
		f.inserted = make(map[string]bool)
	}
	n := 0
	for _, rec := range records {
		if !f.inserted[rec.RequestID] {
			f.inserted[rec.RequestID] = true
			n++
		}
	}
	return n, nil
}

func (f *fakeInsertStore) allRecords() []Record {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []Record
	for _, batch := range f.batches {
		out = append(out, batch...)
	}
	return out
}

type fakeRecorderMetrics struct {
	mu       sync.Mutex
	recorded int
	dropped  int
	flushes  map[string]int
	fallback int
	sizes    []int
}

func (m *fakeRecorderMetrics) UsageRecorded() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.recorded++
}
func (m *fakeRecorderMetrics) UsageDroppedInc() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.dropped++
}
func (m *fakeRecorderMetrics) UsageFlushed(status string, size int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.flushes == nil {
		m.flushes = map[string]int{}
	}
	m.flushes[status]++
	m.sizes = append(m.sizes, size)
}
func (m *fakeRecorderMetrics) UsageFallbackInc() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.fallback++
}

func testRecord(id string) Record {
	return Record{
		RequestID: id, UserID: 1, TokenID: 2, ChannelID: 3,
		EntryProtocol: "openai", Kind: "chat", Model: "gpt-4o",
		StatusCode: 200, EndReason: "done", LatencyMs: 100,
		CreatedAt: time.Now().UTC(),
	}
}

func runRecorderFor(t *testing.T, r *Recorder, enqueue func()) []Record {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); r.Run(ctx) }()
	enqueue()
	// Give the consumer time to batch, then stop and let it flush.
	time.Sleep(150 * time.Millisecond)
	cancel()
	select {
	case <-done:
	case <-time.After(15 * time.Second):
		t.Fatal("recorder did not stop")
	}
	return nil
}

func TestRecorder_BatchBySize(t *testing.T) {
	t.Parallel()
	store := &fakeInsertStore{}
	metrics := &fakeRecorderMetrics{}
	r := NewRecorder(store, RecorderOptions{
		BatchSize:     func() int { return 10 },
		FlushInterval: func() time.Duration { return 10 * time.Millisecond },
		Metrics:       metrics,
	})
	runRecorderFor(t, r, func() {
		for i := 0; i < 25; i++ {
			r.Enqueue(testRecord(string(rune('a' + i))))
		}
	})
	records := store.allRecords()
	assert.Len(t, records, 25)
	assert.Equal(t, 25, metrics.recorded)
	assert.Zero(t, metrics.dropped)
	// At least one flush must have hit the size threshold with a full batch.
	metrics.mu.Lock()
	defer metrics.mu.Unlock()
	sawFull := false
	for _, size := range metrics.sizes {
		if size == 10 {
			sawFull = true
		}
	}
	assert.True(t, sawFull, "expected at least one full-size batch flush")
}

func TestRecorder_FlushOnInterval(t *testing.T) {
	t.Parallel()
	store := &fakeInsertStore{}
	r := NewRecorder(store, RecorderOptions{
		BatchSize:     func() int { return 1000 },
		FlushInterval: func() time.Duration { return 20 * time.Millisecond },
	})
	runRecorderFor(t, r, func() { r.Enqueue(testRecord("interval-1")) })
	assert.Len(t, store.allRecords(), 1)
}

func TestRecorder_DropsWhenFull(t *testing.T) {
	t.Parallel()
	store := &fakeInsertStore{}
	metrics := &fakeRecorderMetrics{}
	r := NewRecorder(store, RecorderOptions{Metrics: metrics})
	// No Run: the queue fills up and overflow must drop, never block.
	for i := 0; i < queueCapacity+50; i++ {
		r.Enqueue(testRecord("drop"))
	}
	assert.Equal(t, queueCapacity, metrics.recorded)
	assert.Equal(t, 50, metrics.dropped)
}

func TestRecorder_FallbackAfterRetries(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	store := &fakeInsertStore{failN: insertRetries}
	metrics := &fakeRecorderMetrics{}
	r := NewRecorder(store, RecorderOptions{
		BatchSize:     func() int { return 2 },
		FlushInterval: func() time.Duration { return 10 * time.Millisecond },
		FallbackDir:   dir,
		Metrics:       metrics,
	})
	runRecorderFor(t, r, func() {
		r.Enqueue(testRecord("fb-1"))
		r.Enqueue(testRecord("fb-2"))
	})

	files, err := filepath.Glob(filepath.Join(dir, fallbackGlob))
	require.NoError(t, err)
	require.Len(t, files, 1)
	data, err := os.ReadFile(files[0])
	require.NoError(t, err)
	var lines []Record
	for _, line := range splitLines(string(data)) {
		var rec Record
		require.NoError(t, json.Unmarshal([]byte(line), &rec))
		lines = append(lines, rec)
	}
	require.Len(t, lines, 2)
	assert.Equal(t, "fb-1", lines[0].RequestID)
	assert.Equal(t, 1, metrics.fallback)
	assert.Equal(t, 1, metrics.flushes["error"])
}

func TestRecorder_RecoverFallbackDeduplicates(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	store := &fakeInsertStore{inserted: map[string]bool{"already-there": true}}
	r := NewRecorder(store, RecorderOptions{FallbackDir: dir})

	path := filepath.Join(dir, "usage-fallback-1.jsonl")
	f, err := os.Create(path)
	require.NoError(t, err)
	enc := json.NewEncoder(f)
	require.NoError(t, enc.Encode(testRecord("already-there")))
	require.NoError(t, enc.Encode(testRecord("new-1")))
	require.NoError(t, enc.Encode(testRecord("new-1"))) // duplicate within file
	_, err = f.WriteString("{torn-json\n")              // crash-torn tail line
	require.NoError(t, err)
	require.NoError(t, f.Close())

	r.RecoverFallback(context.Background())

	require.Len(t, store.missing, 1)
	assert.True(t, store.inserted["new-1"])
	_, err = os.Stat(path)
	assert.True(t, os.IsNotExist(err), "recovered file must be deleted")
}

func TestRecorder_RecoverBackfillsAggregation(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	store := &fakeInsertStore{}
	var calls int
	var gotFrom, gotTo time.Time
	r := NewRecorder(store, RecorderOptions{
		FallbackDir: dir,
		OnRecovered: func(_ context.Context, from, to time.Time) error {
			calls++
			gotFrom, gotTo = from, to
			return nil
		},
	})

	older := testRecord("backfill-1")
	older.CreatedAt = time.Date(2026, 11, 17, 3, 45, 0, 0, time.UTC)
	newer := testRecord("backfill-2")
	newer.CreatedAt = time.Date(2026, 11, 17, 5, 10, 0, 0, time.UTC)

	path := filepath.Join(dir, "usage-fallback-3.jsonl")
	f, err := os.Create(path)
	require.NoError(t, err)
	enc := json.NewEncoder(f)
	require.NoError(t, enc.Encode(newer))
	require.NoError(t, enc.Encode(older))
	require.NoError(t, f.Close())

	r.RecoverFallback(context.Background())

	assert.Equal(t, 1, calls, "successful replay must trigger aggregation backfill")
	assert.Equal(t, older.CreatedAt, gotFrom)
	assert.Equal(t, newer.CreatedAt, gotTo)
}

func TestRecorder_RecoverKeepsFileOnDBFailure(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	store := &failMissingStore{}
	r := NewRecorder(store, RecorderOptions{FallbackDir: dir})

	path := filepath.Join(dir, "usage-fallback-2.jsonl")
	f, err := os.Create(path)
	require.NoError(t, err)
	require.NoError(t, json.NewEncoder(f).Encode(testRecord("keep-1")))
	require.NoError(t, f.Close())

	r.RecoverFallback(context.Background())
	_, err = os.Stat(path)
	assert.NoError(t, err, "file must survive a failed replay")
}

type failMissingStore struct{ fakeInsertStore }

func (f *failMissingStore) InsertUsageLogsMissing(context.Context, []Record) (int, error) {
	return 0, errors.New("still down")
}

// TestRecorder_RecoverKeepsFileOnAggregationFailure: when the detail replay
// succeeds but the hourly backfill fails, deleting the file would leave the
// old hours permanently missing from usage_hourly. The file must survive until
// a replay where both steps succeed; the retry must not double-count.
func TestRecorder_RecoverKeepsFileOnAggregationFailure(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	store := &fakeInsertStore{}
	var calls int
	r := NewRecorder(store, RecorderOptions{
		FallbackDir: dir,
		OnRecovered: func(context.Context, time.Time, time.Time) error {
			calls++
			if calls == 1 {
				return errors.New("aggregate down")
			}
			return nil
		},
	})

	path := filepath.Join(dir, "usage-fallback-4.jsonl")
	f, err := os.Create(path)
	require.NoError(t, err)
	require.NoError(t, json.NewEncoder(f).Encode(testRecord("agg-fail-1")))
	require.NoError(t, f.Close())

	r.RecoverFallback(context.Background())
	_, err = os.Stat(path)
	assert.NoError(t, err, "file must survive a failed backfill")
	assert.Equal(t, 1, calls)

	r.RecoverFallback(context.Background())
	_, err = os.Stat(path)
	assert.True(t, os.IsNotExist(err), "file must be deleted once backfill succeeds")
	assert.Equal(t, 2, calls)
	assert.Len(t, store.missing, 2, "retry replays the file again")
	assert.True(t, store.inserted["agg-fail-1"])
}

func TestRecorder_ShutdownFlushesQueue(t *testing.T) {
	t.Parallel()
	store := &fakeInsertStore{}
	r := NewRecorder(store, RecorderOptions{
		BatchSize:     func() int { return 1000 },
		FlushInterval: func() time.Duration { return time.Hour },
	})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); r.Run(ctx) }()
	for i := 0; i < 5; i++ {
		r.Enqueue(testRecord("shutdown"))
	}
	cancel()
	select {
	case <-done:
	case <-time.After(15 * time.Second):
		t.Fatal("recorder did not stop")
	}
	assert.Len(t, store.allRecords(), 5, "shutdown must flush queued records")
}

func splitLines(s string) []string {
	var out []string
	start := 0
	for i := 0; i < len(s); i++ {
		if s[i] == '\n' {
			line := s[start:i]
			if len(line) > 0 {
				out = append(out, line)
			}
			start = i + 1
		}
	}
	if start < len(s) {
		out = append(out, s[start:])
	}
	return out
}
