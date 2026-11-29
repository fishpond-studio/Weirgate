package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/fishpond-studio/Weirgate/internal/auth"
	"github.com/fishpond-studio/Weirgate/internal/config"
	"github.com/fishpond-studio/Weirgate/internal/usage"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

type captureUsageStore struct {
	summaryQ     usage.SummaryQuery
	timeseriesQ  usage.TimeseriesQuery
	logFilter    usage.LogFilter
	summary      *usage.SummaryResult
	points       []usage.TimeseriesPoint
	logs         []usage.Log
	total        int64
	totals       *usage.PersonalTotals
	totalsUserID int64
	modelStats   []usage.ModelStat
	analysis     *usage.AnalysisResult
	ranking      []usage.RankingRow
	rankingKind  string
	heatmapQ     usage.HeatmapQuery
	heatmap      []usage.HeatmapDay
}

func (c *captureUsageStore) UsageSummary(_ context.Context, q usage.SummaryQuery) (*usage.SummaryResult, error) {
	c.summaryQ = q
	if q.GroupBy != "model" && q.GroupBy != "channel" && q.GroupBy != "user" && q.GroupBy != "entry_protocol" && q.GroupBy != "kind" {
		return nil, usage.ErrInvalidGroupBy
	}
	if c.summary != nil {
		return c.summary, nil
	}
	return &usage.SummaryResult{}, nil
}

func (c *captureUsageStore) UsageTimeseries(_ context.Context, q usage.TimeseriesQuery) ([]usage.TimeseriesPoint, error) {
	c.timeseriesQ = q
	return c.points, nil
}

func (c *captureUsageStore) UsageLogs(_ context.Context, f usage.LogFilter) ([]usage.Log, int64, error) {
	c.logFilter = f
	return c.logs, c.total, nil
}

func (c *captureUsageStore) UsagePersonalTotals(_ context.Context, userID int64, _ time.Time) (*usage.PersonalTotals, error) {
	c.totalsUserID = userID
	if c.totals != nil {
		return c.totals, nil
	}
	return &usage.PersonalTotals{}, nil
}

func (c *captureUsageStore) ModelStats(_ context.Context, _ time.Time) ([]usage.ModelStat, error) {
	return c.modelStats, nil
}

func (c *captureUsageStore) UsageAnalysis(_ context.Context, _, _ time.Time) (*usage.AnalysisResult, error) {
	if c.analysis != nil {
		return c.analysis, nil
	}
	return &usage.AnalysisResult{}, nil
}

func (c *captureUsageStore) UsageRanking(_ context.Context, _, _ time.Time, kind string) ([]usage.RankingRow, error) {
	c.rankingKind = kind
	return c.ranking, nil
}

func (c *captureUsageStore) UsageHeatmap(_ context.Context, q usage.HeatmapQuery) ([]usage.HeatmapDay, error) {
	c.heatmapQ = q
	return c.heatmap, nil
}

func usageRequest(t *testing.T, h *UsageHandler, user *auth.User, target string) *httptest.ResponseRecorder {
	t.Helper()
	mux := http.NewServeMux()
	h.RegisterRoutes(mux)
	req := httptest.NewRequest(http.MethodGet, target, nil)
	if user != nil {
		req = req.WithContext(withUserContext(req.Context(), user))
	}
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	return rec
}

func withUserContext(ctx context.Context, u *auth.User) context.Context {
	return context.WithValue(ctx, ctxKeyUser, u)
}

func TestUsageSummary_NormalUserScoped(t *testing.T) {
	t.Parallel()
	store := &captureUsageStore{summary: &usage.SummaryResult{
		Total: usage.SummaryItem{Requests: 3},
		Items: []usage.SummaryItem{{Key: "gpt-4o", Requests: 3}},
	}}
	h := &UsageHandler{Usage: store}
	user := &auth.User{ID: 42, Role: auth.RoleUser}

	rec := usageRequest(t, h, user,
		"/api/usage/summary?start=2026-11-01T00:00:00Z&end=2026-11-02T00:00:00Z&user_id=1")
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, int64(42), store.summaryQ.ScopeUserID, "normal user's user_id param must be ignored")
	assert.Equal(t, "model", store.summaryQ.GroupBy)
	assert.True(t, gjson.Get(rec.Body.String(), "success").Bool())
	assert.Equal(t, int64(3), gjson.Get(rec.Body.String(), "data.total.requests").Int())
}

