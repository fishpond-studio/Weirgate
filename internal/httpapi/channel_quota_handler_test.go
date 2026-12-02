package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fishpond-studio/Weirgate/internal/channel"
	"github.com/fishpond-studio/Weirgate/internal/channelquota"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

type fakeQuotaService struct {
	snapshots   map[int64]channelquota.Snapshot
	invalidated []int64
	force       func(context.Context, *channel.Channel) channelquota.Snapshot
}

func (f *fakeQuotaService) Snapshot(id int64) channelquota.Snapshot {
	if snapshot, ok := f.snapshots[id]; ok {
		return snapshot
	}
	return channelquota.Unknown()
}

func (f *fakeQuotaService) ForceRefresh(ctx context.Context, ch *channel.Channel) channelquota.Snapshot {
	if f.force != nil {
		return f.force(ctx, ch)
	}
	return channelquota.Snapshot{State: channelquota.StateOK, Items: []channelquota.Item{}}
}

func (f *fakeQuotaService) Probe(ctx context.Context, ch *channel.Channel) channelquota.Snapshot {
	if f.force != nil {
		return f.force(ctx, ch)
	}
	return channelquota.Snapshot{State: channelquota.StateOK, Items: []channelquota.Item{}}
}

func (f *fakeQuotaService) Invalidate(id int64) {
	f.invalidated = append(f.invalidated, id)
}

type quotaCipher struct{}

func (quotaCipher) Decrypt(data []byte) (string, error) {
	if strings.HasPrefix(string(data), "bad:") {
		return "", errors.New("decryption failed")
	}
	return strings.TrimPrefix(string(data), "enc:"), nil
}

func addQuotaChannel(t *testing.T, store *fakeChannels, id int64) *channel.Record {
	t.Helper()
	store.nextID = id
	rec, err := store.CreateChannel(context.Background(), channel.CreateParams{
		OwnerID: 1, Name: "quota-channel", Type: "openai", BaseURL: "https://upstream.example.com/v1",
		Keys: []channel.KeyChange{{KeyEncrypted: []byte("enc:sk-quota-secret")}}, ProxyURLEnc: []byte("enc:http://proxy.example.com:8080"),
		Models: []string{"model"}, Status: channel.StatusEnabled,
	})
	require.NoError(t, err)
	return rec
}

func TestChannelQuota_RequiresAdminAndCSRF(t *testing.T) {
	h, store, _, sessions := newChannelHandlerFixture(t)
	rec := addQuotaChannel(t, store, 1)
	h.Quota = &fakeQuotaService{snapshots: map[int64]channelquota.Snapshot{}}

	user, sid := userRouter(t, h, sessions)
	response := httptest.NewRecorder()
	user.ServeHTTP(response, withSession(httptest.NewRequest(http.MethodGet, "/api/channels/1/quota", nil), sid, ""))
	assert.Equal(t, http.StatusForbidden, response.Code)

	admin, sid, csrf := adminRouter(t, h, sessions)
	response = httptest.NewRecorder()
	admin.ServeHTTP(response, withSession(httptest.NewRequest(http.MethodPost, "/api/channels/1/quota", nil), sid, ""))
	assert.Equal(t, http.StatusForbidden, response.Code)

	response = httptest.NewRecorder()
	admin.ServeHTTP(response, withSession(httptest.NewRequest(http.MethodGet, "/api/channels/"+itoa64(rec.ID)+"/quota", nil), sid, csrf))
	assert.Equal(t, http.StatusOK, response.Code)
}

func TestChannelQuota_UnavailableAndMissing(t *testing.T) {
	h, _, _, sessions := newChannelHandlerFixture(t)
	router, sid, csrf := adminRouter(t, h, sessions)

	response := httptest.NewRecorder()
	router.ServeHTTP(response, withSession(httptest.NewRequest(http.MethodGet, "/api/channels/1/quota", nil), sid, csrf))
	assert.Equal(t, http.StatusServiceUnavailable, response.Code)

	h.Quota = &fakeQuotaService{snapshots: map[int64]channelquota.Snapshot{}}
	response = httptest.NewRecorder()
	router.ServeHTTP(response, withSession(httptest.NewRequest(http.MethodGet, "/api/channels/999/quota", nil), sid, csrf))
	assert.Equal(t, http.StatusNotFound, response.Code)
}

