package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/fishpond-studio/Weirgate/internal/auth"
	"github.com/fishpond-studio/Weirgate/internal/usage"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

type captureUsageStore struct {
	summaryQ    usage.SummaryQuery
	timeseriesQ usage.TimeseriesQuery
	logFilter   usage.LogFilter
	summary     *usage.SummaryResult
	points      []usage.TimeseriesPoint
	logs        []usage.Log
	total       int64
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