func TestUsageSummary_AdminScopes(t *testing.T) {
	t.Parallel()
	store := &captureUsageStore{}
	h := &UsageHandler{Usage: store}
	admin := &auth.User{ID: 1, Role: auth.RoleAdmin}

	rec := usageRequest(t, h, admin,
		"/api/usage/summary?start=2026-11-01T00:00:00Z&end=2026-11-02T00:00:00Z")
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, int64(0), store.summaryQ.ScopeUserID)

	rec = usageRequest(t, h, admin,
		"/api/usage/summary?start=2026-11-01T00:00:00Z&end=2026-11-02T00:00:00Z&user_id=7&group_by=channel")
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, int64(7), store.summaryQ.ScopeUserID)
	assert.Equal(t, "channel", store.summaryQ.GroupBy)
}

func TestUsageSummary_Validation(t *testing.T) {
	t.Parallel()
	h := &UsageHandler{Usage: &captureUsageStore{}}
	admin := &auth.User{ID: 1, Role: auth.RoleAdmin}

	cases := []struct {
		name, target string
		status       int
	}{
		{"missing range", "/api/usage/summary", http.StatusBadRequest},
		{"bad start", "/api/usage/summary?start=yesterday&end=2026-11-02T00:00:00Z", http.StatusBadRequest},
		{"reversed", "/api/usage/summary?start=2026-11-02T00:00:00Z&end=2026-11-01T00:00:00Z", http.StatusBadRequest},
		{"span too large", "/api/usage/summary?start=2026-09-01T00:00:00Z&end=2026-11-01T00:00:00Z", http.StatusBadRequest},
		{"bad group", "/api/usage/summary?start=2026-11-01T00:00:00Z&end=2026-11-02T00:00:00Z&group_by=model%3B%20DROP%20TABLE%20users", http.StatusBadRequest},
		{"bad user id", "/api/usage/summary?start=2026-11-01T00:00:00Z&end=2026-11-02T00:00:00Z&user_id=abc", http.StatusBadRequest},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := usageRequest(t, h, admin, tc.target)
			assert.Equal(t, tc.status, rec.Code)
		})
	}

	rec := usageRequest(t, h, nil, "/api/usage/summary?start=2026-11-01T00:00:00Z&end=2026-11-02T00:00:00Z")
	assert.Equal(t, http.StatusUnauthorized, rec.Code)
}

func TestUsageTimeseries(t *testing.T) {
	t.Parallel()
	bucket := time.Date(2026, 11, 1, 10, 0, 0, 0, time.UTC)
	store := &captureUsageStore{points: []usage.TimeseriesPoint{
		{Bucket: bucket, Requests: 5, Errors: 1, AvgLatencyMs: 100},
	}}
	h := &UsageHandler{Usage: store}
	user := &auth.User{ID: 42, Role: auth.RoleUser}

	rec := usageRequest(t, h, user,
		"/api/usage/timeseries?start=2026-11-01T00:00:00Z&end=2026-11-02T00:00:00Z&interval=hour&model=gpt-4o&channel_id=2")
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "hour", store.timeseriesQ.Interval)
	assert.Equal(t, "gpt-4o", store.timeseriesQ.Model)
	assert.Equal(t, int64(2), store.timeseriesQ.ChannelID)
	assert.Equal(t, int64(42), store.timeseriesQ.ScopeUserID)
	body := rec.Body.String()
	assert.Equal(t, "2026-11-01T10:00:00Z", gjson.Get(body, "data.items.0.bucket").String())

	// hour span > 7 days rejected; day span up to 90 days allowed.
	rec = usageRequest(t, h, user,
		"/api/usage/timeseries?start=2026-10-01T00:00:00Z&end=2026-11-01T00:00:00Z&interval=hour")
	assert.Equal(t, http.StatusBadRequest, rec.Code)
	rec = usageRequest(t, h, user,
		"/api/usage/timeseries?start=2026-10-01T00:00:00Z&end=2026-11-01T00:00:00Z&interval=day")
	assert.Equal(t, http.StatusOK, rec.Code)
	rec = usageRequest(t, h, user,
		"/api/usage/timeseries?start=2026-11-01T00:00:00Z&end=2026-11-02T00:00:00Z&interval=week")
	assert.Equal(t, http.StatusBadRequest, rec.Code)
}

