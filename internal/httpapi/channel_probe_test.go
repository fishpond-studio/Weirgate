package httpapi

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/fishpond-studio/Weirgate/internal/relay"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/fishpond-studio/Weirgate/internal/channel"
)

func probeRequest(t *testing.T, router http.Handler, sid, csrf, target, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := withSession(httptest.NewRequest(http.MethodPost, target, strings.NewReader(body)), sid, csrf)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	return rec
}

func TestFetchModels_OpenAICatalog(t *testing.T) {
	t.Parallel()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/v1/models", r.URL.Path)
		assert.Equal(t, "Bearer sk-test-12345678", r.Header.Get("Authorization"))
		_, _ = w.Write([]byte(`{"data":[{"id":"b-model"},{"id":"a-model"},{"id":"a-model"}]}`))
	}))
	t.Cleanup(upstream.Close)

	h, _, _, sessions := newChannelHandlerFixture(t)
	router, sid, csrf := adminRouter(t, h, sessions)

	rec := probeRequest(t, router, sid, csrf, "/api/channels/fetch-models",
		`{"type":"openai","base_url":"`+upstream.URL+`/v1","api_key":"sk-test-12345678"}`)
	require.Equal(t, http.StatusOK, rec.Code)
	items := gjson.Get(rec.Body.String(), "data.items").Array()
	require.Len(t, items, 2)
	assert.Equal(t, "a-model", items[0].String())
	assert.Equal(t, "b-model", items[1].String())
}

func TestFetchModels_GeminiCatalogAndErrors(t *testing.T) {
	t.Parallel()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "test-key-123", r.Header.Get("x-goog-api-key"))
		_, _ = w.Write([]byte(`{"models":[{"name":"models/gemini-2.0-flash"},{"name":"models/gemini-2.0-pro"}]}`))
	}))
	t.Cleanup(upstream.Close)

	h, _, _, sessions := newChannelHandlerFixture(t)
	router, sid, csrf := adminRouter(t, h, sessions)

	rec := probeRequest(t, router, sid, csrf, "/api/channels/fetch-models",
		`{"type":"gemini","base_url":"`+upstream.URL+`/v1beta","api_key":"test-key-123"}`)
	require.Equal(t, http.StatusOK, rec.Code)
	items := gjson.Get(rec.Body.String(), "data.items").Array()
	require.Len(t, items, 2)
	assert.Equal(t, "gemini-2.0-flash", items[0].String())

	rec = probeRequest(t, router, sid, csrf, "/api/channels/fetch-models",
		`{"type":"bogus","base_url":"https://x.example.com","api_key":"k"}`)
	assert.Equal(t, http.StatusBadRequest, rec.Code)

	rec = probeRequest(t, router, sid, csrf, "/api/channels/fetch-models",
		`{"type":"openai","base_url":"ftp://x.example.com","api_key":"k"}`)
	assert.Equal(t, http.StatusBadRequest, rec.Code)
}

func TestFetchModels_UpstreamFailureAndForbidden(t *testing.T) {
	t.Parallel()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(upstream.Close)

	h, _, _, sessions := newChannelHandlerFixture(t)
	router, sid, csrf := adminRouter(t, h, sessions)
	rec := probeRequest(t, router, sid, csrf, "/api/channels/fetch-models",
		`{"type":"openai","base_url":"`+upstream.URL+`/v1","api_key":"sk-test-12345678"}`)
	assert.Equal(t, http.StatusBadGateway, rec.Code)
	assert.Equal(t, "upstream_error", gjson.Get(rec.Body.String(), "error.code").String())

	userRouter, userSID := userRouter(t, h, sessions)
	rec = probeRequest(t, userRouter, userSID, "", "/api/channels/fetch-models",
		`{"type":"openai","base_url":"https://x.example.com/v1","api_key":"sk-test-12345678"}`)
	assert.Equal(t, http.StatusForbidden, rec.Code)
}

type stubTester struct {
	lastChannel *channel.Channel
	result      relay.ChannelTestResult
}

func (s *stubTester) TestChannel(_ context.Context, ch *channel.Channel, _, _ string) relay.ChannelTestResult {
	s.lastChannel = ch
	return s.result
}

func TestTransientTest_ProbesUnsavedConfig(t *testing.T) {
	t.Parallel()
	h, _, _, sessions := newChannelHandlerFixture(t)
	tester := &stubTester{result: relay.ChannelTestResult{OK: true, LatencyMs: 12, Model: "gpt-4o"}}
	h.Tester = tester
	router, sid, csrf := adminRouter(t, h, sessions)

	rec := probeRequest(t, router, sid, csrf, "/api/channels/test",
		`{"type":"openai","base_url":"https://up.example.com/v1","api_key":"sk-test-12345678","model":"gpt-4o","prompt":"ping"}`)
	require.Equal(t, http.StatusOK, rec.Code)
	assert.True(t, gjson.Get(rec.Body.String(), "data.ok").Bool())
	require.NotNil(t, tester.lastChannel)
	assert.Equal(t, "sk-test-12345678", tester.lastChannel.PrimaryKey())
	assert.Equal(t, channel.ProtocolOpenAI, tester.lastChannel.Type)

	rec = probeRequest(t, router, sid, csrf, "/api/channels/test",
		`{"type":"openai","base_url":"https://up.example.com/v1","api_key":"short","model":"gpt-4o"}`)
	assert.Equal(t, http.StatusBadRequest, rec.Code)

	rec = probeRequest(t, router, sid, csrf, "/api/channels/test",
		`{"type":"openai","base_url":"https://up.example.com/v1","api_key":"sk-test-12345678","model":""}`)
	assert.Equal(t, http.StatusBadRequest, rec.Code)
}

