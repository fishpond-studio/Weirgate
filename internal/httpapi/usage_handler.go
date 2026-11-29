package httpapi

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/fishpond-studio/Weirgate/internal/auth"
	"github.com/fishpond-studio/Weirgate/internal/config"
	"github.com/fishpond-studio/Weirgate/internal/usage"
)

// UsageQuerier is the read surface the usage endpoints need.
type UsageQuerier interface {
	UsageSummary(ctx context.Context, q usage.SummaryQuery) (*usage.SummaryResult, error)
	UsageTimeseries(ctx context.Context, q usage.TimeseriesQuery) ([]usage.TimeseriesPoint, error)
	UsageLogs(ctx context.Context, f usage.LogFilter) ([]usage.Log, int64, error)
	UsagePersonalTotals(ctx context.Context, userID int64, now time.Time) (*usage.PersonalTotals, error)
	ModelStats(ctx context.Context, since time.Time) ([]usage.ModelStat, error)
	UsageAnalysis(ctx context.Context, start, end time.Time) (*usage.AnalysisResult, error)
	UsageRanking(ctx context.Context, start, end time.Time, kind string) ([]usage.RankingRow, error)
	UsageHeatmap(ctx context.Context, q usage.HeatmapQuery) ([]usage.HeatmapDay, error)
}

// UsageHandler serves /api/usage/* with handler-enforced permission scoping.
type UsageHandler struct {
	Usage    UsageQuerier
	Models   ModelLister
	Settings func() *config.Settings
}

// RegisterRoutes mounts usage endpoints.
func (h *UsageHandler) RegisterRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/usage/summary", h.summary)
	mux.HandleFunc("GET /api/usage/timeseries", h.timeseries)
	mux.HandleFunc("GET /api/usage/logs", h.logs)
	mux.HandleFunc("GET /api/usage/totals", h.totals)
	mux.HandleFunc("GET /api/model-stats", h.modelStats)
	mux.HandleFunc("GET /api/usage/analysis", requireAdmin(h.analysis))
	mux.HandleFunc("GET /api/usage/ranking", h.ranking)
	mux.HandleFunc("GET /api/usage/heatmap", h.heatmap)
}

const (
	maxSummarySpan    = 31 * 24 * time.Hour
	maxHourSpan       = 7 * 24 * time.Hour
	maxDaySpan        = 90 * 24 * time.Hour
	maxRankingSpan    = 366 * 24 * time.Hour
	maxHeatmapSpan    = 732 * 24 * time.Hour
	maxUsagePageSize  = 1000
	defaultUsagePages = 100
)

// usageScope enforces the permission rule at the handler layer: normal users
// are pinned to their own ID regardless of query params; admins may query all
// users (0) or filter by user_id. ok=false means the request must be rejected
// with 400; a missing session is reported separately as 401.
func usageScope(r *http.Request, viewer *auth.User) (scope int64, ok bool) {
	if !viewer.IsAdmin() {
		return viewer.ID, true
	}
	if raw := r.URL.Query().Get("user_id"); raw != "" {
		id, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || id < 0 {
			return 0, false
		}
		return id, true
	}
	return 0, true
}

// usageViewer extracts the session user and computes the enforced scope.
// It writes the error response itself when either step fails.
func usageViewer(w http.ResponseWriter, r *http.Request) (int64, bool) {
	viewer, ok := UserFrom(r.Context())
	if !ok {
		writeAdminError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
		return 0, false
	}
	scope, ok := usageScope(r, viewer)
	if !ok {
		writeAdminError(w, http.StatusBadRequest, "invalid_request", "user_id must be a non-negative integer")
		return 0, false
	}
	return scope, true
}

// parseUsageRange reads required RFC3339 start/end and enforces a span cap.
func parseUsageRange(r *http.Request, maxSpan time.Duration) (time.Time, time.Time, string) {
	q := r.URL.Query()
	startRaw, endRaw := q.Get("start"), q.Get("end")
	if startRaw == "" || endRaw == "" {
		return time.Time{}, time.Time{}, "start and end are required (RFC3339)"
	}
	start, err := time.Parse(time.RFC3339, startRaw)
	if err != nil {
		return time.Time{}, time.Time{}, "start must be RFC3339"
	}
	end, err := time.Parse(time.RFC3339, endRaw)
	if err != nil {
		return time.Time{}, time.Time{}, "end must be RFC3339"
	}
	if !end.After(start) {
		return time.Time{}, time.Time{}, "end must be after start"
	}
	if end.Sub(start) > maxSpan {
		return time.Time{}, time.Time{}, "time range exceeds the allowed span"
	}
	return start, end, ""
}

func parseUsageChannelID(r *http.Request) (int64, string) {
	raw := r.URL.Query().Get("channel_id")
	if raw == "" {
		return 0, ""
	}
	id, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || id <= 0 {
		return 0, "channel_id must be a positive integer"
	}
	return id, ""
}

