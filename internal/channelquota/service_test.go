package channelquota

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fishpond-studio/Weirgate/internal/channel"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func quotaFixture(t *testing.T, protocol channel.Protocol, handler http.HandlerFunc) (*Service, *channel.Channel, *atomic.Int32) {
	t.Helper()
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		handler(w, r)
	}))
	t.Cleanup(server.Close)
	client := server.Client()
	client.CheckRedirect = noRedirect
	service := NewService()
	service.client = func(*channel.Channel) (httpDoer, error) { return client, nil }
	ch := &channel.Channel{
		ID: 1, Type: protocol, BaseURL: server.URL + "/v1",
		Keys:   []channel.Key{{ID: 1, Secret: "sk-quota-secret", Status: channel.StatusEnabled}},
		Models: []string{"public-model"}, ModelMapping: map[string]string{"public-model": "upstream-model"},
	}
	return service, ch, &calls
}

type doneObservedContext struct {
	context.Context
	observed chan struct{}
	once     sync.Once
}

func (c *doneObservedContext) Done() <-chan struct{} {
	c.once.Do(func() { close(c.observed) })
	return c.Context.Done()
}

func TestBalanceProviders(t *testing.T) {
	tests := []struct {
		name, path, body, source, key string
		remaining                     float64
	}{
		{"openrouter", "/api/v1/credits", `{"data":{"total_credits":10,"total_usage":2.5}}`, SourceOpenRouterCredits, "credit_balance", 7.5},
		{"deepseek", "/user/balance", `{"is_available":true,"balance_infos":[{"currency":"CNY","current_balance":20}]}`, SourceDeepSeekBalance, "balance_cny", 20},
		{"moonshot", "/v1/users/me/balance", `{"data":{"available_balance":15,"currency":"CNY"}}`, SourceMoonshotBalance, "balance", 15},
		{"newapi", "/api/usage/token", `{"success":true,"data":{"total_available":2500000,"unlimited_quota":false}}`, SourceNewAPIBalance, "key_balance", 5},
		{"sub2api", "/v1/usage", `{"remaining":8.25}`, SourceSub2APIBalance, "balance", 8.25},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			service, ch, _ := quotaFixture(t, channel.ProtocolOpenAI, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == tt.path {
					_, _ = w.Write([]byte(tt.body))
					return
				}
				http.NotFound(w, r)
			})
			snapshot := service.ForceRefresh(context.Background(), ch)
			require.Equal(t, StateOK, snapshot.State, snapshot.Error)
			assert.Equal(t, tt.source, snapshot.Source)
			require.Len(t, snapshot.Items, 1)
			assert.Equal(t, tt.key, snapshot.Items[0].Key)
			assert.Equal(t, tt.remaining, *snapshot.Items[0].Remaining)
		})
	}
}

func TestNewAPIUnlimitedKeyUsesAccountQuota(t *testing.T) {
	service, ch, _ := quotaFixture(t, channel.ProtocolOpenAI, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/usage/token" {
			_, _ = w.Write([]byte(`{"success":true,"data":{"unlimited_quota":true,"total_available":-100,"user_quota":{"total_available":3000000}}}`))
			return
		}
		http.NotFound(w, r)
	})
	snapshot := service.ForceRefresh(context.Background(), ch)
	require.Equal(t, StateOK, snapshot.State, snapshot.Error)
	require.Len(t, snapshot.Items, 2)
	byKey := make(map[string]Item, len(snapshot.Items))
	for _, item := range snapshot.Items {
		byKey[item.Key] = item
	}
	assert.True(t, byKey["key_balance"].Unlimited)
	assert.Nil(t, byKey["key_balance"].Remaining)
	require.NotNil(t, byKey["account_balance"].Remaining)
	assert.Equal(t, 6.0, *byKey["account_balance"].Remaining)
}