func TestUsageLogs_PaginationAndFilters(t *testing.T) {
	t.Parallel()
	store := &captureUsageStore{logs: []usage.Log{{ID: 1, RequestID: "req-1"}}, total: 1}
	h := &UsageHandler{Usage: store}
	user := &auth.User{ID: 42, Role: auth.RoleUser}

	rec := usageRequest(t, h, user,
		"/api/usage/logs?start=2026-11-01T00:00:00Z&end=2026-11-02T00:00:00Z&status=error&request_id=req-1&page=2&page_size=50")
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "error", store.logFilter.Status)
	assert.Equal(t, "req-1", store.logFilter.RequestID)
	assert.Equal(t, 2, store.logFilter.Page)
	assert.Equal(t, 50, store.logFilter.PageSize)
	assert.Equal(t, int64(42), store.logFilter.ScopeUserID)

	var body map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))

	rec = usageRequest(t, h, user,
		"/api/usage/logs?start=2026-11-01T00:00:00Z&end=2026-11-02T00:00:00Z&page_size=5000")
	assert.Equal(t, http.StatusBadRequest, rec.Code)
	rec = usageRequest(t, h, user,
		"/api/usage/logs?start=2026-11-01T00:00:00Z&end=2026-11-02T00:00:00Z&status=bogus")
	assert.Equal(t, http.StatusBadRequest, rec.Code)
	rec = usageRequest(t, h, user,
		"/api/usage/logs?start=2026-11-01T00:00:00Z&end=2026-11-02T00:00:00Z&page=abc")
	assert.Equal(t, http.StatusBadRequest, rec.Code, "garbage page must be rejected, not defaulted")
	rec = usageRequest(t, h, user,
		"/api/usage/logs?start=2026-11-01T00:00:00Z&end=2026-11-02T00:00:00Z&page_size=-3")
	assert.Equal(t, http.StatusBadRequest, rec.Code)
}

func TestUsageTotals_AlwaysScopedToViewer(t *testing.T) {
	t.Parallel()
	store := &captureUsageStore{totals: &usage.PersonalTotals{
		Last24h: usage.SummaryItem{Requests: 2, PromptTokens: 10, CompletionTokens: 5},
		AllTime: usage.SummaryItem{Requests: 9, PromptTokens: 100, CompletionTokens: 50},
	}}
	h := &UsageHandler{Usage: store}

	rec := usageRequest(t, h, nil, "/api/usage/totals")
	assert.Equal(t, http.StatusUnauthorized, rec.Code)

	admin := &auth.User{ID: 1, Role: auth.RoleAdmin}
	rec = usageRequest(t, h, admin, "/api/usage/totals?user_id=42")
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, int64(1), store.totalsUserID, "totals must ignore user_id and use the viewer")
	assert.Equal(t, int64(9), gjson.Get(rec.Body.String(), "data.all_time.requests").Int())
	assert.Equal(t, int64(2), gjson.Get(rec.Body.String(), "data.last_24h.requests").Int())
}