// parseUsagePage reads a positive integer query parameter, rejecting garbage
// instead of silently substituting the default.
func parseUsagePage(raw string, def, max int) (int, bool) {
	if raw == "" {
		return def, true
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 1 || (max > 0 && n > max) {
		return 0, false
	}
	return n, true
}

func rangeView(start, end time.Time) map[string]string {
	return map[string]string{
		"start": start.UTC().Format(time.RFC3339),
		"end":   end.UTC().Format(time.RFC3339),
	}
}

// totals reports the viewer's own last-24h and lifetime usage; the scope is
// always the session user, never a query parameter.
func (h *UsageHandler) totals(w http.ResponseWriter, r *http.Request) {
	viewer, ok := UserFrom(r.Context())
	if !ok {
		writeAdminError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
		return
	}
	result, err := h.Usage.UsagePersonalTotals(r.Context(), viewer.ID, time.Now())
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, "internal_error", "failed to query usage totals")
		return
	}
	writeAdminOK(w, result)
}

const modelStatsWindow = 12 * time.Hour

// modelStats reports per-model success rate, latency and output throughput
// over the last 12 hours, including configured models with no traffic.
func (h *UsageHandler) modelStats(w http.ResponseWriter, r *http.Request) {
	if _, ok := UserFrom(r.Context()); !ok {
		writeAdminError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
		return
	}
	stats, err := h.Usage.ModelStats(r.Context(), time.Now().Add(-modelStatsWindow))
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, "internal_error", "failed to query model stats")
		return
	}

	seen := make(map[string]bool, len(stats))
	items := make([]map[string]any, 0, len(stats))
	appendItem := func(model string, requests, errors int64, avgLatency float64, completion, latencySum int64) {
		item := map[string]any{
			"model":          model,
			"requests":       requests,
			"errors":         errors,
			"success_rate":   nil,
			"avg_latency_ms": nil,
			"throughput_tps": nil,
		}
		if requests > 0 {
			item["success_rate"] = float64(requests-errors) / float64(requests)
			item["avg_latency_ms"] = avgLatency
		}
		if latencySum > 0 {
			item["throughput_tps"] = float64(completion) / (float64(latencySum) / 1000)
		}
		items = append(items, item)
	}
	for _, s := range stats {
		seen[s.Model] = true
		appendItem(s.Model, s.Requests, s.Errors, s.AvgLatencyMs, s.CompletionTokens, s.LatencySumMs)
	}
	if h.Models != nil {
		catalog, err := h.Models.ListModels(r.Context())
		if err != nil {
			writeAdminError(w, http.StatusInternalServerError, "internal_error", "failed to list models")
			return
		}
		for _, model := range catalog {
			if !seen[model] {
				appendItem(model, 0, 0, 0, 0, 0)
			}
		}
	}
	writeAdminOK(w, map[string]any{
		"window_hours": 12,
		"items":        items,
	})
}

// analysisView derives rate metrics from one aggregate row.
func analysisView(row usage.AnalysisRow, minutes float64) map[string]any {
	v := map[string]any{
		"key":                row.Key,
		"requests":           row.Requests,
		"prompt_tokens":      row.PromptTokens,
		"completion_tokens":  row.CompletionTokens,
		"cache_read_tokens":  row.CacheReadTokens,
		"cache_write_tokens": row.CacheWriteTokens,
		"errors":             row.Errors,
		"avg_latency_ms":     nil,
		"success_rate":       nil,
		"throughput_tps":     nil,
		"rpm":                0.0,
		"tpm":                0.0,
	}
	if row.LatencyCount > 0 {
		v["avg_latency_ms"] = float64(row.LatencySumMs) / float64(row.LatencyCount)
	}
	if row.Requests > 0 {
		v["success_rate"] = float64(row.Requests-row.Errors) / float64(row.Requests)
	}
	if row.LatencySumMs > 0 {
		v["throughput_tps"] = float64(row.CompletionTokens) / (float64(row.LatencySumMs) / 1000)
	}
	if minutes > 0 {
		v["rpm"] = float64(row.Requests) / minutes
		v["tpm"] = float64(row.PromptTokens+row.CompletionTokens) / minutes
	}
	return v
}

// analysis serves the admin data board: totals and per-model breakdown with
// RPM/TPM, success rate, latency and throughput over the selected range.
func (h *UsageHandler) analysis(w http.ResponseWriter, r *http.Request) {
	start, end, msg := parseUsageRange(r, maxDaySpan)
	if msg != "" {
		writeAdminError(w, http.StatusBadRequest, "invalid_request", msg)
		return
	}
	result, err := h.Usage.UsageAnalysis(r.Context(), start, end)
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, "internal_error", "failed to query usage analysis")
		return
	}
	minutes := end.Sub(start).Minutes()
	items := make([]map[string]any, 0, len(result.Items))
	for _, row := range result.Items {
		items = append(items, analysisView(row, minutes))
	}
	writeAdminOK(w, map[string]any{
		"range": rangeView(start, end),
		"total": analysisView(result.Total, minutes),
		"items": items,
	})
}

