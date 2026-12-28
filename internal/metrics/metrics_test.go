package metrics

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestHandler_ExposesRegisteredCollectors(t *testing.T) {
	r := New()
	// Labeled vectors only appear once they have at least one sample.
	r.ObserveRequest(http.MethodGet, "GET /v1/models", 200, time.Millisecond)
	r.AuthToken.WithLabelValues("ok").Inc()
	r.UsageRecords.Inc()
	r.DailyQuotaErrorInc()

	rec := httptest.NewRecorder()
	r.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))

	require.Equal(t, http.StatusOK, rec.Code)
	body := rec.Body.String()

	for _, name := range []string{
		"weirgate_http_requests_total",
		"weirgate_auth_token_total",
		"weirgate_channel_cache_age_seconds",
		"weirgate_usage_records_total",
		"weirgate_daily_quota_errors_total",
		"weirgate_data_dir_writable",
	} {
		assert.Contains(t, body, name)
	}
}

func TestSetDataDirWritable(t *testing.T) {
	for _, tt := range []struct {
		writable bool
		expect   string
	}{
		{true, "weirgate_data_dir_writable 1"},
		{false, "weirgate_data_dir_writable 0"},
	} {
		t.Run(tt.expect, func(t *testing.T) {
			r := New()
			r.SetDataDirWritable(tt.writable)

			rec := httptest.NewRecorder()
			r.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))

			assert.Contains(t, rec.Body.String(), tt.expect)
		})
	}
}

func TestObserveRequest_UsesStatusClass(t *testing.T) {
	r := New()
	r.ObserveRequest(http.MethodGet, "GET /v1/models", 200, 10*time.Millisecond)
	r.ObserveRequest(http.MethodGet, "GET /v1/models", 401, 5*time.Millisecond)
	r.ObserveRequest(http.MethodGet, "GET /v1/models", 503, 5*time.Millisecond)

	rec := httptest.NewRecorder()
	r.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	body := rec.Body.String()

	assert.True(t, strings.Contains(body, `status="2xx"`))
	assert.True(t, strings.Contains(body, `status="4xx"`))
	assert.True(t, strings.Contains(body, `status="5xx"`))
}

func TestStatusClass(t *testing.T) {
	assert.Equal(t, "2xx", statusClass(200))
	assert.Equal(t, "3xx", statusClass(301))
	assert.Equal(t, "4xx", statusClass(404))
	assert.Equal(t, "5xx", statusClass(500))
}
