package channelquota

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fishpond-studio/Weirgate/internal/channel"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestQuotaScriptQuery(t *testing.T) {
	service, ch, calls := quotaFixture(t, channel.ProtocolClaude, func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPost, r.Method)
		assert.Equal(t, "/v1/quota", r.URL.Path)
		assert.Equal(t, "Bearer sk-quota-secret", r.Header.Get("Authorization"))
		var body map[string]string
		require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		assert.Equal(t, "month", body["period"])
		_, _ = w.Write([]byte(`{"data":{"total":100,"used":25,"remaining":75,"reset_at":"2026-12-01T00:00:00Z"}}`))
	})
	ch.QuotaConfig = channel.QuotaConfig{
		Enabled: true, Mode: channel.QuotaModeScript, AuthSource: channel.QuotaAuthChannelKey,
		Script: `({
			request: {
				url: "{{baseUrl}}/quota", method: "POST",
				headers: {Authorization: "Bearer {{apiKey}}"},
				body: {period: "month"}
			},
			extractor: function(response) {
				if (typeof fetch !== "undefined" || typeof require !== "undefined") throw new Error("host API exposed");
				return {
					isValid: true, planName: "专业版", total: response.body.data.total,
					used: response.body.data.used, remaining: response.body.data.remaining,
					unit: "USD", window: "month", reset_at: response.body.data.reset_at, extra: "测试额度"
				};
			}
		})`,
		TimeoutSeconds: 10, RefreshIntervalMinutes: 5,
	}

	snapshot := service.ForceRefresh(context.Background(), ch)
	require.Equal(t, StateOK, snapshot.State, snapshot.Error)
	assert.Equal(t, SourceCustom, snapshot.Source)
	assert.Equal(t, int32(1), calls.Load())
	require.Len(t, snapshot.Items, 1)
	item := snapshot.Items[0]
	assert.Equal(t, "专业版", item.Label)
	assert.Equal(t, "专业版", item.PlanName)
	assert.Equal(t, 100.0, *item.Limit)
	assert.Equal(t, 25.0, *item.Used)
	assert.Equal(t, 75.0, *item.Remaining)
	assert.Equal(t, "2026-12-01T00:00:00Z", item.ResetAt)
	assert.Equal(t, "测试额度", item.Extra)
}

func TestQuotaScriptReturnsMultipleWindows(t *testing.T) {
	service, ch, _ := quotaFixture(t, channel.ProtocolOpenAI, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"remaining":60}`))
	})
	ch.QuotaConfig = channel.QuotaConfig{
		Enabled: true, Mode: channel.QuotaModeScript,
		Script: `({request:{url:"{{baseUrl}}/quota"},extractor:function(response){return [
			{isValid:true,label:"5 小时窗口",total:100,used:40,remaining:60,unit:"%",window:"hour",reset_at:1800000000},
			{isValid:true,label:"每周窗口",total:100,used:10,remaining:90,unit:"%",window:"week"}
		];}})`,
	}
	snapshot := service.ForceRefresh(context.Background(), ch)
	require.Equal(t, StateOK, snapshot.State, snapshot.Error)
	require.Len(t, snapshot.Items, 2)
	assert.Equal(t, "quota_1", snapshot.Items[0].Key)
	assert.Equal(t, "5 小时窗口", snapshot.Items[0].Label)
	assert.Equal(t, "2027-01-15T08:00:00Z", snapshot.Items[0].ResetAt)
	assert.Equal(t, "quota_2", snapshot.Items[1].Key)
	assert.Equal(t, "week", snapshot.Items[1].Window)
}

func TestQuotaScriptRejectsInvalidResultArrays(t *testing.T) {
	for _, expression := range []string{
		`[]`,
		`[{isValid:true,remaining:1},{isValid:true}]`,
		`[{isValid:false},{isValid:true,remaining:1}]`,
	} {
		t.Run(expression, func(t *testing.T) {
			service, ch, _ := quotaFixture(t, channel.ProtocolOpenAI, func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write([]byte(`{}`))
			})
			ch.QuotaConfig = channel.QuotaConfig{
				Enabled: true, Mode: channel.QuotaModeScript,
				Script: `({request:{url:"{{baseUrl}}/quota"},extractor:function(){return ` + expression + `;}})`,
			}
			snapshot := service.ForceRefresh(context.Background(), ch)
			if expression == `[{isValid:false},{isValid:true,remaining:1}]` {
				assert.Equal(t, StateUnsupported, snapshot.State)
			} else {
				assert.Equal(t, "invalid_response", snapshot.Error.Code)
			}
		})
	}
}

func TestQuotaScriptUsesIndependentCredential(t *testing.T) {
	service, ch, _ := quotaFixture(t, channel.ProtocolOpenAI, func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "custom-quota-secret", r.Header.Get("X-Quota-Key"))
		_, _ = w.Write([]byte(`{"remaining":8}`))
	})
	ch.QuotaKey = "custom-quota-secret"
	ch.QuotaConfig = channel.QuotaConfig{
		Enabled: true, Mode: channel.QuotaModeScript, AuthSource: channel.QuotaAuthCustomKey,
		Script: `({request:{url:"{{baseUrl}}/quota",headers:{"X-Quota-Key":"{{quotaKey}}"}},extractor:function(response){return {isValid:true,remaining:response.body.remaining,unit:"USD"};}})`,
	}
	snapshot := service.ForceRefresh(context.Background(), ch)
	require.Equal(t, StateOK, snapshot.State, snapshot.Error)
	require.Len(t, snapshot.Items, 1)
	assert.Equal(t, 8.0, *snapshot.Items[0].Remaining)
}

func TestQuotaScriptEscapesCredentialSubstitution(t *testing.T) {
	service, ch, _ := quotaFixture(t, channel.ProtocolOpenAI, func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, `key"with\slash`, r.Header.Get("X-Key"))
		_, _ = w.Write([]byte(`{"balance":0}`))
	})
	ch.Keys = []channel.Key{{ID: 1, Secret: `key"with\slash`, Status: channel.StatusEnabled}}
	ch.QuotaConfig = channel.QuotaConfig{
		Enabled: true, Mode: channel.QuotaModeScript, AuthSource: channel.QuotaAuthChannelKey,
		Script: `({request:{url:"{{baseUrl}}/quota",headers:{"X-Key":"{{apiKey}}"}},extractor:function(response){return {isValid:true,remaining:response.body.balance,unit:"USD"};}})`,
	}
	snapshot := service.ForceRefresh(context.Background(), ch)
	require.Equal(t, StateOK, snapshot.State, snapshot.Error)
	require.Len(t, snapshot.Items, 1)
	require.NotNil(t, snapshot.Items[0].Remaining)
	assert.Zero(t, *snapshot.Items[0].Remaining)
}