func TestChannelList_UsesCachedQuotaWithoutRefresh(t *testing.T) {
	h, store, _, sessions := newChannelHandlerFixture(t)
	rec := addQuotaChannel(t, store, 1)
	quota := &fakeQuotaService{
		snapshots: map[int64]channelquota.Snapshot{rec.ID: {State: channelquota.StateOK, Source: channelquota.SourceNewAPIBalance}},
		force: func(context.Context, *channel.Channel) channelquota.Snapshot {
			t.Fatal("listing channels must not query upstream quota")
			return channelquota.Unknown()
		},
	}
	h.Quota = quota
	router, sid, csrf := adminRouter(t, h, sessions)

	response := httptest.NewRecorder()
	router.ServeHTTP(response, withSession(httptest.NewRequest(http.MethodGet, "/api/channels", nil), sid, csrf))

	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	assert.Equal(t, channelquota.StateOK, gjson.Get(response.Body.String(), "data.items.0.quota.state").String())
	assert.Equal(t, channelquota.SourceNewAPIBalance, gjson.Get(response.Body.String(), "data.items.0.quota.source").String())
}

func TestChannelQuotaRefresh_DecryptsCredentialsWithoutDisclosingThem(t *testing.T) {
	h, store, _, sessions := newChannelHandlerFixture(t)
	addQuotaChannel(t, store, 1)
	var refreshed *channel.Channel
	h.Decrypter = quotaCipher{}
	h.Quota = &fakeQuotaService{
		snapshots: map[int64]channelquota.Snapshot{},
		force: func(_ context.Context, ch *channel.Channel) channelquota.Snapshot {
			refreshed = ch
			return channelquota.Snapshot{State: channelquota.StateOK, Source: channelquota.SourceNewAPIBalance, Items: []channelquota.Item{}}
		},
	}
	router, sid, csrf := adminRouter(t, h, sessions)

	response := httptest.NewRecorder()
	router.ServeHTTP(response, withSession(httptest.NewRequest(http.MethodPost, "/api/channels/1/quota", nil), sid, csrf))

	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	require.NotNil(t, refreshed)
	assert.Equal(t, "sk-quota-secret", refreshed.PrimaryKey())
	assert.Equal(t, "http://proxy.example.com:8080", refreshed.ProxyURL)
	assert.Empty(t, refreshed.ProxyURLEnc)
	assert.NotContains(t, response.Body.String(), "sk-quota-secret")
	assert.NotContains(t, response.Body.String(), "proxy.example.com")
}

func TestChannelQuotaRefresh_CustomKeyIgnoresUnrelatedAPIKeyFailure(t *testing.T) {
	h, store, _, sessions := newChannelHandlerFixture(t)
	addQuotaChannel(t, store, 1)
	store.records[1].Keys[0].KeyEncrypted = []byte("bad:unrelated-api-key")
	store.records[1].ProxyURLEnc = nil
	store.records[1].QuotaConfig = channel.QuotaConfig{
		Enabled: true, URL: "https://quota.example.com/balance", Method: channel.QuotaMethodGet,
		AuthSource: channel.QuotaAuthCustomKey, AuthHeader: "X-API-Key",
		Items: []channel.QuotaConfigItem{{Key: "balance", Label: "余额", Unit: "CNY", RemainingPath: "/data/balance"}},
	}
	store.records[1].QuotaKeyEnc = []byte("enc:custom-quota-secret")
	var refreshed *channel.Channel
	h.Decrypter = quotaCipher{}
	h.Quota = &fakeQuotaService{
		snapshots: map[int64]channelquota.Snapshot{},
		force: func(_ context.Context, ch *channel.Channel) channelquota.Snapshot {
			refreshed = ch
			return channelquota.Snapshot{State: channelquota.StateOK, Source: channelquota.SourceCustom}
		},
	}
	router, sid, csrf := adminRouter(t, h, sessions)
	response := httptest.NewRecorder()
	router.ServeHTTP(response, withSession(httptest.NewRequest(http.MethodPost, "/api/channels/1/quota", nil), sid, csrf))

	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	require.NotNil(t, refreshed)
	assert.Empty(t, refreshed.PrimaryKey())
	assert.Equal(t, "custom-quota-secret", refreshed.QuotaKey)
	assert.Empty(t, refreshed.QuotaKeyEnc)
	assert.Equal(t, channelquota.StateOK, gjson.Get(response.Body.String(), "data.state").String())
	assert.NotContains(t, response.Body.String(), "custom-quota-secret")
}