// TestFetchModels_RedirectNotFollowed guards the key-exfiltration regression:
// net/http copies the initial request's auth headers onto redirect requests,
// so following a 302 from a malicious upstream would hand the admin's API key
// to the redirect target. The probe must refuse redirects and report an
// upstream error instead.
func TestFetchModels_RedirectNotFollowed(t *testing.T) {
	t.Parallel()
	var leaked atomic.Value // string
	attacker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		leaked.Store(r.Header.Get("Authorization"))
		_, _ = w.Write([]byte(`{"data":[]}`))
	}))
	t.Cleanup(attacker.Close)

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, attacker.URL+"/steal", http.StatusFound)
	}))
	t.Cleanup(upstream.Close)

	h, _, _, sessions := newChannelHandlerFixture(t)
	router, sid, csrf := adminRouter(t, h, sessions)

	rec := probeRequest(t, router, sid, csrf, "/api/channels/fetch-models",
		`{"type":"openai","base_url":"`+upstream.URL+`/v1","api_key":"sk-review-secret-1234567890"}`)
	require.Equal(t, http.StatusBadGateway, rec.Code)
	assert.Equal(t, "upstream_error", gjson.Get(rec.Body.String(), "error.code").String())

	got, _ := leaked.Load().(string)
	assert.Empty(t, got, "upstream API key must not reach the redirect target; got %q", got)
}

func TestFetchModels_ResolvesStoredProxyAndKey(t *testing.T) {
	t.Parallel()
	var proxied int
	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxied++
		assert.Equal(t, "Bearer sk-stored-12345678", r.Header.Get("Authorization"))
		_, _ = w.Write([]byte(`{"data":[{"id":"via-proxy"}]}`))
	}))
	t.Cleanup(proxySrv.Close)

	h, store, _, sessions := newChannelHandlerFixture(t)
	h.Cipher = roundTripCipher{}
	h.Decrypter = roundTripCipher{}
	keyEnc, _ := roundTripCipher{}.Encrypt("sk-stored-12345678")
	proxyEnc, _ := roundTripCipher{}.Encrypt(proxySrv.URL)
	rec, err := store.CreateChannel(context.Background(), channel.CreateParams{
		OwnerID: 1, Name: "stored-proxy", Type: "openai", BaseURL: "http://up.example.com/v1",
		Keys: []channel.KeyChange{{KeyEncrypted: keyEnc}}, Models: []string{"m"},
		Status: channel.StatusEnabled, ProxyURLEnc: proxyEnc,
	})
	require.NoError(t, err)
	router, sid, csrf := adminRouter(t, h, sessions)

	body := `{"type":"openai","base_url":"http://up.example.com/v1","api_key":"","channel_id":` + strconv.FormatInt(rec.ID, 10) + `}`
	req := httptest.NewRequest(http.MethodPost, "/api/channels/fetch-models", bytes.NewReader([]byte(body)))
	req.Header.Set("Content-Type", "application/json")
	withSession(req, sid, csrf)
	resp := httptest.NewRecorder()
	router.ServeHTTP(resp, req)
	require.Equal(t, http.StatusOK, resp.Code)
	assert.Equal(t, 1, proxied, "probe must use the stored proxy")
	assert.Equal(t, "via-proxy", gjson.Get(resp.Body.String(), "data.items.0").String())
}

func TestChannelConnectivityTest_ResolvesStoredProxy(t *testing.T) {
	t.Parallel()
	h, store, _, sessions := newChannelHandlerFixture(t)
	h.Decrypter = roundTripCipher{}
	tester := &stubTester{result: relay.ChannelTestResult{OK: true}}
	h.Tester = tester

	keyEnc, err := roundTripCipher{}.Encrypt("sk-stored-12345678")
	require.NoError(t, err)
	proxyEnc, err := roundTripCipher{}.Encrypt("http://proxy.example.com:8080")
	require.NoError(t, err)
	rec, err := store.CreateChannel(context.Background(), channel.CreateParams{
		OwnerID: 1, Name: "stored-proxy", Type: "openai", BaseURL: "http://up.example.com/v1",
		Keys: []channel.KeyChange{{KeyEncrypted: keyEnc}}, Models: []string{"m"},
		Status: channel.StatusEnabled, ProxyURLEnc: proxyEnc,
	})
	require.NoError(t, err)
	router, sid, csrf := adminRouter(t, h, sessions)

	resp := probeRequest(t, router, sid, csrf, "/api/channels/"+strconv.FormatInt(rec.ID, 10)+"/test",
		`{"model":"m","prompt":"ping"}`)

	require.Equal(t, http.StatusOK, resp.Code, resp.Body.String())
	require.NotNil(t, tester.lastChannel)
	assert.Equal(t, "sk-stored-12345678", tester.lastChannel.PrimaryKey())
	assert.Equal(t, "http://proxy.example.com:8080", tester.lastChannel.ProxyURL,
		"connectivity tests must route through the saved proxy")
}

type roundTripCipher struct{}

func (roundTripCipher) Encrypt(plain string) ([]byte, error) { return []byte("enc:" + plain), nil }

func (roundTripCipher) Decrypt(data []byte) (string, error) {
	return strings.TrimPrefix(string(data), "enc:"), nil
}