func TestQuotaScriptRejectsUnsafeRequest(t *testing.T) {
	tests := []struct {
		name   string
		script string
	}{
		{"forbidden header", `({request:{url:"{{baseUrl}}/quota",headers:{Cookie:"secret"}},extractor:function(){}})`},
		{"invalid URL", `({request:{url:"file:///etc/passwd"},extractor:function(){}})`},
		{"invalid method", `({request:{url:"{{baseUrl}}/quota",method:"DELETE"},extractor:function(){}})`},
		{"missing extractor", `({request:{url:"{{baseUrl}}/quota"}})`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			service, ch, calls := quotaFixture(t, channel.ProtocolOpenAI, func(w http.ResponseWriter, r *http.Request) {
				t.Fatal("invalid script request must not reach upstream")
			})
			ch.QuotaConfig = channel.QuotaConfig{Enabled: true, Mode: channel.QuotaModeScript, Script: tt.script}
			snapshot := service.ForceRefresh(context.Background(), ch)
			assert.Equal(t, "invalid_config", snapshot.Error.Code)
			assert.Zero(t, calls.Load())
		})
	}
}

func TestQuotaScriptThrowingGettersAreContained(t *testing.T) {
	tests := []struct {
		name      string
		script    string
		wantCode  string
		wantCalls int32
	}{
		{
			name:     "request getter",
			script:   `({get request(){throw new Error("request getter")},extractor:function(){return {isValid:true}}})`,
			wantCode: "script_error",
		},
		{
			name:     "request proxy",
			script:   `({request:new Proxy({}, {get:function(){throw new Error("request proxy")}}),extractor:function(){return {isValid:true}}})`,
			wantCode: "invalid_config",
		},
		{
			name:     "request getter recursion",
			script:   `({get request(){function recurse(){return recurse();} return recurse();},extractor:function(){return {isValid:true}}})`,
			wantCode: "script_error",
		},
		{
			name:     "request getter timeout",
			script:   `({get request(){while (true) {}},extractor:function(){return {isValid:true}}})`,
			wantCode: "script_timeout",
		},
		{
			name:     "extractor getter",
			script:   `({request:{url:"{{baseUrl}}/quota"},get extractor(){throw new Error("extractor getter")}})`,
			wantCode: "script_error",
		},
		{
			name:      "result getter",
			script:    `({request:{url:"{{baseUrl}}/quota"},extractor:function(){return {get isValid(){throw new Error("result getter")}}}})`,
			wantCode:  "script_error",
			wantCalls: 1,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			service, ch, calls := quotaFixture(t, channel.ProtocolOpenAI, func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write([]byte(`{}`))
			})
			ch.QuotaConfig = channel.QuotaConfig{Enabled: true, Mode: channel.QuotaModeScript, Script: tt.script}
			snapshot := service.ForceRefresh(context.Background(), ch)
			assert.Equal(t, tt.wantCode, snapshot.Error.Code)
			assert.Equal(t, tt.wantCalls, calls.Load())
		})
	}
}