func TestChannelQuotaRefresh_CustomWithoutCredentialsNeedsNoDecrypter(t *testing.T) {
	h, store, _, sessions := newChannelHandlerFixture(t)
	addQuotaChannel(t, store, 1)
	store.records[1].Keys[0].KeyEncrypted = []byte("bad:unrelated-api-key")
	store.records[1].ProxyURLEnc = nil
	store.records[1].QuotaConfig = channel.QuotaConfig{
		Enabled: true, URL: "https://quota.example.com/balance", Method: channel.QuotaMethodGet,
		AuthSource: channel.QuotaAuthNone,
		Items:      []channel.QuotaConfigItem{{Key: "balance", Label: "余额", Unit: "CNY", RemainingPath: "/data/balance"}},
	}
	h.Quota = &fakeQuotaService{
		snapshots: map[int64]channelquota.Snapshot{},
		force: func(_ context.Context, ch *channel.Channel) channelquota.Snapshot {
			assert.Empty(t, ch.PrimaryKey())
			return channelquota.Snapshot{State: channelquota.StateOK, Source: channelquota.SourceCustom}
		},
	}
	router, sid, csrf := adminRouter(t, h, sessions)
	response := httptest.NewRecorder()
	router.ServeHTTP(response, withSession(httptest.NewRequest(http.MethodPost, "/api/channels/1/quota", nil), sid, csrf))

	assert.Equal(t, http.StatusOK, response.Code, response.Body.String())
	assert.Equal(t, channelquota.StateOK, gjson.Get(response.Body.String(), "data.state").String())
}

func TestChannelQuotaRefresh_DecryptionFailureIsSanitized(t *testing.T) {
	h, store, _, sessions := newChannelHandlerFixture(t)
	addQuotaChannel(t, store, 1)
	store.records[1].Keys[0].KeyEncrypted = []byte("bad:secret-material")
	h.Decrypter = quotaCipher{}
	h.Quota = &fakeQuotaService{snapshots: map[int64]channelquota.Snapshot{}}
	router, sid, csrf := adminRouter(t, h, sessions)

	response := httptest.NewRecorder()
	router.ServeHTTP(response, withSession(httptest.NewRequest(http.MethodPost, "/api/channels/1/quota", nil), sid, csrf))

	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	assert.Equal(t, channelquota.StateError, gjson.Get(response.Body.String(), "data.state").String())
	assert.Equal(t, "configuration_error", gjson.Get(response.Body.String(), "data.error.code").String())
	assert.NotContains(t, response.Body.String(), "secret-material")
}

func TestChannelQuotaScriptTest_RequiresAdminAndCSRF(t *testing.T) {
	h, _, _, sessions := newChannelHandlerFixture(t)
	h.Quota = &fakeQuotaService{snapshots: map[int64]channelquota.Snapshot{}}
	user, sid := userRouter(t, h, sessions)
	response := httptest.NewRecorder()
	user.ServeHTTP(response, withSession(httptest.NewRequest(http.MethodPost, "/api/channels/quota/test", nil), sid, ""))
	assert.Equal(t, http.StatusForbidden, response.Code)

	admin, sid, _ := adminRouter(t, h, sessions)
	response = httptest.NewRecorder()
	admin.ServeHTTP(response, withSession(httptest.NewRequest(http.MethodPost, "/api/channels/quota/test", nil), sid, ""))
	assert.Equal(t, http.StatusForbidden, response.Code)
}

