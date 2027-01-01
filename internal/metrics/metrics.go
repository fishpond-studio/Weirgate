// Package metrics registers Prometheus collectors and exposes the handler.
package metrics

import (
	"net/http"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

// Registry holds all Weirgate collectors.
type Registry struct {
	reg *prometheus.Registry

	HTTPRequests            *prometheus.CounterVec
	HTTPDuration            *prometheus.HistogramVec
	AuthToken               *prometheus.CounterVec
	AuthSession             *prometheus.CounterVec
	OIDCLogin               *prometheus.CounterVec
	RateLimited             *prometheus.CounterVec
	DailyQuotaErrors        prometheus.Counter
	ChannelCacheAge         prometheus.Gauge
	ChannelRebuilds         *prometheus.CounterVec
	SelectTotal             *prometheus.CounterVec
	SelectNoChannel         prometheus.Counter
	RuleFilter              *prometheus.CounterVec
	RuleCooldownOpen        prometheus.Gauge
	RuleConcurrencyInflight *prometheus.GaugeVec
	UsageRecords            prometheus.Counter
	UsageDropped            prometheus.Counter
	UsageFlush              *prometheus.CounterVec
	UsageBatchSize          prometheus.Histogram
	UsageFallback           prometheus.Counter
	UsageAggregate          *prometheus.CounterVec
	UsageSnapshotAge        prometheus.Gauge
	DataDirWritable         prometheus.Gauge
	NotifyTotal             *prometheus.CounterVec
}

// New builds a registry with every collector registered.
func New() *Registry {
	r := &Registry{reg: prometheus.NewRegistry()}

	r.HTTPRequests = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "weirgate_http_requests_total",
		Help: "HTTP requests by method, route and status.",
	}, []string{"method", "route", "status"})

	r.HTTPDuration = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "weirgate_http_request_duration_seconds",
		Help:    "HTTP request latency.",
		Buckets: prometheus.DefBuckets,
	}, []string{"method", "route"})

	r.AuthToken = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "weirgate_auth_token_total",
		Help: "Bearer token authentication results.",
	}, []string{"result"})

	r.AuthSession = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "weirgate_auth_session_total",
		Help: "Browser session authentication results.",
	}, []string{"result"})

	r.OIDCLogin = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "weirgate_auth_oidc_login_total",
		Help: "OIDC login attempts by result.",
	}, []string{"result"})

	r.RateLimited = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "weirgate_rate_limited_total",
		Help: "Requests rejected by the rate limiter.",
	}, []string{"scope"})

	r.DailyQuotaErrors = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "weirgate_daily_quota_errors_total",
		Help: "Daily token quota admission checks that failed open due to store errors.",
	})

	r.ChannelCacheAge = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "weirgate_channel_cache_age_seconds",
		Help: "Seconds since the channel cache was last rebuilt.",
	})

	r.ChannelRebuilds = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "weirgate_channel_cache_rebuild_total",
		Help: "Channel cache rebuilds by status.",
	}, []string{"status"})

	r.SelectTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "weirgate_channel_select_total",
		Help: "Channel selections by model.",
	}, []string{"model"})

	r.SelectNoChannel = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "weirgate_channel_select_no_candidate_total",
		Help: "Requests for which no channel could serve the model.",
	})

	r.RuleFilter = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "weirgate_rule_filter_total",
		Help: "Rule engine decisions by rule type and action.",
	}, []string{"rule_type", "action"})

	r.RuleCooldownOpen = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "weirgate_rule_cooldown_open",
		Help: "Channels currently in cooldown.",
	})

	r.RuleConcurrencyInflight = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "weirgate_rule_concurrency_inflight",
		Help: "Active concurrent requests per channel.",
	}, []string{"channel_id"})

	r.UsageRecords = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "weirgate_usage_records_total",
		Help: "Usage records enqueued.",
	})

	r.UsageDropped = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "weirgate_usage_dropped_total",
		Help: "Usage records dropped because the buffer was full.",
	})

	r.UsageFlush = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "weirgate_usage_batch_flush_total",
		Help: "Usage batch flushes by status.",
	}, []string{"status"})

	r.UsageBatchSize = prometheus.NewHistogram(prometheus.HistogramOpts{
		Name:    "weirgate_usage_batch_size",
		Help:    "Rows per usage batch insert.",
		Buckets: []float64{1, 5, 10, 25, 50, 100, 250, 500, 1000},
	})

	r.UsageFallback = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "weirgate_usage_fallback_file_total",
		Help: "Usage batches written to the fallback file.",
	})

	r.UsageAggregate = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "weirgate_usage_aggregate_total",
		Help: "Hourly aggregation runs by status.",
	}, []string{"status"})

	r.UsageSnapshotAge = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "weirgate_usage_snapshot_age_seconds",
		Help: "Age of the usage_percent rule snapshot.",
	})

	r.DataDirWritable = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "weirgate_data_dir_writable",
		Help: "Whether the usage fallback data dir is writable (1) or unusable (0), set by the startup probe.",
	})

	r.NotifyTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "weirgate_notify_total",
		Help: "Notification deliveries by notifier and status.",
	}, []string{"notifier", "status"})

	r.reg.MustRegister(
		r.HTTPRequests, r.HTTPDuration,
		r.AuthToken, r.AuthSession, r.OIDCLogin, r.RateLimited, r.DailyQuotaErrors,
		r.ChannelCacheAge, r.ChannelRebuilds, r.SelectTotal, r.SelectNoChannel,
		r.RuleFilter, r.RuleCooldownOpen, r.RuleConcurrencyInflight,
		r.UsageRecords, r.UsageDropped, r.UsageFlush, r.UsageBatchSize, r.UsageFallback, r.UsageAggregate, r.UsageSnapshotAge,
		r.DataDirWritable,
		r.NotifyTotal,
	)
	return r
}