func TestQuotaScriptRejectsRecursiveOverflow(t *testing.T) {
	service, ch, calls := quotaFixture(t, channel.ProtocolOpenAI, func(w http.ResponseWriter, r *http.Request) {
		t.Fatal("recursive script must not reach upstream")
	})
	ch.QuotaConfig = channel.QuotaConfig{
		Enabled: true, Mode: channel.QuotaModeScript,
		Script: `(() => { function recurse(){ return recurse(); } return recurse(); })()`,
	}
	snapshot := service.ForceRefresh(context.Background(), ch)
	assert.Equal(t, "script_error", snapshot.Error.Code)
	assert.Zero(t, calls.Load())
}

func TestCompatibleQuotaTemplatesUseUpstreamRoot(t *testing.T) {
	source, err := os.ReadFile("../../web/src/lib/quotaScript.ts")
	require.NoError(t, err)
	tests := []struct {
		id   string
		path string
		body string
	}{
		{"newapi", "/api/usage/token", `{"success":true,"data":{"total_available":500000}}`},
		{"sub2api", "/v1/usage", `{"remaining":1}`},
	}
	for _, tt := range tests {
		t.Run(tt.id, func(t *testing.T) {
			script := extractTemplateScript(t, string(source), tt.id)
			service, ch, calls := quotaFixture(t, channel.ProtocolOpenAI, func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, tt.path, r.URL.Path)
				_, _ = w.Write([]byte(tt.body))
			})
			ch.BaseURL = strings.ToUpper(ch.BaseURL)
			ch.QuotaConfig = channel.QuotaConfig{
				Enabled: true, Mode: channel.QuotaModeScript, AuthSource: channel.QuotaAuthChannelKey, Script: script,
			}
			snapshot := service.ForceRefresh(context.Background(), ch)
			require.Equal(t, StateOK, snapshot.State, snapshot.Error)
			assert.Equal(t, int32(1), calls.Load())
		})
	}
}

func extractTemplateScript(t *testing.T, source, id string) string {
	t.Helper()
	idMarker := `id: "` + id + `"`
	start := strings.Index(source, idMarker)
	require.GreaterOrEqual(t, start, 0, "template %s must exist", id)

	scriptMarker := "script: `"
	scriptStart := strings.Index(source[start:], scriptMarker)
	require.GreaterOrEqual(t, scriptStart, 0, "template %s must contain a script", id)
	scriptStart += start + len(scriptMarker)

	scriptEnd := strings.Index(source[scriptStart:], "`")
	require.GreaterOrEqual(t, scriptEnd, 0, "template %s script must terminate", id)
	return source[scriptStart : scriptStart+scriptEnd]
}

func TestQuotaScriptErrorsAreSanitized(t *testing.T) {
	service, ch, _ := quotaFixture(t, channel.ProtocolOpenAI, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":"sk-quota-secret"}`))
	})
	ch.QuotaConfig = channel.QuotaConfig{
		Enabled: true, Mode: channel.QuotaModeScript, AuthSource: channel.QuotaAuthChannelKey,
		Script: `({request:{url:"{{baseUrl}}/quota",headers:{Authorization:"Bearer {{apiKey}}"}},extractor:function(){throw new Error("sk-quota-secret");}})`,
	}
	snapshot := service.ForceRefresh(context.Background(), ch)
	assert.Equal(t, "unauthorized", snapshot.Error.Code)
	body, err := json.Marshal(snapshot)
	require.NoError(t, err)
	assert.NotContains(t, string(body), "sk-quota-secret")
}

func TestQuotaScriptRejectsRedirect(t *testing.T) {
	var leaked atomic.Bool
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		leaked.Store(true)
		_, _ = w.Write([]byte(`{"remaining":1}`))
	}))
	defer target.Close()
	service, ch, _ := quotaFixture(t, channel.ProtocolOpenAI, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusFound)
	})
	ch.QuotaConfig = channel.QuotaConfig{
		Enabled: true, Mode: channel.QuotaModeScript, AuthSource: channel.QuotaAuthChannelKey,
		Script: `({request:{url:"{{baseUrl}}/quota",headers:{Authorization:"Bearer {{apiKey}}"}},extractor:function(response){return {isValid:true,remaining:1};}})`,
	}
	snapshot := service.ForceRefresh(context.Background(), ch)
	assert.Equal(t, "redirect_refused", snapshot.Error.Code)
	assert.False(t, leaked.Load())
}