// ranking serves the token leaderboard. The user board can be switched off
// for non-admins via ranking.user_ranking_enabled; admins always see it.
func (h *UsageHandler) ranking(w http.ResponseWriter, r *http.Request) {
	viewer, ok := UserFrom(r.Context())
	if !ok {
		writeAdminError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
		return
	}
	kind := r.URL.Query().Get("kind")
	if kind == "" {
		kind = "model"
	}
	if kind != "model" && kind != "user" {
		writeAdminError(w, http.StatusBadRequest, "invalid_request", "kind must be model or user")
		return
	}
	if kind == "user" && !viewer.IsAdmin() && h.Settings != nil &&
		h.Settings().Ranking.UserRankingEnabled == 0 {
		writeAdminError(w, http.StatusForbidden, "ranking_disabled", "user ranking is disabled by the administrator")
		return
	}
	start, end, msg := parseUsageRange(r, maxRankingSpan)
	if msg != "" {
		writeAdminError(w, http.StatusBadRequest, "invalid_request", msg)
		return
	}
	rows, err := h.Usage.UsageRanking(r.Context(), start, end, kind)
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, "internal_error", "failed to query ranking")
		return
	}
	items := make([]map[string]any, 0, len(rows))
	for i, row := range rows {
		items = append(items, map[string]any{
			"rank":              i + 1,
			"key":               row.Key,
			"name":              row.Name,
			"requests":          row.Requests,
			"prompt_tokens":     row.PromptTokens,
			"completion_tokens": row.CompletionTokens,
			"total_tokens":      row.PromptTokens + row.CompletionTokens,
			"errors":            row.Errors,
		})
	}
	writeAdminOK(w, map[string]any{
		"kind":  kind,
		"range": rangeView(start, end),
		"items": items,
	})
}

// heatmapStart resolves the oldest visible month from settings; an empty
// value falls back to a six month window ending at the current month.
func heatmapStart(oldestMonth string, now time.Time) time.Time {
	current := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
	if oldestMonth != "" {
		if month, err := time.Parse("2006-01", oldestMonth); err == nil {
			return month.UTC()
		}
	}
	return current.AddDate(0, -5, 0)
}

// heatmap serves the per-day usage calendar. Non-admin viewers are pinned to
// their own usage; admins may scope to all users (0) or a single user_id.
func (h *UsageHandler) heatmap(w http.ResponseWriter, r *http.Request) {
	scope, ok := usageViewer(w, r)
	if !ok {
		return
	}
	metric := r.URL.Query().Get("metric")
	if metric == "" {
		metric = "tokens"
	}
	if metric != "tokens" && metric != "requests" {
		writeAdminError(w, http.StatusBadRequest, "invalid_request", "metric must be tokens or requests")
		return
	}

	thresholdMode, oldestMonth := "auto", ""
	var thresholdValue int64 = 1
	if h.Settings != nil {
		heatmap := h.Settings().Heatmap
		thresholdMode, thresholdValue, oldestMonth = heatmap.ThresholdMode, heatmap.ThresholdValue, heatmap.OldestMonth
	}
	now := time.Now().UTC()
	start := heatmapStart(oldestMonth, now)
	if span := now.Sub(start); span > maxHeatmapSpan {
		start = now.Add(-maxHeatmapSpan)
	}

	days, err := h.Usage.UsageHeatmap(r.Context(), usage.HeatmapQuery{
		Start: start, End: now, ScopeUserID: scope,
	})
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, "internal_error", "failed to query usage heatmap")
		return
	}
	var maxTokens, maxRequests int64
	items := make([]map[string]any, 0, len(days))
	for _, day := range days {
		if day.Tokens > maxTokens {
			maxTokens = day.Tokens
		}
		if day.Requests > maxRequests {
			maxRequests = day.Requests
		}
		items = append(items, map[string]any{
			"date":     day.Date,
			"requests": day.Requests,
			"tokens":   day.Tokens,
		})
	}
	writeAdminOK(w, map[string]any{
		"metric":        metric,
		"scope_user_id": scope,
		"range":         rangeView(start, now),
		"oldest_month":  oldestMonth,
		"threshold": map[string]any{
			"mode":  thresholdMode,
			"value": thresholdValue,
		},
		"max": map[string]any{
			"tokens":   maxTokens,
			"requests": maxRequests,
		},
		"items": items,
	})
}