func TestResponseHeadersFallback(t *testing.T) {
	t.Run("openai", func(t *testing.T) {
		service, ch, _ := quotaFixture(t, channel.ProtocolOpenAI, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/v1/models" {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("x-ratelimit-limit-requests", "100")
			w.Header().Set("x-ratelimit-remaining-requests", "40")
			w.Header().Set("x-ratelimit-reset-requests", "2m")
			w.Header().Set("x-ratelimit-limit-tokens", "10000")
			w.Header().Set("x-ratelimit-remaining-tokens", "2500")
			_, _ = w.Write([]byte(`{"data":[]}`))
		})
		snapshot := service.ForceRefresh(context.Background(), ch)
		require.Equal(t, StateOK, snapshot.State, snapshot.Error)
		assert.Equal(t, SourceResponseHeaders, snapshot.Source)
		require.Len(t, snapshot.Items, 2)
		assert.Equal(t, 60.0, *snapshot.Items[0].Used)
		assert.Equal(t, 7500.0, *snapshot.Items[1].Used)
		assert.NotEmpty(t, snapshot.Items[0].ResetAt)
	})
}

func TestUnsupportedProvidersDoNotProbe(t *testing.T) {
	for _, protocol := range []channel.Protocol{channel.ProtocolClaude, channel.ProtocolOpenAI} {
		t.Run(string(protocol), func(t *testing.T) {
			service, ch, calls := quotaFixture(t, protocol, func(w http.ResponseWriter, r *http.Request) {
				t.Fatal("unsupported provider must not make a quota request")
			})
			ch.BaseURL = "https://api.anthropic.com/v1"
			if protocol == channel.ProtocolOpenAI {
				ch.BaseURL = "https://api.openai.com/v1"
			}
			snapshot := service.ForceRefresh(context.Background(), ch)
			assert.Equal(t, StateUnsupported, snapshot.State)
			assert.Zero(t, calls.Load())
		})
	}
}

func TestGeminiWithoutQuotaHeadersIsUnsupported(t *testing.T) {
	service, ch, _ := quotaFixture(t, channel.ProtocolGemini, func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "sk-quota-secret", r.Header.Get("x-goog-api-key"))
		_, _ = w.Write([]byte(`{"models":[]}`))
	})
	snapshot := service.ForceRefresh(context.Background(), ch)
	assert.Equal(t, StateUnsupported, snapshot.State)
	assert.Empty(t, snapshot.Items)
}

func TestQuotaErrorsAreSanitized(t *testing.T) {
	t.Run("unauthorized", func(t *testing.T) {
		service, ch, _ := quotaFixture(t, channel.ProtocolOpenAI, func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":{"message":"sk-quota-secret"}}`))
		})
		snapshot := service.ForceRefresh(context.Background(), ch)
		assert.Equal(t, "unauthorized", snapshot.Error.Code)
		body, err := json.Marshal(snapshot)
		require.NoError(t, err)
		assert.NotContains(t, string(body), "sk-quota-secret")
	})

	t.Run("rate limited", func(t *testing.T) {
		service, ch, calls := quotaFixture(t, channel.ProtocolOpenAI, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Retry-After", "30")
			w.WriteHeader(http.StatusTooManyRequests)
		})
		snapshot := service.ForceRefresh(context.Background(), ch)
		assert.Equal(t, "rate_limited", snapshot.Error.Code)
		assert.Equal(t, 30, snapshot.Error.RetryAfterSeconds)
		assert.Equal(t, int32(1), calls.Load())
	})

	t.Run("oversized", func(t *testing.T) {
		service, ch, _ := quotaFixture(t, channel.ProtocolOpenAI, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/api/usage/token" {
				http.NotFound(w, r)
				return
			}
			_, _ = w.Write([]byte(`{"success":true,"data":{"total_available":1,"padding":"` + strings.Repeat("x", maxResponseBytes) + `"}`))
		})
		snapshot := service.ForceRefresh(context.Background(), ch)
		assert.Equal(t, StateError, snapshot.State)
		assert.Equal(t, "response_too_large", snapshot.Error.Code)
	})
}

func TestRedirectDoesNotLeakCredential(t *testing.T) {
	var leaked atomic.Bool
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		leaked.Store(true)
		_, _ = w.Write([]byte(`{"total_available":999}`))
	}))
	defer target.Close()
	service, ch, _ := quotaFixture(t, channel.ProtocolOpenAI, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/steal", http.StatusFound)
	})
	snapshot := service.ForceRefresh(context.Background(), ch)
	assert.Equal(t, StateError, snapshot.State)
	assert.Equal(t, "redirect_refused", snapshot.Error.Code)
	assert.False(t, leaked.Load())
}