// DailyQuotaErrorInc counts one daily quota admission check that failed open.
func (r *Registry) DailyQuotaErrorInc() { r.DailyQuotaErrors.Inc() }

// UsageRecorded counts one enqueued usage record.
func (r *Registry) UsageRecorded() { r.UsageRecords.Inc() }

// UsageDroppedInc counts one record dropped because the queue was full.
func (r *Registry) UsageDroppedInc() { r.UsageDropped.Inc() }

// UsageFlushed counts one batch flush and observes its size.
func (r *Registry) UsageFlushed(status string, batchSize int) {
	r.UsageFlush.WithLabelValues(status).Inc()
	r.UsageBatchSize.Observe(float64(batchSize))
}

// UsageFallbackInc counts one batch persisted to a fallback file.
func (r *Registry) UsageFallbackInc() { r.UsageFallback.Inc() }

// UsageAggregated counts one hourly aggregation run.
func (r *Registry) UsageAggregated(status string) {
	r.UsageAggregate.WithLabelValues(status).Inc()
}

// SetUsageSnapshotAge updates the usage_percent snapshot age gauge.
func (r *Registry) SetUsageSnapshotAge(seconds float64) {
	r.UsageSnapshotAge.Set(seconds)
}

// SetDataDirWritable reports whether the usage fallback data dir passed the
// startup writability probe; 0 must page — batches are lost on DB failure.
func (r *Registry) SetDataDirWritable(writable bool) {
	if writable {
		r.DataDirWritable.Set(1)
		return
	}
	r.DataDirWritable.Set(0)
}

// Handler returns the /metrics handler for this registry.
//
// It is deliberately unauthenticated: deployments must restrict access at the
// proxy or bind it to a private interface.
func (r *Registry) Handler() http.Handler {
	return promhttp.HandlerFor(r.reg, promhttp.HandlerOpts{
		ErrorHandling: promhttp.ContinueOnError,
		Timeout:       10 * time.Second,
	})
}

// RecordRuleFilter records an admission filter event.
func (r *Registry) RecordRuleFilter(ruleType, action string) {
	r.RuleFilter.WithLabelValues(ruleType, action).Inc()
}

// SetCooldownOpen updates the count of channels currently cooling down.
func (r *Registry) SetCooldownOpen(count float64) {
	r.RuleCooldownOpen.Set(count)
}

// IncrConcurrencyInflight increments the active in-flight requests for channelID.
func (r *Registry) IncrConcurrencyInflight(channelID string) {
	r.RuleConcurrencyInflight.WithLabelValues(channelID).Inc()
}

// DecrConcurrencyInflight decrements the active in-flight requests for channelID.
func (r *Registry) DecrConcurrencyInflight(channelID string) {
	r.RuleConcurrencyInflight.WithLabelValues(channelID).Dec()
}

// ObserveRequest records one completed request.
func (r *Registry) ObserveRequest(method, route string, status int, d time.Duration) {
	r.HTTPRequests.WithLabelValues(method, route, statusClass(status)).Inc()
	r.HTTPDuration.WithLabelValues(method, route).Observe(d.Seconds())
}

func statusClass(status int) string {
	switch {
	case status >= 500:
		return "5xx"
	case status >= 400:
		return "4xx"
	case status >= 300:
		return "3xx"
	default:
		return "2xx"
	}
}