func (h *UsageHandler) summary(w http.ResponseWriter, r *http.Request) {
	scope, ok := usageViewer(w, r)
	if !ok {
		return
	}
	start, end, msg := parseUsageRange(r, maxSummarySpan)
	if msg != "" {
		writeAdminError(w, http.StatusBadRequest, "invalid_request", msg)
		return
	}
	groupBy := r.URL.Query().Get("group_by")
	if groupBy == "" {
		groupBy = "model"
	}

	result, err := h.Usage.UsageSummary(r.Context(), usage.SummaryQuery{
		Start: start, End: end, GroupBy: groupBy, ScopeUserID: scope,
	})
	if errors.Is(err, usage.ErrInvalidGroupBy) {
		writeAdminError(w, http.StatusBadRequest, "invalid_request",
			"group_by must be model, channel, user, entry_protocol or kind")
		return
	}
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, "internal_error", "failed to query usage summary")
		return
	}
	writeAdminOK(w, map[string]any{
		"range": rangeView(start, end),
		"total": result.Total,
		"items": result.Items,
	})
}

func (h *UsageHandler) timeseries(w http.ResponseWriter, r *http.Request) {
	scope, ok := usageViewer(w, r)
	if !ok {
		return
	}
	interval := r.URL.Query().Get("interval")
	var maxSpan time.Duration
	switch interval {
	case "hour":
		maxSpan = maxHourSpan
	case "day":
		maxSpan = maxDaySpan
	default:
		writeAdminError(w, http.StatusBadRequest, "invalid_request", "interval must be hour or day")
		return
	}
	start, end, msg := parseUsageRange(r, maxSpan)
	if msg != "" {
		writeAdminError(w, http.StatusBadRequest, "invalid_request", msg)
		return
	}
	channelID, msg := parseUsageChannelID(r)
	if msg != "" {
		writeAdminError(w, http.StatusBadRequest, "invalid_request", msg)
		return
	}

	points, err := h.Usage.UsageTimeseries(r.Context(), usage.TimeseriesQuery{
		Start: start, End: end, Interval: interval,
		Model: r.URL.Query().Get("model"), ChannelID: channelID, ScopeUserID: scope,
	})
	if errors.Is(err, usage.ErrInvalidInterval) {
		writeAdminError(w, http.StatusBadRequest, "invalid_request", "interval must be hour or day")
		return
	}
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, "internal_error", "failed to query usage timeseries")
		return
	}

	items := make([]map[string]any, 0, len(points))
	for _, p := range points {
		items = append(items, map[string]any{
			"bucket":            p.Bucket.UTC().Format(time.RFC3339),
			"requests":          p.Requests,
			"prompt_tokens":     p.PromptTokens,
			"completion_tokens": p.CompletionTokens,
			"errors":            p.Errors,
			"avg_latency_ms":    p.AvgLatencyMs,
		})
	}
	writeAdminOK(w, map[string]any{
		"interval": interval,
		"range":    rangeView(start, end),
		"items":    items,
	})
}

func (h *UsageHandler) logs(w http.ResponseWriter, r *http.Request) {
	scope, ok := usageViewer(w, r)
	if !ok {
		return
	}
	start, end, msg := parseUsageRange(r, maxSummarySpan)
	if msg != "" {
		writeAdminError(w, http.StatusBadRequest, "invalid_request", msg)
		return
	}
	channelID, msg := parseUsageChannelID(r)
	if msg != "" {
		writeAdminError(w, http.StatusBadRequest, "invalid_request", msg)
		return
	}
	q := r.URL.Query()
	status := q.Get("status")
	switch status {
	case "", "all", "success", "error":
	default:
		writeAdminError(w, http.StatusBadRequest, "invalid_request", "status must be all, success or error")
		return
	}
	page, ok := parseUsagePage(q.Get("page"), 1, 0)
	if !ok {
		writeAdminError(w, http.StatusBadRequest, "invalid_request", "page must be a positive integer")
		return
	}
	pageSize, ok := parseUsagePage(q.Get("page_size"), defaultUsagePages, maxUsagePageSize)
	if !ok {
		writeAdminError(w, http.StatusBadRequest, "invalid_request", "page_size must be between 1 and 1000")
		return
	}
	requestID := q.Get("request_id")
	if len(requestID) > 128 {
		writeAdminError(w, http.StatusBadRequest, "invalid_request", "request_id is too long")
		return
	}

	items, total, err := h.Usage.UsageLogs(r.Context(), usage.LogFilter{
		Start: start, End: end,
		RequestID: requestID, Model: q.Get("model"), ChannelID: channelID,
		Status: status, ScopeUserID: scope, Page: page, PageSize: pageSize,
	})
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, "internal_error", "failed to query usage logs")
		return
	}
	writeAdminOK(w, map[string]any{
		"items":     items,
		"total":     total,
		"page":      page,
		"page_size": pageSize,
	})
}