func TestConfiguredProxyIsReused(t *testing.T) {
	var calls atomic.Int32
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		assert.Equal(t, "Bearer sk-quota-secret", r.Header.Get("Authorization"))
		if r.URL.Path == "/api/usage/token" {
			_, _ = w.Write([]byte(`{"success":true,"data":{"total_available":6000000}}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer proxy.Close()
	service := NewService()
	ch := &channel.Channel{ID: 1, Type: channel.ProtocolOpenAI, BaseURL: "http://upstream.invalid/v1",
		Keys: []channel.Key{{ID: 1, Secret: "sk-quota-secret", Status: channel.StatusEnabled}}, ProxyURL: proxy.URL}
	snapshot := service.ForceRefresh(context.Background(), ch)
	require.Equal(t, StateOK, snapshot.State, snapshot.Error)
	assert.Equal(t, int32(1), calls.Load(), "the configured proxy is reused")
}

func TestInvalidProxyFailsClosed(t *testing.T) {
	service := NewService()
	ch := &channel.Channel{ID: 1, Type: channel.ProtocolOpenAI, BaseURL: "http://upstream.invalid/v1", ProxyURL: "ftp://proxy.invalid"}
	snapshot := service.ForceRefresh(context.Background(), ch)
	assert.Equal(t, StateError, snapshot.State)
	assert.Equal(t, "invalid_proxy", snapshot.Error.Code)
}

func TestCacheTTLStaleAndForceRefresh(t *testing.T) {
	var nowMu sync.Mutex
	now := time.Date(2026, 11, 27, 10, 0, 0, 0, time.UTC)
	service, ch, calls := quotaFixture(t, channel.ProtocolOpenAI, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/usage/token" {
			_, _ = w.Write([]byte(`{"success":true,"data":{"total_available":5000000}}`))
			return
		}
		http.NotFound(w, r)
	})
	service.now = func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return now
	}

	first := service.ForceRefresh(context.Background(), ch)
	require.Equal(t, StateOK, first.State)
	second := service.Refresh(context.Background(), ch)
	assert.Equal(t, StateOK, second.State)
	assert.Equal(t, int32(1), calls.Load(), "the provider endpoint is fetched on the first refresh")

	nowMu.Lock()
	now = now.Add(6 * time.Minute)
	nowMu.Unlock()
	assert.True(t, service.Snapshot(ch.ID).Stale)
	service.Refresh(context.Background(), ch)
	assert.Equal(t, int32(2), calls.Load())
	assert.False(t, service.Snapshot(ch.ID).Stale)
}

func TestFailedRefreshPreservesLastSuccess(t *testing.T) {
	var fail atomic.Bool
	service, ch, _ := quotaFixture(t, channel.ProtocolOpenAI, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/usage/token" {
			if fail.Load() {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			_, _ = w.Write([]byte(`{"success":true,"data":{"total_available":5000000}}`))
			return
		}
		http.NotFound(w, r)
	})
	first := service.ForceRefresh(context.Background(), ch)
	require.Equal(t, StateOK, first.State)
	fail.Store(true)
	failed := service.ForceRefresh(context.Background(), ch)
	assert.Equal(t, StateError, failed.State)
	require.Len(t, failed.Items, 1)
	assert.Equal(t, first.CheckedAt, failed.LastSuccessAt)
	assert.Equal(t, 10.0, *failed.Items[0].Remaining)
}

func TestConcurrentRefreshCoalesces(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	var calls atomic.Int32
	service, ch, _ := quotaFixture(t, channel.ProtocolOpenAI, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		once.Do(func() { close(started) })
		<-release
		if r.URL.Path == "/api/usage/token" {
			_, _ = w.Write([]byte(`{"success":true,"data":{"total_available":5000000}}`))
			return
		}
		http.NotFound(w, r)
	})
	firstDone := make(chan Snapshot, 1)
	go func() { firstDone <- service.ForceRefresh(context.Background(), ch) }()
	<-started
	secondDone := make(chan Snapshot, 1)
	go func() { secondDone <- service.ForceRefresh(context.Background(), ch) }()
	select {
	case <-secondDone:
		t.Fatal("second refresh did not join the in-flight request")
	case <-time.After(20 * time.Millisecond):
	}
	close(release)
	assert.Equal(t, StateOK, (<-firstDone).State)
	assert.Equal(t, StateOK, (<-secondDone).State)
	assert.Equal(t, int32(1), calls.Load(), "concurrent refreshes share one provider request")
}

func TestInvalidateDiscardsInFlightResult(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	service, ch, _ := quotaFixture(t, channel.ProtocolOpenAI, func(w http.ResponseWriter, r *http.Request) {
		once.Do(func() { close(started) })
		<-release
		if r.URL.Path == "/api/usage/token" {
			_, _ = w.Write([]byte(`{"success":true,"data":{"total_available":5000000}}`))
			return
		}
		http.NotFound(w, r)
	})
	done := make(chan Snapshot, 1)
	go func() { done <- service.ForceRefresh(context.Background(), ch) }()
	<-started
	service.Invalidate(ch.ID)
	close(release)
	assert.Equal(t, StateUnknown, (<-done).State)
}

func TestRefreshContextIsolatedFromLeaderCancellation(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	var closeOnce sync.Once
	t.Cleanup(func() { closeOnce.Do(func() { close(release) }) })
	var calls atomic.Int32
	service, ch, _ := quotaFixture(t, channel.ProtocolOpenAI, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		close(started)
		<-release
		if r.URL.Path == "/api/usage/token" {
			_, _ = w.Write([]byte(`{"success":true,"data":{"total_available":5000000}}`))
			return
		}
		http.NotFound(w, r)
	})
	leaderCtx, cancelLeader := context.WithCancel(context.Background())
	defer cancelLeader()
	leaderDone := make(chan Snapshot, 1)
	go func() { leaderDone <- service.ForceRefresh(leaderCtx, ch) }()
	<-started
	followerDone := make(chan Snapshot, 1)
	go func() { followerDone <- service.ForceRefresh(context.Background(), ch) }()
	cancelLeader()
	select {
	case snapshot := <-leaderDone:
		assert.Equal(t, "timeout", snapshot.Error.Code)
	case <-time.After(time.Second):
		t.Fatal("canceled leader did not return")
	}
	select {
	case <-followerDone:
		t.Fatal("leader cancellation canceled the shared refresh")
	case <-time.After(20 * time.Millisecond):
	}
	closeOnce.Do(func() { close(release) })
	assert.Equal(t, StateOK, (<-followerDone).State)
	assert.Equal(t, int32(1), calls.Load())
}

func TestOpenAIResetRejectsDurationOverflow(t *testing.T) {
	assert.Empty(t, parseOpenAIReset("1e10", time.Now()))
}

func TestOpenRouterRejectsNonFiniteBalance(t *testing.T) {
	_, _, err := parseEndpoint(kindOpenRouter, []byte(`{"data":{"total_credits":1.7976931348623157e308,"total_usage":-1.7976931348623157e308}}`), true)
	require.Error(t, err)
	var reqErr *requestError
	require.True(t, errors.As(err, &reqErr))
	assert.Equal(t, "invalid_response", reqErr.code)
}

func TestInvalidatedRefreshDoesNotRemoveNewerCall(t *testing.T) {
	oldStarted := make(chan struct{})
	newStarted := make(chan struct{})
	thirdStarted := make(chan struct{})
	releaseOld := make(chan struct{})
	releaseNew := make(chan struct{})
	var closeOld sync.Once
	var closeNew sync.Once
	t.Cleanup(func() {
		closeOld.Do(func() { close(releaseOld) })
		closeNew.Do(func() { close(releaseNew) })
	})
	var calls atomic.Int32
	service, ch, _ := quotaFixture(t, channel.ProtocolOpenAI, func(w http.ResponseWriter, r *http.Request) {
		switch calls.Add(1) {
		case 1:
			close(oldStarted)
			<-releaseOld
		case 2:
			close(newStarted)
			<-releaseNew
		case 3:
			close(thirdStarted)
		}
		if r.URL.Path == "/api/usage/token" {
			_, _ = w.Write([]byte(`{"success":true,"data":{"total_available":5000000}}`))
			return
		}
		http.NotFound(w, r)
	})
	oldDone := make(chan Snapshot, 1)
	go func() { oldDone <- service.ForceRefresh(context.Background(), ch) }()
	<-oldStarted
	service.Invalidate(ch.ID)
	newDone := make(chan Snapshot, 1)
	go func() { newDone <- service.ForceRefresh(context.Background(), ch) }()
	<-newStarted
	closeOld.Do(func() { close(releaseOld) })
	assert.Equal(t, StateUnknown, (<-oldDone).State)

	thirdDone := make(chan Snapshot, 1)
	go func() { thirdDone <- service.ForceRefresh(context.Background(), ch) }()
	select {
	case <-thirdStarted:
		t.Fatal("invalidated refresh removed the newer in-flight call")
	case <-thirdDone:
		t.Fatal("newer in-flight refresh did not coalesce")
	case <-time.After(30 * time.Millisecond):
	}
	closeNew.Do(func() { close(releaseNew) })
	assert.Equal(t, StateOK, (<-newDone).State)
	assert.Equal(t, StateOK, (<-thirdDone).State)
	assert.Equal(t, int32(2), calls.Load())
}

func TestStrictParserRejectsMalformedResponse(t *testing.T) {
	_, _, err := parseEndpoint(kindOpenRouter, []byte(`not-json`), true)
	require.Error(t, err)
	var reqErr *requestError
	require.True(t, errors.As(err, &reqErr))
	assert.Equal(t, "invalid_response", reqErr.code)
}

func TestZeroIsNotUnknown(t *testing.T) {
	items, ok, err := parseNewAPI([]byte(`{"success":true,"data":{"total_available":0}}`))
	require.NoError(t, err)
	require.True(t, ok)
	require.Len(t, items, 1)
	require.NotNil(t, items[0].Remaining)
	assert.Equal(t, 0.0, *items[0].Remaining)
	assert.Nil(t, items[0].Used)
}

func TestCustomQuotaQuery(t *testing.T) {
	service, ch, calls := quotaFixture(t, channel.ProtocolClaude, func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPost, r.Method)
		assert.Equal(t, "/billing", r.URL.Path)
		assert.Equal(t, "acme", r.URL.Query().Get("tenant"))
		assert.Equal(t, "acme", r.Header.Get("X-Tenant"))
		assert.Equal(t, "custom-quota-secret", r.Header.Get("X-API-Key"))
		assert.Equal(t, "application/json", r.Header.Get("Content-Type"))
		var body map[string]string
		if err := json.NewDecoder(r.Body).Decode(&body); !assert.NoError(t, err) {
			return
		}
		assert.Equal(t, "month", body["period"])
		_, _ = w.Write([]byte(`{"account":{"limit":1000,"used":250,"remaining":"750","reset_at":"2026-12-01T00:00:00Z"},"key":{"unlimited":true}}`))
	})
	upstreamURL := strings.TrimSuffix(ch.BaseURL, "/v1")
	ch.BaseURL = "https://api.anthropic.com/v1"
	ch.QuotaKey = "custom-quota-secret"
	ch.QuotaConfig = channel.QuotaConfig{
		Enabled: true, URL: upstreamURL + "/billing?tenant=acme",
		Method: channel.QuotaMethodPost, AuthSource: channel.QuotaAuthCustomKey,
		AuthHeader: "X-API-Key", Headers: map[string]string{"X-Tenant": "acme"},
		Body: `{"period":"month"}`,
		Items: []channel.QuotaConfigItem{
			{Key: "account", Label: "账户余额", Unit: "USD", LimitPath: "/account/limit", UsedPath: "/account/used", RemainingPath: "/account/remaining", ResetPath: "/account/reset_at"},
			{Key: "key", Label: "密钥额度", Unit: "USD", UnlimitedPath: "/key/unlimited"},
		},
	}

	snapshot := service.ForceRefresh(context.Background(), ch)
	require.Equal(t, StateOK, snapshot.State, snapshot.Error)
	assert.Equal(t, SourceCustom, snapshot.Source)
	assert.Equal(t, int32(1), calls.Load())
	require.Len(t, snapshot.Items, 2)
	assert.Equal(t, "account", snapshot.Items[0].Key)
	assert.Equal(t, 1000.0, *snapshot.Items[0].Limit)
	assert.Equal(t, 250.0, *snapshot.Items[0].Used)
	assert.Equal(t, 750.0, *snapshot.Items[0].Remaining)
	assert.Equal(t, "2026-12-01T00:00:00Z", snapshot.Items[0].ResetAt)
	assert.True(t, snapshot.Items[1].Unlimited)
}

func TestCustomQuotaQueryUsesChannelKey(t *testing.T) {
	service, ch, _ := quotaFixture(t, channel.ProtocolOpenAI, func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodGet, r.Method)
		assert.Equal(t, "Token sk-quota-secret", r.Header.Get("Authorization"))
		assert.Equal(t, "tenant-1", r.Header.Get("X-Tenant"))
		_, _ = w.Write([]byte(`{"balance":0}`))
	})
	upstreamURL := strings.TrimSuffix(ch.BaseURL, "/v1")
	ch.BaseURL = "https://api.openai.com/v1"
	ch.QuotaConfig = channel.QuotaConfig{
		Enabled: true, URL: upstreamURL + "/quota", Method: channel.QuotaMethodGet,
		AuthSource: channel.QuotaAuthChannelKey, AuthHeader: "Authorization", AuthPrefix: "Token ",
		Headers: map[string]string{"X-Tenant": "tenant-1"},
		Items:   []channel.QuotaConfigItem{{Key: "balance", Label: "余额", Unit: "USD", RemainingPath: "/balance"}},
	}

	snapshot := service.ForceRefresh(context.Background(), ch)
	require.Equal(t, StateOK, snapshot.State, snapshot.Error)
	require.Len(t, snapshot.Items, 1)
	assert.Equal(t, 0.0, *snapshot.Items[0].Remaining)
}

func TestCustomQuotaQueryFailuresAreSanitized(t *testing.T) {
	t.Run("unauthorized", func(t *testing.T) {
		service, ch, _ := quotaFixture(t, channel.ProtocolOpenAI, func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"custom-quota-secret"}`))
		})
		ch.QuotaKey = "custom-quota-secret"
		ch.QuotaConfig = channel.QuotaConfig{Enabled: true, URL: ch.BaseURL + "/quota", AuthSource: channel.QuotaAuthCustomKey, AuthHeader: "X-Key", Items: []channel.QuotaConfigItem{{Key: "balance", Label: "余额", Unit: "USD", RemainingPath: "/balance"}}}
		snapshot := service.ForceRefresh(context.Background(), ch)
		assert.Equal(t, "unauthorized", snapshot.Error.Code)
		body, err := json.Marshal(snapshot)
		require.NoError(t, err)
		assert.NotContains(t, string(body), "custom-quota-secret")
	})

	t.Run("missing field", func(t *testing.T) {
		service, ch, _ := quotaFixture(t, channel.ProtocolOpenAI, func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`{"other":1}`))
		})
		ch.QuotaConfig = channel.QuotaConfig{Enabled: true, URL: ch.BaseURL + "/quota", Items: []channel.QuotaConfigItem{{Key: "balance", Label: "余额", Unit: "USD", RemainingPath: "/balance"}}}
		snapshot := service.ForceRefresh(context.Background(), ch)
		assert.Equal(t, "invalid_response", snapshot.Error.Code)
	})

	t.Run("invalid config does not probe", func(t *testing.T) {
		service, ch, calls := quotaFixture(t, channel.ProtocolOpenAI, func(w http.ResponseWriter, r *http.Request) {
			t.Fatal("invalid custom config must not probe upstream")
		})
		ch.QuotaConfig = channel.QuotaConfig{Enabled: true, URL: "ftp://example.com/quota", Items: []channel.QuotaConfigItem{{Key: "balance", Label: "余额", Unit: "USD", RemainingPath: "/balance"}}}
		snapshot := service.ForceRefresh(context.Background(), ch)
		assert.Equal(t, "invalid_config", snapshot.Error.Code)
		assert.Zero(t, calls.Load())
	})
}