func TestChannelQuotaScriptTest_DraftDoesNotPersistOrCache(t *testing.T) {
	h, store, _, sessions := newChannelHandlerFixture(t)
	var probed *channel.Channel
	quota := &fakeQuotaService{
		snapshots: map[int64]channelquota.Snapshot{},
		force: func(_ context.Context, ch *channel.Channel) channelquota.Snapshot {
			probed = ch
			return channelquota.Snapshot{State: channelquota.StateOK, Source: channelquota.SourceCustom, Items: []channelquota.Item{}}
		},
	}
	h.Quota = quota
	router, sid, csrf := adminRouter(t, h, sessions)
	body, err := json.Marshal(map[string]any{
		"base_url": "https://draft.example.com/v1",
		"quota_config": map[string]any{
			"enabled": true, "mode": "script", "timeout_seconds": 10,
			"script": `({request:{url:"{{baseUrl}}/quota"},extractor:function(){return {isValid:true,remaining:1};}})`,
		},
	})
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodPost, "/api/channels/quota/test", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	router.ServeHTTP(response, withSession(req, sid, csrf))

	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	require.NotNil(t, probed)
	assert.Equal(t, "https://draft.example.com/v1", probed.BaseURL)
	assert.Equal(t, channel.QuotaModeScript, probed.QuotaConfig.Mode)
	assert.Empty(t, store.records)
	assert.Empty(t, quota.invalidated)
}

func TestChannelQuotaScriptTest_SuppliedCredentialOverridesStoredFailure(t *testing.T) {
	h, store, _, sessions := newChannelHandlerFixture(t)
	addQuotaChannel(t, store, 1)
	store.records[1].Keys[0].KeyEncrypted = []byte("bad:unrelated-api-key")
	store.records[1].ProxyURLEnc = nil
	store.records[1].QuotaKeyEnc = []byte("bad:stored-quota-key")
	var probed *channel.Channel
	h.Decrypter = quotaCipher{}
	h.Quota = &fakeQuotaService{
		snapshots: map[int64]channelquota.Snapshot{},
		force: func(_ context.Context, ch *channel.Channel) channelquota.Snapshot {
			probed = ch
			return channelquota.Snapshot{State: channelquota.StateOK, Source: channelquota.SourceCustom, Items: []channelquota.Item{}}
		},
	}
	router, sid, csrf := adminRouter(t, h, sessions)
	body, err := json.Marshal(map[string]any{
		"channel_id": 1,
		"quota_key":  "custom-quota-secret",
		"quota_config": map[string]any{
			"enabled": true, "mode": "script", "auth_source": "custom_key",
			"script": `({request:{url:"{{baseUrl}}/quota",headers:{"X-Key":"{{quotaKey}}"}},extractor:function(){return {isValid:true,remaining:1};}})`,
		},
	})
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodPost, "/api/channels/quota/test", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	router.ServeHTTP(response, withSession(req, sid, csrf))

	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	require.NotNil(t, probed)
	assert.Empty(t, probed.PrimaryKey())
	assert.Equal(t, "custom-quota-secret", probed.QuotaKey)
	assert.NotContains(t, response.Body.String(), "custom-quota-secret")
}

