// Package usage records per-request usage asynchronously, maintains the hourly
// pre-aggregation, serves usage queries, and supplies the usage_percent rule
// snapshot and the channel health snapshot.
package usage

import (
	"context"
	"errors"
	"time"
)

// Record is the write-once per-request usage row. JSON tags name the fallback
// file format; they are not an API contract.
type Record struct {
	RequestID        string    `json:"request_id"`
	UserID           int64     `json:"user_id"`
	TokenID          int64     `json:"token_id"`
	ChannelID        int64     `json:"channel_id"`
	EntryProtocol    string    `json:"entry_protocol"`
	Kind             string    `json:"kind"`
	Model            string    `json:"model"`
	UpstreamModel    string    `json:"upstream_model"`
	IsStream         bool      `json:"is_stream"`
	PromptTokens     int       `json:"prompt_tokens"`
	CompletionTokens int       `json:"completion_tokens"`
	CacheReadTokens  int       `json:"cache_read_tokens"`
	CacheWriteTokens int       `json:"cache_write_tokens"`
	StatusCode       int       `json:"status_code"`
	ErrorCode        string    `json:"error_code"`
	EndReason        string    `json:"end_reason"`
	LatencyMs        int       `json:"latency_ms"`
	FirstTokenMs     int       `json:"first_token_ms"`
	RetryCount       int       `json:"retry_count"`
	UpstreamError    string    `json:"upstream_error"`
	CreatedAt        time.Time `json:"created_at"`
}

// Log is one usage_logs row returned by the detail query.
type Log struct {
	ID               int64     `json:"id"`
	RequestID        string    `json:"request_id"`
	UserID           int64     `json:"user_id"`
	TokenID          *int64    `json:"token_id"`
	ChannelID        *int64    `json:"channel_id"`
	EntryProtocol    string    `json:"entry_protocol"`
	Kind             string    `json:"kind"`
	Model            string    `json:"model"`
	UpstreamModel    *string   `json:"upstream_model"`
	IsStream         bool      `json:"is_stream"`
	PromptTokens     int       `json:"prompt_tokens"`
	CompletionTokens int       `json:"completion_tokens"`
	CacheReadTokens  int       `json:"cache_read_tokens"`
	CacheWriteTokens int       `json:"cache_write_tokens"`
	StatusCode       int       `json:"status_code"`
	ErrorCode        *string   `json:"error_code"`
	EndReason        *string   `json:"end_reason"`
	LatencyMs        *int      `json:"latency_ms"`
	FirstTokenMs     *int      `json:"first_token_ms"`
	RetryCount       int       `json:"retry_count"`
	UpstreamError    *string   `json:"upstream_error"`
	CreatedAt        time.Time `json:"created_at"`
}

// SummaryQuery describes a grouped usage summary.
type SummaryQuery struct {
	Start   time.Time
	End     time.Time
	GroupBy string // model | channel | user | entry_protocol | kind
	// ScopeUserID restricts results to one user; 0 means all users.
	ScopeUserID int64
}

// SummaryItem is one grouped summary row. Key is the stringified group value.
type SummaryItem struct {
	Key              string  `json:"key"`
	Requests         int64   `json:"requests"`
	PromptTokens     int64   `json:"prompt_tokens"`
	CompletionTokens int64   `json:"completion_tokens"`
	CacheReadTokens  int64   `json:"cache_read_tokens"`
	CacheWriteTokens int64   `json:"cache_write_tokens"`
	Errors           int64   `json:"errors"`
	AvgLatencyMs     float64 `json:"avg_latency_ms"`
}

// SummaryResult carries the overall totals plus the grouped items.
type SummaryResult struct {
	Total SummaryItem   `json:"total"`
	Items []SummaryItem `json:"items"`
}

// PersonalTotals carries one user's recent and lifetime aggregates.
type PersonalTotals struct {
	Last24h SummaryItem `json:"last_24h"`
	AllTime SummaryItem `json:"all_time"`
}

// ModelStat aggregates one model's traffic over the stats window.
type ModelStat struct {
	Model            string  `json:"model"`
	Requests         int64   `json:"requests"`
	Errors           int64   `json:"errors"`
	AvgLatencyMs     float64 `json:"avg_latency_ms"`
	CompletionTokens int64   `json:"completion_tokens"`
	LatencySumMs     int64   `json:"-"`
}

// AnalysisRow is one aggregate row (overall or per model) with latency sums
// so the handler can derive averages and throughput.
type AnalysisRow struct {
	Key              string `json:"key"`
	Requests         int64  `json:"requests"`
	PromptTokens     int64  `json:"prompt_tokens"`
	CompletionTokens int64  `json:"completion_tokens"`
	CacheReadTokens  int64  `json:"cache_read_tokens"`
	CacheWriteTokens int64  `json:"cache_write_tokens"`
	Errors           int64  `json:"errors"`
	LatencySumMs     int64  `json:"-"`
	LatencyCount     int64  `json:"-"`
}