func TestModelStats_MergesCatalogAndComputesRates(t *testing.T) {
	t.Parallel()
	store := &captureUsageStore{modelStats: []usage.ModelStat{
		{Model: "gpt-4o", Requests: 10, Errors: 1, AvgLatencyMs: 200, CompletionTokens: 500, LatencySumMs: 2000},
	}}
	h := &UsageHandler{Usage: store, Models: staticModels{"gpt-4o", "idle-model"}}
	user := &auth.User{ID: 7, Role: auth.RoleUser}

	rec := usageRequest(t, h, nil, "/api/model-stats")
	assert.Equal(t, http.StatusUnauthorized, rec.Code)

	rec = usageRequest(t, h, user, "/api/model-stats")
	require.Equal(t, http.StatusOK, rec.Code)
	body := rec.Body.String()
	assert.Equal(t, int64(12), gjson.Get(body, "data.window_hours").Int())
	items := gjson.Get(body, "data.items").Array()
	require.Len(t, items, 2)
	assert.Equal(t, "gpt-4o", items[0].Get("model").String())
	assert.InDelta(t, 0.9, items[0].Get("success_rate").Float(), 1e-9)
	assert.InDelta(t, 200.0, items[0].Get("avg_latency_ms").Float(), 1e-9)
	assert.InDelta(t, 250.0, items[0].Get("throughput_tps").Float(), 1e-9)
	assert.Equal(t, "idle-model", items[1].Get("model").String())
	assert.Equal(t, int64(0), items[1].Get("requests").Int())
	assert.True(t, items[1].Get("success_rate").Value() == nil)
	assert.True(t, items[1].Get("avg_latency_ms").Value() == nil)
	assert.True(t, items[1].Get("throughput_tps").Value() == nil)
}

func TestUsageAnalysis_AdminOnlyAndDerivedMetrics(t *testing.T) {
	t.Parallel()
	store := &captureUsageStore{analysis: &usage.AnalysisResult{
		Total: usage.AnalysisRow{Requests: 120, PromptTokens: 600, CompletionTokens: 300,
			CacheReadTokens: 40, CacheWriteTokens: 10, Errors: 6, LatencySumMs: 60000, LatencyCount: 120},
		Items: []usage.AnalysisRow{{Key: "gpt-4o", Requests: 120, PromptTokens: 600, CompletionTokens: 300,
			LatencySumMs: 60000, LatencyCount: 120}},
	}}
	h := &UsageHandler{Usage: store}
	admin := &auth.User{ID: 1, Role: auth.RoleAdmin}
	user := &auth.User{ID: 2, Role: auth.RoleUser}
	target := "/api/usage/analysis?start=2026-11-01T00:00:00Z&end=2026-11-01T02:00:00Z"

	rec := usageRequest(t, h, user, target)
	assert.Equal(t, http.StatusForbidden, rec.Code)

	rec = usageRequest(t, h, admin, target)
	require.Equal(t, http.StatusOK, rec.Code)
	body := rec.Body.String()
	total := gjson.Get(body, "data.total")
	assert.InDelta(t, 1.0, total.Get("rpm").Float(), 1e-9, "120 requests / 120 minutes")
	assert.InDelta(t, 7.5, total.Get("tpm").Float(), 1e-9, "900 tokens / 120 minutes")
	assert.InDelta(t, 0.95, total.Get("success_rate").Float(), 1e-9)
	assert.InDelta(t, 500.0, total.Get("avg_latency_ms").Float(), 1e-9)
	assert.InDelta(t, 5.0, total.Get("throughput_tps").Float(), 1e-9, "300 tokens / 60s")
	assert.Equal(t, int64(40), total.Get("cache_read_tokens").Int())
	assert.Equal(t, int64(10), total.Get("cache_write_tokens").Int())
	assert.Equal(t, "gpt-4o", gjson.Get(body, "data.items.0.key").String())
}

func TestUsageRanking_KindValidationAndUserGate(t *testing.T) {
	t.Parallel()
	store := &captureUsageStore{ranking: []usage.RankingRow{
		{Key: "2", Name: "Bob", Requests: 5, PromptTokens: 100, CompletionTokens: 50},
	}}
	off := &config.Settings{}
	off.Ranking.UserRankingEnabled = 0
	on := &config.Settings{}
	on.Ranking.UserRankingEnabled = 1

	h := &UsageHandler{Usage: store, Settings: func() *config.Settings { return off }}
	user := &auth.User{ID: 2, Role: auth.RoleUser}
	admin := &auth.User{ID: 1, Role: auth.RoleAdmin}
	target := "/api/usage/ranking?start=2026-11-01T00:00:00Z&end=2026-11-02T00:00:00Z&kind=user"

	rec := usageRequest(t, h, user, target)
	assert.Equal(t, http.StatusForbidden, rec.Code)
	assert.Equal(t, "ranking_disabled", gjson.Get(rec.Body.String(), "error.code").String())

	rec = usageRequest(t, h, admin, target)
	require.Equal(t, http.StatusOK, rec.Code, "admins bypass the gate")
	assert.Equal(t, "Bob", gjson.Get(rec.Body.String(), "data.items.0.name").String())
	assert.Equal(t, int64(150), gjson.Get(rec.Body.String(), "data.items.0.total_tokens").Int())
	assert.Equal(t, int64(1), gjson.Get(rec.Body.String(), "data.items.0.rank").Int())

	h.Settings = func() *config.Settings { return on }
	rec = usageRequest(t, h, user, target)
	assert.Equal(t, http.StatusOK, rec.Code)

	rec = usageRequest(t, h, user, "/api/usage/ranking?start=2026-11-01T00:00:00Z&end=2026-11-02T00:00:00Z&kind=bogus")
	assert.Equal(t, http.StatusBadRequest, rec.Code)

	rec = usageRequest(t, h, user, "/api/usage/ranking?start=2026-11-01T00:00:00Z&end=2026-11-02T00:00:00Z")
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "model", store.rankingKind, "kind defaults to model")
}