func TestChannelQuotaScriptTest_RejectsInvalidDraft(t *testing.T) {
	h, _, _, sessions := newChannelHandlerFixture(t)
	h.Quota = &fakeQuotaService{snapshots: map[int64]channelquota.Snapshot{}}
	router, sid, csrf := adminRouter(t, h, sessions)
	for _, body := range []string{
		`{}`,
		`{"base_url":"https://draft.example.com/v1","quota_config":{"enabled":true,"mode":"declarative"}}`,
		`{"base_url":"https://draft.example.com/v1","quota_config":{"enabled":true,"mode":"script","script":""}}`,
	} {
		req := httptest.NewRequest(http.MethodPost, "/api/channels/quota/test", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		router.ServeHTTP(response, withSession(req, sid, csrf))
		assert.Equal(t, http.StatusBadRequest, response.Code, body)
	}
}

func TestChannelQuotaScriptTest_DraftRequiresChannelKey(t *testing.T) {
	h, _, _, sessions := newChannelHandlerFixture(t)
	h.Quota = &fakeQuotaService{snapshots: map[int64]channelquota.Snapshot{}}
	router, sid, csrf := adminRouter(t, h, sessions)
	body := `{"base_url":"https://draft.example.com/v1","quota_config":{"enabled":true,"mode":"script","auth_source":"channel_key","script":"({request:{url:\"{{baseUrl}}/quota\",headers:{Authorization:\"Bearer {{apiKey}}\"}},extractor:function(){return {isValid:true,remaining:1};}})"}}`
	req := httptest.NewRequest(http.MethodPost, "/api/channels/quota/test", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	router.ServeHTTP(response, withSession(req, sid, csrf))

	assert.Equal(t, http.StatusBadRequest, response.Code, response.Body.String())
	assert.Equal(t, "api_key is required for channel_key authentication", gjson.Get(response.Body.String(), "error.message").String())
}

func TestChannelQuotaBulkRefresh_ValidatesIDs(t *testing.T) {
	h, _, _, sessions := newChannelHandlerFixture(t)
	h.Quota = &fakeQuotaService{snapshots: map[int64]channelquota.Snapshot{}}
	router, sid, csrf := adminRouter(t, h, sessions)
	tooMany := strings.TrimSuffix(strings.Repeat("1,", 51), ",")

	for _, body := range []string{`{}`, `{"ids":[]}`, `{"ids":[1,1]}`, `{"ids":[0]}`, `{"ids":[-1]}`, `{"ids":[` + tooMany + `]}`} {
		req := httptest.NewRequest(http.MethodPost, "/api/channels/quota/refresh", bytes.NewBufferString(body))
		req.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		router.ServeHTTP(response, withSession(req, sid, csrf))
		assert.Equal(t, http.StatusBadRequest, response.Code, body)
	}
}

func TestChannelQuotaBulkRefresh_BoundsConcurrencyAndReturnsPerChannelResults(t *testing.T) {
	h, store, _, sessions := newChannelHandlerFixture(t)
	for id := int64(1); id <= 5; id++ {
		addQuotaChannel(t, store, id)
	}
	started := make(chan int64, 5)
	release := make(chan struct{})
	var active atomic.Int32
	var maximum atomic.Int32
	h.Decrypter = quotaCipher{}
	h.Quota = &fakeQuotaService{
		snapshots: map[int64]channelquota.Snapshot{},
		force: func(ctx context.Context, ch *channel.Channel) channelquota.Snapshot {
			current := active.Add(1)
			defer active.Add(-1)
			for {
				previous := maximum.Load()
				if current <= previous || maximum.CompareAndSwap(previous, current) {
					break
				}
			}
			started <- ch.ID
			select {
			case <-release:
				return channelquota.Snapshot{State: channelquota.StateOK, Items: []channelquota.Item{}}
			case <-ctx.Done():
				return channelquota.Failure("timeout", "查询上游额度超时")
			}
		},
	}
	router, sid, csrf := adminRouter(t, h, sessions)
	req := httptest.NewRequest(http.MethodPost, "/api/channels/quota/refresh", bytes.NewBufferString(`{"ids":[1,2,3,4,5,999]}`))
	req.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		router.ServeHTTP(response, withSession(req, sid, csrf))
		close(done)
	}()

	for range 4 {
		select {
		case <-started:
		case <-time.After(time.Second):
			t.Fatal("bulk refresh did not start four workers")
		}
	}
	select {
	case <-started:
		t.Fatal("bulk refresh exceeded four concurrent upstream queries")
	case <-time.After(30 * time.Millisecond):
	}
	close(release)
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("bulk refresh did not finish")
	}

	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	assert.Equal(t, int32(4), maximum.Load())
	assert.Equal(t, channelquota.StateOK, gjson.Get(response.Body.String(), "data.items.1.state").String())
	assert.Equal(t, channelquota.StateError, gjson.Get(response.Body.String(), "data.items.999.state").String())
	assert.Equal(t, "not_found", gjson.Get(response.Body.String(), "data.items.999.error.code").String())
}

func TestChannelQuotaRefresh_UnsupportedSkipsCredentialsAndUpstream(t *testing.T) {
	h, store, _, sessions := newChannelHandlerFixture(t)
	addQuotaChannel(t, store, 1)
	store.records[1].BaseURL = "https://api.openai.com/v1"
	addQuotaChannel(t, store, 2)
	store.records[2].Type = string(channel.ProtocolClaude)
	store.records[2].BaseURL = "https://api.anthropic.com/v1"
	h.Quota = &fakeQuotaService{
		snapshots: map[int64]channelquota.Snapshot{},
		force: func(context.Context, *channel.Channel) channelquota.Snapshot {
			t.Fatal("unsupported channels must not query upstream quota")
			return channelquota.Unknown()
		},
	}
	router, sid, csrf := adminRouter(t, h, sessions)

	for _, id := range []int64{1, 2} {
		response := httptest.NewRecorder()
		router.ServeHTTP(response, withSession(httptest.NewRequest(http.MethodPost, "/api/channels/"+itoa64(id)+"/quota", nil), sid, csrf))
		require.Equal(t, http.StatusOK, response.Code, response.Body.String())
		assert.Equal(t, channelquota.StateUnsupported, gjson.Get(response.Body.String(), "data.state").String())
	}
	response := httptest.NewRecorder()
	bulk := httptest.NewRequest(http.MethodPost, "/api/channels/quota/refresh", bytes.NewBufferString(`{"ids":[1,2]}`))
	bulk.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(response, withSession(bulk, sid, csrf))
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	assert.Equal(t, channelquota.StateUnsupported, gjson.Get(response.Body.String(), "data.items.1.state").String())
	assert.Equal(t, channelquota.StateUnsupported, gjson.Get(response.Body.String(), "data.items.2.state").String())
}

