package httpapi

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/fishpond-studio/Weirgate/internal/auth"
	"github.com/fishpond-studio/Weirgate/internal/usage"
)

// UsageQuerier is the read surface the usage endpoints need.
type UsageQuerier interface {
	UsageSummary(ctx context.Context, q usage.SummaryQuery) (*usage.SummaryResult, error)
	UsageTimeseries(ctx context.Context, q usage.TimeseriesQuery) ([]usage.TimeseriesPoint, error)
	UsageLogs(ctx context.Context, f usage.LogFilter) ([]usage.Log, int64, error)
	UsagePersonalTotals(ctx context.Context, userID int64, now time.Time) (*usage.PersonalTotals, error)
	ModelStats(ctx context.Context, since time.Time) ([]usage.ModelStat, error)
}

// UsageHandler serves /api/usage/* with handler-enforced permission scoping.
type UsageHandler struct {
	Usage  UsageQuerier
	Models ModelLister
}

// RegisterRoutes mounts usage endpoints.
func (h *UsageHandler) RegisterRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/usage/summary", h.summary)
	mux.HandleFunc("GET /api/usage/timeseries", h.timeseries)
	mux.HandleFunc("GET /api/usage/logs", h.logs)
	mux.HandleFunc("GET /api/usage/totals", h.totals)
	mux.HandleFunc("GET /api/model-stats", h.modelStats)
}

const (
	maxSummarySpan    = 31 * 24 * time.Hour
	maxHourSpan       = 7 * 24 * time.Hour
	maxDaySpan        = 90 * 24 * time.Hour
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