func TestUsageHeatmap_ScopeAndMetric(t *testing.T) {
	t.Parallel()
	store := &captureUsageStore{heatmap: []usage.HeatmapDay{
		{Date: "2026-11-01", Requests: 3, Tokens: 300},
		{Date: "2026-11-02", Requests: 1, Tokens: 50},
	}}
	settings := &config.Settings{}
	settings.Heatmap.ThresholdMode = "manual"
	settings.Heatmap.ThresholdValue = 500
	settings.Heatmap.OldestMonth = "2026-06"
	h := &UsageHandler{Usage: store, Settings: func() *config.Settings { return settings }}
	user := &auth.User{ID: 42, Role: auth.RoleUser}
	admin := &auth.User{ID: 1, Role: auth.RoleAdmin}

	rec := usageRequest(t, h, user, "/api/usage/heatmap?user_id=1")
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, int64(42), store.heatmapQ.ScopeUserID, "normal user's user_id param must be ignored")
	body := rec.Body.String()
	assert.Equal(t, "tokens", gjson.Get(body, "data.metric").String())
	assert.Equal(t, "manual", gjson.Get(body, "data.threshold.mode").String())
	assert.Equal(t, int64(500), gjson.Get(body, "data.threshold.value").Int())
	assert.Equal(t, "2026-06-01T00:00:00Z", gjson.Get(body, "data.range.start").String())
	assert.Equal(t, int64(300), gjson.Get(body, "data.max.tokens").Int())
	assert.Equal(t, int64(3), gjson.Get(body, "data.max.requests").Int())
	assert.Equal(t, "2026-11-01", gjson.Get(body, "data.items.0.date").String())

	rec = usageRequest(t, h, admin, "/api/usage/heatmap?metric=requests")
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, int64(0), store.heatmapQ.ScopeUserID, "admin without user_id sees all users")
	assert.Equal(t, "requests", gjson.Get(rec.Body.String(), "data.metric").String())

	rec = usageRequest(t, h, admin, "/api/usage/heatmap?user_id=7")
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, int64(7), store.heatmapQ.ScopeUserID)

	rec = usageRequest(t, h, user, "/api/usage/heatmap?metric=bogus")
	assert.Equal(t, http.StatusBadRequest, rec.Code)
}

func TestUsageHeatmap_DefaultsToAutoSixMonths(t *testing.T) {
	t.Parallel()
	store := &captureUsageStore{}
	h := &UsageHandler{Usage: store}

	rec := usageRequest(t, h, &auth.User{ID: 1, Role: auth.RoleUser}, "/api/usage/heatmap")
	require.Equal(t, http.StatusOK, rec.Code)
	body := rec.Body.String()
	assert.Equal(t, "auto", gjson.Get(body, "data.threshold.mode").String())
	assert.Equal(t, "", gjson.Get(body, "data.oldest_month").String())
	start, err := time.Parse(time.RFC3339, gjson.Get(body, "data.range.start").String())
	require.NoError(t, err)
	now := time.Now().UTC()
	firstOfCurrent := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
	assert.Equal(t, firstOfCurrent.AddDate(0, -5, 0), start)
}