func TestCustomQuotaJSONPointerAndDivisor(t *testing.T) {
	document := map[string]any{
		"data": []any{map[string]any{"remaining": json.Number("2500000")}},
		"a/b":  map[string]any{"used": json.Number("500000")},
	}
	items, err := parseCustomItems(document, []channel.QuotaConfigItem{
		{Key: "balance", Label: "余额", Unit: "USD", RemainingPath: "/data/0/remaining", Divisor: 500000},
		{Key: "usage", Label: "已用", Unit: "USD", UsedPath: "/a~1b/used", Divisor: 100000},
	}, time.Now())
	require.NoError(t, err)
	require.Len(t, items, 2)
	assert.Equal(t, 5.0, *items[0].Remaining)
	assert.Equal(t, 5.0, *items[1].Used)
}

func TestForceRefreshDoesNotJoinFailedOrdinaryRefresh(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int32
	service, ch, _ := quotaFixture(t, channel.ProtocolOpenAI, func(w http.ResponseWriter, r *http.Request) {
		call := calls.Add(1)
		if call == 1 {
			close(started)
			<-release
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		_, _ = w.Write([]byte(`{"balance":10}`))
	})
	ch.QuotaConfig = channel.QuotaConfig{
		Enabled: true, URL: ch.BaseURL + "/quota", Method: channel.QuotaMethodGet,
		Items: []channel.QuotaConfigItem{{Key: "balance", Label: "余额", Unit: "USD", RemainingPath: "/balance"}},
	}

	ordinaryDone := make(chan Snapshot, 1)
	go func() { ordinaryDone <- service.Refresh(context.Background(), ch) }()
	<-started
	forceDone := make(chan Snapshot, 1)
	forceCtx := &doneObservedContext{Context: context.Background(), observed: make(chan struct{})}
	go func() { forceDone <- service.ForceRefresh(forceCtx, ch) }()
	select {
	case <-forceCtx.observed:
	case <-time.After(time.Second):
		t.Fatal("force refresh did not join the ordinary in-flight refresh")
	}
	close(release)

	assert.Equal(t, StateError, (<-ordinaryDone).State)
	forced := <-forceDone
	require.Equal(t, StateOK, forced.State, forced.Error)
	assert.Equal(t, int32(2), calls.Load())
}

func TestUnsupportedRefreshPreservesLastSuccess(t *testing.T) {
	var calls atomic.Int32
	service, ch, _ := quotaFixture(t, channel.ProtocolOpenAI, func(w http.ResponseWriter, r *http.Request) {
		call := calls.Add(1)
		if call == 1 {
			_, _ = w.Write([]byte(`{"remaining":1}`))
			return
		}
		if call == 2 {
			_, _ = w.Write([]byte(`{}`))
			return
		}
		w.WriteHeader(http.StatusInternalServerError)
	})
	ch.QuotaConfig = channel.QuotaConfig{
		Enabled: true, Mode: channel.QuotaModeScript,
		Script: `({request:{url:"{{baseUrl}}/quota"},extractor:function(response){if (response.status === 200 && Object.keys(response.body).length === 0) return {isValid:false}; if (response.status >= 500) throw new Error("upstream"); return {isValid:true,remaining:response.body.remaining};}})`,
	}

	first := service.ForceRefresh(context.Background(), ch)
	require.Equal(t, StateOK, first.State, first.Error)
	unsupported := service.ForceRefresh(context.Background(), ch)
	assert.Equal(t, StateUnsupported, unsupported.State)
	failed := service.ForceRefresh(context.Background(), ch)
	assert.Equal(t, StateError, failed.State)
	require.Len(t, failed.Items, 1)
	assert.Equal(t, first.CheckedAt, failed.LastSuccessAt)
	assert.Equal(t, 1.0, *failed.Items[0].Remaining)
}

func TestCustomQuotaRejectsBooleanNumericValue(t *testing.T) {
	_, err := parseCustomItems(
		map[string]any{"remaining": true},
		[]channel.QuotaConfigItem{{Key: "balance", Label: "余额", Unit: "USD", RemainingPath: "/remaining"}},
		time.Now(),
	)
	require.Error(t, err)
}

func TestCustomQuotaRejectsNonFiniteConvertedValue(t *testing.T) {
	_, err := parseCustomItems(
		map[string]any{"balance": json.Number("1e308")},
		[]channel.QuotaConfigItem{{
			Key: "balance", Label: "余额", Unit: "USD", RemainingPath: "/balance", Divisor: 1e-300,
		}},
		time.Now(),
	)
	require.Error(t, err)
}
