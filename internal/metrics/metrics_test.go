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
	// Labelled vectors only appear once they have at least one sample.
	r.ObserveRequest(http.MethodGet, "GET /v1/models", 200, time.Millisecond)
	r.AuthToken.WithLabelValues("ok").Inc()
	r.UsageRecords.Inc()

	rec := httptest.NewRecorder()
	r.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))

	require.Equal(t, http.StatusOK, rec.Code)
	body := rec.Body.String()

	for _, name := range []string{
		"weirgate_http_requests_total",
		"weirgate_auth_token_total",
		"weirgate_channel_cache_age_seconds",
		"weirgate_usage_records_total",
	} {
		assert.Contains(t, body, name)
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