func TestQuotaScriptExecutionTimeout(t *testing.T) {
	service, ch, calls := quotaFixture(t, channel.ProtocolOpenAI, func(w http.ResponseWriter, r *http.Request) {
		t.Fatal("script must time out before making a request")
	})
	ch.QuotaConfig = channel.QuotaConfig{
		Enabled: true, Mode: channel.QuotaModeScript,
		Script: `(() => { while (true) {} })()`,
	}
	started := time.Now()
	snapshot := service.ForceRefresh(context.Background(), ch)
	assert.Equal(t, "script_timeout", snapshot.Error.Code)
	assert.Less(t, time.Since(started), 7*time.Second)
	assert.Zero(t, calls.Load())
}

func TestQuotaScriptHTTPTimeoutUsesConfiguration(t *testing.T) {
	service, ch, _ := quotaFixture(t, channel.ProtocolOpenAI, func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(1500 * time.Millisecond)
		_, _ = w.Write([]byte(`{"remaining":1}`))
	})
	ch.QuotaConfig = channel.QuotaConfig{
		Enabled: true, Mode: channel.QuotaModeScript, TimeoutSeconds: 1,
		Script: `({request:{url:"{{baseUrl}}/quota"},extractor:function(response){return {isValid:true,remaining:response.body.remaining};}})`,
	}
	started := time.Now()
	snapshot := service.ForceRefresh(context.Background(), ch)
	assert.Equal(t, "timeout", snapshot.Error.Code)
	assert.Less(t, time.Since(started), 2*time.Second)
}

func TestQuotaScriptHTTPCallIsNotLimitedByScriptTimer(t *testing.T) {
	service, ch, _ := quotaFixture(t, channel.ProtocolOpenAI, func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(5500 * time.Millisecond)
		_, _ = w.Write([]byte(`{"remaining":1}`))
	})
	ch.QuotaConfig = channel.QuotaConfig{
		Enabled: true, Mode: channel.QuotaModeScript, TimeoutSeconds: 7,
		Script: `({request:{url:"{{baseUrl}}/quota"},extractor:function(response){return {isValid:true,remaining:response.body.remaining};}})`,
	}
	started := time.Now()
	snapshot := service.ForceRefresh(context.Background(), ch)
	require.Equal(t, StateOK, snapshot.State, snapshot.Error)
	assert.Greater(t, time.Since(started), 5*time.Second)
}

func TestQuotaScriptInvalidResult(t *testing.T) {
	service, ch, _ := quotaFixture(t, channel.ProtocolOpenAI, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"balance":1}`))
	})
	ch.QuotaConfig = channel.QuotaConfig{
		Enabled: true, Mode: channel.QuotaModeScript,
		Script: `({request:{url:"{{baseUrl}}/quota"},extractor:function(){return {isValid:true,remaining:Infinity};}})`,
	}
	snapshot := service.ForceRefresh(context.Background(), ch)
	assert.Equal(t, "invalid_response", snapshot.Error.Code)
}

func TestQuotaScriptInvalidResponseJSON(t *testing.T) {
	service, ch, _ := quotaFixture(t, channel.ProtocolOpenAI, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("not-json"))
	})
	ch.QuotaConfig = channel.QuotaConfig{
		Enabled: true, Mode: channel.QuotaModeScript,
		Script: `({request:{url:"{{baseUrl}}/quota"},extractor:function(response){return {isValid:true,remaining:1};}})`,
	}
	snapshot := service.ForceRefresh(context.Background(), ch)
	assert.Equal(t, "invalid_response", snapshot.Error.Code)
}

func TestQuotaScriptProbeDoesNotCache(t *testing.T) {
	service, ch, calls := quotaFixture(t, channel.ProtocolOpenAI, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"remaining":1}`))
	})
	ch.QuotaConfig = channel.QuotaConfig{
		Enabled: true, Mode: channel.QuotaModeScript,
		Script: `({request:{url:"{{baseUrl}}/quota"},extractor:function(response){return {isValid:true,remaining:response.body.remaining};}})`,
	}
	first := service.Probe(context.Background(), ch)
	second := service.Probe(context.Background(), ch)
	require.Equal(t, StateOK, first.State)
	require.Equal(t, StateOK, second.State)
	assert.Equal(t, int32(2), calls.Load())
	assert.Equal(t, StateUnknown, service.Snapshot(ch.ID).State)
}

func TestQuotaScriptUnsupportedResult(t *testing.T) {
	service, ch, _ := quotaFixture(t, channel.ProtocolOpenAI, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{}`))
	})
	ch.QuotaConfig = channel.QuotaConfig{
		Enabled: true, Mode: channel.QuotaModeScript,
		Script: `({request:{url:"{{baseUrl}}/quota"},extractor:function(){return {isValid:false};}})`,
	}
	snapshot := service.ForceRefresh(context.Background(), ch)
	assert.Equal(t, StateUnsupported, snapshot.State)
}