// AnalysisResult carries the overall row plus per-model rows.
type AnalysisResult struct {
	Total AnalysisRow   `json:"total"`
	Items []AnalysisRow `json:"items"`
}

// RankingRow is one leaderboard entry ordered by total tokens.
type RankingRow struct {
	Key              string `json:"key"`
	Name             string `json:"name,omitempty"`
	Requests         int64  `json:"requests"`
	PromptTokens     int64  `json:"prompt_tokens"`
	CompletionTokens int64  `json:"completion_tokens"`
	Errors           int64  `json:"errors"`
}

// TimeseriesQuery describes a bucketed usage query.
type TimeseriesQuery struct {
	Start    time.Time
	End      time.Time
	Interval string // hour | day
	Model    string
	// ChannelID filters to one channel when non-zero.
	ChannelID   int64
	ScopeUserID int64
}

// TimeseriesPoint is one time bucket.
type TimeseriesPoint struct {
	Bucket           time.Time `json:"bucket"`
	Requests         int64     `json:"requests"`
	PromptTokens     int64     `json:"prompt_tokens"`
	CompletionTokens int64     `json:"completion_tokens"`
	Errors           int64     `json:"errors"`
	AvgLatencyMs     float64   `json:"avg_latency_ms"`
}

// LogFilter describes a paginated detail query.
type LogFilter struct {
	Start       time.Time
	End         time.Time
	RequestID   string
	Model       string
	ChannelID   int64
	Status      string // all | success | error
	ScopeUserID int64
	Page        int
	PageSize    int
}

// ChannelModelUsage is one (channel, model) aggregate over a time range.
type ChannelModelUsage struct {
	ChannelID int64
	Model     string
	Requests  int64
	Tokens    int64
}

// ChannelStats is one channel's request/error counts over the health window.
type ChannelStats struct {
	ChannelID int64
	Requests  int64
	Errors    int64
}

// Errors returned by query implementations for invalid client input.
var (
	ErrInvalidGroupBy  = errors.New("invalid group_by")
	ErrInvalidInterval = errors.New("invalid interval")
)

// InsertStore is the write surface the Recorder needs.
type InsertStore interface {
	InsertUsageLogs(ctx context.Context, records []Record) error
	// InsertUsageLogsMissing atomically inserts only records whose request_id
	// is absent (conflict dedup, safe under concurrent replays), so fallback
	// recovery never double-counts. It returns the inserted count.
	InsertUsageLogsMissing(ctx context.Context, records []Record) (int, error)
}

// QueryStore is the read/aggregate surface used by queries and background jobs.
type QueryStore interface {
	UsageSummary(ctx context.Context, q SummaryQuery) (*SummaryResult, error)
	UsageTimeseries(ctx context.Context, q TimeseriesQuery) ([]TimeseriesPoint, error)
	UsageLogs(ctx context.Context, f LogFilter) ([]Log, int64, error)
	AggregateUsageHourly(ctx context.Context, from, to time.Time) error
	// UsageHourlyGapStart returns the oldest whole-hour bucket before `before`
	// whose usage_hourly totals disagree with usage_logs (missing or stale),
	// or false when every bucket agrees. Used once at startup to catch up
	// after aggregation outages longer than the rolling lookback window.
	UsageHourlyGapStart(ctx context.Context, before time.Time) (time.Time, bool, error)
	UsageByChannelModel(ctx context.Context, from, to time.Time) ([]ChannelModelUsage, error)
	ChannelUsageStats(ctx context.Context, since time.Time) ([]ChannelStats, error)
}

// PartitionStore manages usage_logs monthly partitions.
type PartitionStore interface {
	EnsureUsagePartitions(ctx context.Context, now time.Time, months int) error
	// DropUsagePartitionsBefore drops whole-month partitions ending at or
	// before cutoff and returns their names.
	DropUsagePartitionsBefore(ctx context.Context, cutoff time.Time) ([]string, error)
	// DeleteExpiredDefaultUsageLogs removes rows older than cutoff from the
	// DEFAULT partition, which whole-month drops never reach. It returns the
	// number of rows deleted.
	DeleteExpiredDefaultUsageLogs(ctx context.Context, cutoff time.Time) (int64, error)
	// DeleteExpiredUsageHourly removes pre-aggregated buckets older than
	// cutoff from usage_hourly, which is not partitioned and would otherwise
	// grow forever. It returns the number of rows deleted.
	DeleteExpiredUsageHourly(ctx context.Context, cutoff time.Time) (int64, error)
}

// HeatmapQuery describes a per-day usage aggregation for the heatmap view.
type HeatmapQuery struct {
	Start time.Time
	End   time.Time
	// ScopeUserID restricts results to one user; 0 means all users.
	ScopeUserID int64
}

// HeatmapDay is one UTC day cell of the heatmap.
type HeatmapDay struct {
	Date     string `json:"date"`
	Requests int64  `json:"requests"`
	Tokens   int64  `json:"tokens"`
}