func TestChannelQuotaBulkRefresh_SharesGlobalConcurrencyLimit(t *testing.T) {
	h, store, _, sessions := newChannelHandlerFixture(t)
	for id := int64(1); id <= 10; id++ {
		addQuotaChannel(t, store, id)
	}
	started := make(chan struct{}, 10)
	release := make(chan struct{})
	var active atomic.Int32
	var maximum atomic.Int32
	h.Decrypter = quotaCipher{}
	h.Quota = &fakeQuotaService{
		snapshots: map[int64]channelquota.Snapshot{},
		force: func(ctx context.Context, _ *channel.Channel) channelquota.Snapshot {
			current := active.Add(1)
			defer active.Add(-1)
			for {
				previous := maximum.Load()
				if current <= previous || maximum.CompareAndSwap(previous, current) {
					break
				}
			}
			started <- struct{}{}
			select {
			case <-release:
				return channelquota.Snapshot{State: channelquota.StateOK, Items: []channelquota.Item{}}
			case <-ctx.Done():
				return channelquota.Failure("timeout", "查询上游额度超时")
			}
		},
	}
	router, sid, csrf := adminRouter(t, h, sessions)
	done := make(chan struct{}, 2)
	for _, body := range []string{`{"ids":[1,2,3,4,5]}`, `{"ids":[6,7,8,9,10]}`} {
		req := httptest.NewRequest(http.MethodPost, "/api/channels/quota/refresh", bytes.NewBufferString(body))
		req.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		go func() {
			router.ServeHTTP(response, withSession(req, sid, csrf))
			done <- struct{}{}
		}()
	}
	for range quotaRefreshConcurrency {
		select {
		case <-started:
		case <-time.After(time.Second):
			t.Fatal("bulk refreshes did not start four workers")
		}
	}
	select {
	case <-started:
		t.Fatal("simultaneous bulk requests exceeded the global concurrency limit")
	case <-time.After(30 * time.Millisecond):
	}
	close(release)
	for range 2 {
		select {
		case <-done:
		case <-time.After(time.Second):
			t.Fatal("bulk refreshes did not finish")
		}
	}
	assert.Equal(t, int32(quotaRefreshConcurrency), maximum.Load())
}

func TestChannelChanges_InvalidateQuota(t *testing.T) {
	h, _, _, sessions := newChannelHandlerFixture(t)
	quota := &fakeQuotaService{snapshots: map[int64]channelquota.Snapshot{}}
	h.Quota = quota
	h.Cipher = fakeCipher{}
	router, sid, csrf := adminRouter(t, h, sessions)

	create := httptest.NewRequest(http.MethodPost, "/api/channels", bytes.NewBufferString(`{"name":"quota-channel","type":"openai","base_url":"https://upstream.example.com/v1","keys":[{"key":"sk-12345678"}],"models":["model"]}`))
	create.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	router.ServeHTTP(response, withSession(create, sid, csrf))
	require.Equal(t, http.StatusCreated, response.Code, response.Body.String())

	update := httptest.NewRequest(http.MethodPut, "/api/channels/1", bytes.NewBufferString(`{"name":"renamed"}`))
	update.Header.Set("Content-Type", "application/json")
	response = httptest.NewRecorder()
	router.ServeHTTP(response, withSession(update, sid, csrf))
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())

	remove := httptest.NewRequest(http.MethodDelete, "/api/channels/1", nil)
	response = httptest.NewRecorder()
	router.ServeHTTP(response, withSession(remove, sid, csrf))
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())

	assert.Equal(t, []int64{1, 1, 1}, quota.invalidated)
}
