package httpapi

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/fishpond-studio/Weirgate/internal/auth"
	"github.com/fishpond-studio/Weirgate/internal/channel"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// --- fakes -----------------------------------------------------------------

type fakeChannels struct {
	records   map[int64]*channel.Record
	nextID    int64
	nextKeyID int64
	createErr error
	updateErr error
}

func newFakeChannels() *fakeChannels {
	return &fakeChannels{records: map[int64]*channel.Record{}, nextID: 1, nextKeyID: 1}
}

func (f *fakeChannels) CreateChannel(_ context.Context, p channel.CreateParams) (*channel.Record, error) {
	if f.createErr != nil {
		return nil, f.createErr
	}
	keys := make([]channel.KeyRecord, 0, len(p.Keys))
	for i, k := range p.Keys {
		keys = append(keys, channel.KeyRecord{
			ID: f.nextKeyID, Position: i, Label: k.Label, KeyEncrypted: k.KeyEncrypted,
			Weight: k.Weight, Status: channel.StatusEnabled,
		})
		f.nextKeyID++
	}
	rec := &channel.Record{
		ID: f.nextID, OwnerID: p.OwnerID, OwnerName: "owner", Name: p.Name, Type: p.Type,
		BaseURL: p.BaseURL, Keys: keys, KeyPolicy: p.KeyPolicy, Models: p.Models, ModelMapping: p.ModelMapping,
		Priority: p.Priority, Weight: p.Weight, Status: p.Status, AutoDisable: p.AutoDisable, ProxyURLEnc: p.ProxyURLEnc,
		QuotaConfig: p.QuotaConfig, QuotaKeyEnc: p.QuotaKeyEnc,
		CreatedAt: time.Now(), UpdatedAt: time.Now(),
	}
	f.nextID++
	f.records[rec.ID] = rec
	return rec, nil
}

func (f *fakeChannels) UpdateChannel(_ context.Context, id int64, p channel.UpdateParams) (*channel.Record, error) {
	if f.updateErr != nil {
		return nil, f.updateErr
	}
	rec, ok := f.records[id]
	if !ok {
		return nil, channel.ErrNotFound
	}
	if p.Name != nil {
		rec.Name = *p.Name
	}
	if p.Models != nil {
		rec.Models = p.Models
	}
	if p.Status != nil {
		rec.Status = *p.Status
	}
	if p.Weight != nil {
		rec.Weight = *p.Weight
	}
	if p.AutoDisable != nil {
		rec.AutoDisable = *p.AutoDisable
	}
	if p.KeyPolicy != nil {
		rec.KeyPolicy = *p.KeyPolicy
	}
	if p.Keys != nil {
		byID := make(map[int64]channel.KeyRecord, len(rec.Keys))
		for _, k := range rec.Keys {
			byID[k.ID] = k
		}
		next := make([]channel.KeyRecord, 0, len(p.Keys))
		for i, c := range p.Keys {
			if c.ID != 0 {
				k, ok := byID[c.ID]
				if !ok {
					return nil, channel.ErrKeyNotFound
				}
				k.Position, k.Label, k.Weight = i, c.Label, c.Weight
				if c.KeyEncrypted != nil {
					k.KeyEncrypted = c.KeyEncrypted
				}
				next = append(next, k)
				continue
			}
			next = append(next, channel.KeyRecord{
				ID: f.nextKeyID, Position: i, Label: c.Label,
				KeyEncrypted: c.KeyEncrypted, Weight: c.Weight, Status: channel.StatusEnabled,
			})
			f.nextKeyID++
		}
		rec.Keys = next
	}
	if p.ProxyURLEnc != nil {
		rec.ProxyURLEnc = p.ProxyURLEnc
	}
	if p.QuotaConfig != nil {
		rec.QuotaConfig = *p.QuotaConfig
	}
	if p.QuotaKeyEnc != nil {
		if len(p.QuotaKeyEnc) == 0 {
			rec.QuotaKeyEnc = nil
		} else {
			rec.QuotaKeyEnc = p.QuotaKeyEnc
		}
	}
	return rec, nil
}

func (f *fakeChannels) DisableChannel(_ context.Context, id int64, _ string, _ channel.AuditEntry) (*channel.Record, error) {
	rec, ok := f.records[id]
	if !ok {
		return nil, channel.ErrNotFound
	}
	rec.Status = channel.StatusDisabled
	return rec, nil
}

func (f *fakeChannels) SetChannelKeyStatus(_ context.Context, channelID, keyID int64, status int, _ channel.AuditEntry) (*channel.Record, error) {
	rec, ok := f.records[channelID]
	if !ok {
		return nil, channel.ErrNotFound
	}
	for i := range rec.Keys {
		if rec.Keys[i].ID == keyID {
			rec.Keys[i].Status = status
			return rec, nil
		}
	}
	return nil, channel.ErrKeyNotFound
}

func (f *fakeChannels) GetChannel(_ context.Context, id int64) (*channel.Record, error) {
	rec, ok := f.records[id]
	if !ok {
		return nil, channel.ErrNotFound
	}
	return rec, nil
}

func (f *fakeChannels) ListRecords(_ context.Context, _ channel.Filter) ([]*channel.Record, int64, error) {
	out := make([]*channel.Record, 0, len(f.records))
	for _, rec := range f.records {
		out = append(out, rec)
	}
	return out, int64(len(out)), nil
}

type fakeCipher struct{}

func (fakeCipher) Encrypt(plain string) ([]byte, error) { return []byte("enc:" + plain), nil }

type countingNotifier struct{ calls int }

func (n *countingNotifier) NotifyChange() { n.calls++ }

type fakeModels []string

func (f fakeModels) ListModels(context.Context) ([]string, error) { return f, nil }

// --- helpers ---------------------------------------------------------------

func newChannelHandlerFixture(t *testing.T) (*ChannelHandler, *fakeChannels, *countingNotifier, *auth.SessionManager) {
	t.Helper()
	store := newFakeChannels()
	notifier := &countingNotifier{}
	handler := &ChannelHandler{
		Channels: store,
		Cipher:   fakeCipher{},
		Cache:    notifier,
		Models:   fakeModels{"gpt-4o"},
	}
	sessions := auth.NewSessionManager(&memSessions{items: map[string]*auth.Session{}}, []byte("k"), time.Hour)
	return handler, store, notifier, sessions
}

func adminRouter(t *testing.T, h *ChannelHandler, sessions *auth.SessionManager) (http.Handler, string, string) {
	t.Helper()
	sessionID, sess, err := sessions.NewSession(context.Background(), &auth.User{ID: 1, Name: "admin", Role: auth.RoleAdmin})
	require.NoError(t, err)

	mux := http.NewServeMux()
	h.RegisterRoutes(mux)
	router := SessionMiddleware(sessions, lookupFor(&auth.User{ID: 1, Role: auth.RoleAdmin}))(CSRFMiddleware("https://gw.example.com")(mux))
	return router, sessionID, sess.CSRFToken
}

func userRouter(t *testing.T, h *ChannelHandler, sessions *auth.SessionManager) (http.Handler, string) {
	t.Helper()
	sessionID, _, err := sessions.NewSession(context.Background(), &auth.User{ID: 2, Name: "user", Role: auth.RoleUser})
	require.NoError(t, err)

	mux := http.NewServeMux()
	h.RegisterRoutes(mux)
	router := SessionMiddleware(sessions, lookupFor(&auth.User{ID: 2, Role: auth.RoleUser}))(CSRFMiddleware("https://gw.example.com")(mux))
	return router, sessionID
}

func withSession(req *http.Request, sessionID, csrf string) *http.Request {
	req.AddCookie(&http.Cookie{Name: sessionCookie, Value: sessionID})
	if csrf != "" {
		req.Header.Set("X-CSRF-Token", csrf)
		req.AddCookie(&http.Cookie{Name: "weirgate_csrf", Value: csrf})
	}
	return req
}

// --- tests -----------------------------------------------------------------

func TestChannelCreate_RequiresSession(t *testing.T) {
	h, _, _, sessions := newChannelHandlerFixture(t)
	router, _, _ := adminRouter(t, h, sessions)

	req := httptest.NewRequest(http.MethodPost, "/api/channels", bytes.NewReader([]byte(`{}`)))
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusUnauthorized, rec.Code)
}

func TestChannelCreate_ValidatesInput(t *testing.T) {
	h, _, _, sessions := newChannelHandlerFixture(t)
	router, sid, csrf := adminRouter(t, h, sessions)

	tests := []struct {
		name string
		body string
	}{
		{"bad name", `{"name":"bad name!","type":"openai","base_url":"https://u.example.com/v1","keys":[{"key":"sk-12345678"}],"models":["m"]}`},
		{"bad type", `{"name":"ok","type":"anthropic","base_url":"https://u.example.com/v1","keys":[{"key":"sk-12345678"}],"models":["m"]}`},
		{"bad url", `{"name":"ok","type":"openai","base_url":"ftp://u.example.com","keys":[{"key":"sk-12345678"}],"models":["m"]}`},
		{"short key", `{"name":"ok","type":"openai","base_url":"https://u.example.com/v1","keys":[{"key":"sk-1"}],"models":["m"]}`},
		{"no models", `{"name":"ok","type":"openai","base_url":"https://u.example.com/v1","keys":[{"key":"sk-12345678"}],"models":[]}`},
		{"mapping value blank", `{"name":"ok","type":"openai","base_url":"https://u.example.com/v1","keys":[{"key":"sk-12345678"}],"models":["m"],"model_mapping":{"other":"  "}}`},
		{"weight out of range", `{"name":"ok","type":"openai","base_url":"https://u.example.com/v1","keys":[{"key":"sk-12345678"}],"models":["m"],"weight":1001}`},
		{"bad status", `{"name":"ok","type":"openai","base_url":"https://u.example.com/v1","keys":[{"key":"sk-12345678"}],"models":["m"],"status":9}`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/api/channels", bytes.NewReader([]byte(tt.body)))
			req.Header.Set("Content-Type", "application/json")
			withSession(req, sid, csrf)
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)

			assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
		})
	}
}

func TestChannelCreate_SuccessNotifiesCache(t *testing.T) {
	h, store, notifier, sessions := newChannelHandlerFixture(t)
	router, sid, csrf := adminRouter(t, h, sessions)

	body := `{"name":"primary","type":"openai","base_url":"https://u.example.com/v1","keys":[{"key":"sk-12345678"}],"models":["gpt-4o"]}`
	req := httptest.NewRequest(http.MethodPost, "/api/channels", bytes.NewReader([]byte(body)))
	req.Header.Set("Content-Type", "application/json")
	withSession(req, sid, csrf)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)

	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	assert.Equal(t, 1, notifier.calls)
	assert.Equal(t, 1, len(store.records))

	// The response must never include the API key.
	assert.NotContains(t, rec.Body.String(), "sk-12345678")
	assert.NotContains(t, rec.Body.String(), "api_key")
}

func TestChannelList_ForbiddenForNormalUser(t *testing.T) {
	h, store, _, sessions := newChannelHandlerFixture(t)
	_, err := store.CreateChannel(context.Background(), channel.CreateParams{
		OwnerID: 1, Name: "owned-by-admin", Type: "openai", BaseURL: "https://secret-upstream.example.com/v1",
		Keys: []channel.KeyChange{{KeyEncrypted: []byte("x")}}, Models: []string{"gpt-4o"}, Status: channel.StatusEnabled,
		ModelMapping: map[string]string{"gpt-4o": "upstream-model"},
	})
	require.NoError(t, err)

	router, sid := userRouter(t, h, sessions)

	req := withSession(httptest.NewRequest(http.MethodGet, "/api/channels", nil), sid, "")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)

	require.Equal(t, http.StatusForbidden, rec.Code)
	body := rec.Body.String()
	assert.NotContains(t, body, "secret-upstream", "channel data must not leak to normal users")
	assert.NotContains(t, body, "owned-by-admin")
}

func TestChannelList_OwnerSeesDetails(t *testing.T) {
	h, store, _, sessions := newChannelHandlerFixture(t)
	_, err := store.CreateChannel(context.Background(), channel.CreateParams{
		OwnerID: 1, Name: "mine", Type: "openai", BaseURL: "https://up.example.com/v1",
		Keys: []channel.KeyChange{{KeyEncrypted: []byte("x")}}, Models: []string{"gpt-4o"}, Status: channel.StatusEnabled,
	})
	require.NoError(t, err)

	router, sid, _ := adminRouter(t, h, sessions)
	req := withSession(httptest.NewRequest(http.MethodGet, "/api/channels", nil), sid, "")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)

	assert.Contains(t, rec.Body.String(), "up.example.com")
	assert.Contains(t, rec.Body.String(), `"can_edit":true`)
}

func TestChannelUpdate_ForbiddenForNonOwner(t *testing.T) {
	h, store, _, sessions := newChannelHandlerFixture(t)
	rec, err := store.CreateChannel(context.Background(), channel.CreateParams{
		OwnerID: 1, Name: "admin-owned", Type: "openai", BaseURL: "https://up.example.com/v1",
		Keys: []channel.KeyChange{{KeyEncrypted: []byte("x")}}, Models: []string{"gpt-4o"}, Status: channel.StatusEnabled,
	})
	require.NoError(t, err)

	router, sid := userRouter(t, h, sessions)
	req := withSession(httptest.NewRequest(http.MethodPut, "/api/channels/"+itoa64(rec.ID),
		bytes.NewReader([]byte(`{"name":"stolen"}`))), sid, "token")
	req.Header.Set("X-CSRF-Token", "token")
	req.AddCookie(&http.Cookie{Name: "weirgate_csrf", Value: "token"})
	rec2 := httptest.NewRecorder()
	router.ServeHTTP(rec2, req)

	assert.Equal(t, http.StatusForbidden, rec2.Code)
}

func TestChannelUpdate_AdminAllowed(t *testing.T) {
	h, store, notifier, sessions := newChannelHandlerFixture(t)
	created, err := store.CreateChannel(context.Background(), channel.CreateParams{
		OwnerID: 5, Name: "other-owner", Type: "openai", BaseURL: "https://up.example.com/v1",
		Keys: []channel.KeyChange{{KeyEncrypted: []byte("x")}}, Models: []string{"gpt-4o"}, Status: channel.StatusEnabled,
	})
	require.NoError(t, err)

	router, sid, csrf := adminRouter(t, h, sessions)
	req := withSession(httptest.NewRequest(http.MethodPut, "/api/channels/"+itoa64(created.ID),
		bytes.NewReader([]byte(`{"weight":42}`))), sid, csrf)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, 42, store.records[created.ID].Weight)
	assert.Equal(t, 1, notifier.calls)
}

func TestChannelDelete_SoftDeletes(t *testing.T) {
	h, store, notifier, sessions := newChannelHandlerFixture(t)
	created, err := store.CreateChannel(context.Background(), channel.CreateParams{
		OwnerID: 1, Name: "del", Type: "openai", BaseURL: "https://up.example.com/v1",
		Keys: []channel.KeyChange{{KeyEncrypted: []byte("x")}}, Models: []string{"gpt-4o"}, Status: channel.StatusEnabled,
	})
	require.NoError(t, err)

	router, sid, csrf := adminRouter(t, h, sessions)
	req := withSession(httptest.NewRequest(http.MethodDelete, "/api/channels/"+itoa64(created.ID), nil), sid, csrf)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, channel.StatusDisabled, store.records[created.ID].Status)
	assert.Equal(t, 1, notifier.calls)
}

func TestChannelGet_NotFound(t *testing.T) {
	h, _, _, sessions := newChannelHandlerFixture(t)
	router, sid, _ := adminRouter(t, h, sessions)

	req := withSession(httptest.NewRequest(http.MethodGet, "/api/channels/999", nil), sid, "")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusNotFound, rec.Code)
}

func TestChannelCreate_NameTaken(t *testing.T) {
	h, store, _, sessions := newChannelHandlerFixture(t)
	store.createErr = channel.ErrNameTaken

	router, sid, csrf := adminRouter(t, h, sessions)
	body := `{"name":"dup","type":"openai","base_url":"https://u.example.com/v1","keys":[{"key":"sk-12345678"}],"models":["gpt-4o"]}`
	req := withSession(httptest.NewRequest(http.MethodPost, "/api/channels", bytes.NewReader([]byte(body))), sid, csrf)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusConflict, rec.Code)
}

func TestChannelCustomQuota_CreateAndUpdateCredential(t *testing.T) {
	h, store, _, sessions := newChannelHandlerFixture(t)
	router, sid, csrf := adminRouter(t, h, sessions)

	body := `{
		"name":"custom-quota",
		"type":"openai",
		"base_url":"https://api.openai.com/v1",
		"keys":[{"key":"sk-12345678"}],
		"models":["gpt-4o"],
		"quota_config":{
			"enabled":true,
			"url":"https://quota.example.com/balance",
			"method":"POST",
			"auth_source":"custom_key",
			"auth_header":"X-API-Key",
			"body":"{\"period\":\"month\"}",
			"items":[{"key":"balance","label":"余额","unit":"CNY","remaining_path":"/data/balance","divisor":100}]
		},
		"quota_key":"custom-secret-key"
	}`
	response := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodPost, "/api/channels", bytes.NewBufferString(body))
	request.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(response, withSession(request, sid, csrf))

	require.Equal(t, http.StatusCreated, response.Code, response.Body.String())
	assert.Equal(t, channel.QuotaAuthCustomKey, store.records[1].QuotaConfig.AuthSource)
	assert.Equal(t, channel.QuotaMethodPost, store.records[1].QuotaConfig.Method)
	assert.Equal(t, []byte("enc:custom-secret-key"), store.records[1].QuotaKeyEnc)
	assert.True(t, gjson.Get(response.Body.String(), "data.quota_key_configured").Bool())
	assert.NotContains(t, response.Body.String(), "custom-secret-key")
	assert.NotContains(t, response.Body.String(), "quota_key\"")

	update := `{"quota_config":{"enabled":true,"url":"https://quota.example.com/balance","method":"GET","auth_source":"custom_key","items":[{"key":"balance","label":"余额","unit":"CNY","remaining_path":"/data/balance"}]}}`
	response = httptest.NewRecorder()
	request = httptest.NewRequest(http.MethodPut, "/api/channels/1", bytes.NewBufferString(update))
	request.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(response, withSession(request, sid, csrf))

	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	assert.Equal(t, []byte("enc:custom-secret-key"), store.records[1].QuotaKeyEnc, "blank key must preserve the existing credential")

	update = `{"quota_config":{"enabled":true,"url":"https://quota.example.com/balance","method":"GET","auth_source":"none","items":[{"key":"balance","label":"余额","unit":"CNY","remaining_path":"/data/balance"}]}}`
	response = httptest.NewRecorder()
	request = httptest.NewRequest(http.MethodPut, "/api/channels/1", bytes.NewBufferString(update))
	request.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(response, withSession(request, sid, csrf))

	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	assert.Empty(t, store.records[1].QuotaKeyEnc, "switching authentication must clear the old quota credential")
	assert.False(t, gjson.Get(response.Body.String(), "data.quota_key_configured").Bool())
}

func TestChannelCustomQuota_RejectsMissingKeyAndInvalidConfig(t *testing.T) {
	h, _, _, sessions := newChannelHandlerFixture(t)
	router, sid, csrf := adminRouter(t, h, sessions)
	for _, body := range []string{
		`{"name":"missing-key","type":"openai","base_url":"https://up.example.com/v1","keys":[{"key":"sk-12345678"}],"models":["m"],"quota_config":{"enabled":true,"url":"https://quota.example.com","auth_source":"custom_key","items":[{"key":"balance","label":"余额","unit":"CNY","remaining_path":"/data/balance"}]}}`,
		`{"name":"bad-pointer","type":"openai","base_url":"https://up.example.com/v1","keys":[{"key":"sk-12345678"}],"models":["m"],"quota_config":{"enabled":true,"url":"https://quota.example.com","items":[{"key":"balance","label":"余额","unit":"CNY","remaining_path":"data/balance"}]}}`,
	} {
		response := httptest.NewRecorder()
		request := httptest.NewRequest(http.MethodPost, "/api/channels", bytes.NewBufferString(body))
		request.Header.Set("Content-Type", "application/json")
		router.ServeHTTP(response, withSession(request, sid, csrf))
		assert.Equal(t, http.StatusBadRequest, response.Code, response.Body.String())
	}
}

func TestModelsEndpoint(t *testing.T) {
	h, _, _, sessions := newChannelHandlerFixture(t)
	router, sid, _ := adminRouter(t, h, sessions)

	req := withSession(httptest.NewRequest(http.MethodGet, "/api/models", nil), sid, "")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Contains(t, rec.Body.String(), "gpt-4o")
}

func itoa64(v int64) string {
	return strconv.FormatInt(v, 10)
}

func TestChannelAutoDisable_ValidationAndView(t *testing.T) {
	h, _, _, sessions := newChannelHandlerFixture(t)
	router, sid, csrf := adminRouter(t, h, sessions)

	base := `{"name":"ad-channel","type":"openai","base_url":"https://u.example.com/v1","keys":[{"key":"sk-12345678"}],"models":["m"]`
	bad := []string{
		base + `,"auto_disable":{"enabled":true,"threshold":0}}`,
		base + `,"auto_disable":{"enabled":true,"threshold":3,"latency_seconds":-1}}`,
		base + `,"auto_disable":{"enabled":true,"threshold":3,"status_codes":[99]}}`,
		base + `,"auto_disable":{"enabled":true,"threshold":3,"keywords":["  "]}}`,
	}
	for i, body := range bad {
		req := httptest.NewRequest(http.MethodPost, "/api/channels", bytes.NewReader([]byte(body)))
		req.Header.Set("Content-Type", "application/json")
		withSession(req, sid, csrf)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		assert.Equal(t, http.StatusBadRequest, rec.Code, "case %d", i)
	}

	req := httptest.NewRequest(http.MethodPost, "/api/channels", bytes.NewReader([]byte(
		base+`,"auto_disable":{"enabled":true,"threshold":4,"latency_seconds":2.5,"status_codes":[429,503],"keywords":["quota"]}}`)))
	req.Header.Set("Content-Type", "application/json")
	withSession(req, sid, csrf)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	require.Equal(t, http.StatusCreated, rec.Code)
	assert.True(t, gjson.Get(rec.Body.String(), "data.auto_disable.enabled").Bool())
	assert.Equal(t, int64(4), gjson.Get(rec.Body.String(), "data.auto_disable.threshold").Int())
	assert.InDelta(t, 2.5, gjson.Get(rec.Body.String(), "data.auto_disable.latency_seconds").Float(), 1e-9)
	assert.Equal(t, "quota", gjson.Get(rec.Body.String(), "data.auto_disable.keywords.0").String())
}

func TestChannelProxy_ValidationAndNeverReturned(t *testing.T) {
	h, _, _, sessions := newChannelHandlerFixture(t)
	router, sid, csrf := adminRouter(t, h, sessions)

	base := `{"name":"proxy-channel","type":"openai","base_url":"https://u.example.com/v1","keys":[{"key":"sk-12345678"}],"models":["m"]`
	for _, bad := range []string{
		base + `,"proxy_url":"ftp://127.0.0.1:21"}`,
		base + `,"proxy_url":"socks5://"}`,
		base + `,"proxy_url":"not a url"}`,
	} {
		req := httptest.NewRequest(http.MethodPost, "/api/channels", bytes.NewReader([]byte(bad)))
		req.Header.Set("Content-Type", "application/json")
		withSession(req, sid, csrf)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		assert.Equal(t, http.StatusBadRequest, rec.Code)
	}

	req := httptest.NewRequest(http.MethodPost, "/api/channels", bytes.NewReader([]byte(
		base+`,"proxy_url":"socks5://user:pass@127.0.0.1:1080"}`)))
	req.Header.Set("Content-Type", "application/json")
	withSession(req, sid, csrf)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	require.Equal(t, http.StatusCreated, rec.Code)
	assert.True(t, gjson.Get(rec.Body.String(), "data.proxy_configured").Bool())
	assert.NotContains(t, rec.Body.String(), "127.0.0.1:1080", "proxy URL must never be returned")
	assert.NotContains(t, rec.Body.String(), "user:pass")
}

func TestChannelCreate_MappingAliasOutsideModels(t *testing.T) {
	t.Parallel()
	h, _, _, sessions := newChannelHandlerFixture(t)
	router, sid, csrf := adminRouter(t, h, sessions)

	body := `{"name":"alias-channel","type":"openai","base_url":"https://u.example.com/v1","keys":[{"key":"sk-12345678"}],` +
		`"models":["autoclaw-cn/zai_glm-x-preview"],` +
		`"model_mapping":{"autoclaw-cn/zai_glm-5.4":"autoclaw-cn/zai_glm-x-preview"}}`
	req := withSession(httptest.NewRequest(http.MethodPost, "/api/channels", bytes.NewReader([]byte(body))), sid, csrf)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	assert.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())

	blank := `{"name":"alias-blank","type":"openai","base_url":"https://u.example.com/v1","keys":[{"key":"sk-12345678"}],` +
		`"models":["m"],"model_mapping":{"alias":"  "}}`
	req = withSession(httptest.NewRequest(http.MethodPost, "/api/channels", bytes.NewReader([]byte(blank))), sid, csrf)
	req.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
}

// The documented limit is characters, not bytes: a Chinese label or keyword
// must not be rejected just because UTF-8 makes it three times longer.
func TestValidateKeys_LabelLengthCountsRunes(t *testing.T) {
	t.Parallel()

	keys := []channelKeyInput{{Label: strings.Repeat("主", 128), Key: "sk-12345678"}}
	require.NoError(t, validateKeys(keys, nil), "128 runes is 384 bytes and must still pass")

	keys[0].Label = strings.Repeat("主", 129)
	assert.Error(t, validateKeys(keys, nil))
}

func TestValidateKeyPolicy_KeywordLengthCountsRunes(t *testing.T) {
	t.Parallel()

	p := channel.KeyPolicy{
		Strategy: channel.KeyStrategyRoundRobin,
		AutoDisable: channel.KeyAutoDisable{
			Enabled:   true,
			Threshold: 3,
			Keywords:  []string{strings.Repeat("密钥", 64)},
		},
	}
	require.NoError(t, validateKeyPolicy(p), "128 runes is 384 bytes and must still pass")

	p.AutoDisable.Keywords = []string{strings.Repeat("密钥", 65)}
	assert.Error(t, validateKeyPolicy(p))
}

// A partial key_policy must be validated after defaults are filled in, not
// before: omitting auto_disable is documented as "use the defaults".
func TestChannelUpdate_PartialKeyPolicyAppliesDefaults(t *testing.T) {
	h, store, _, sessions := newChannelHandlerFixture(t)
	created, err := store.CreateChannel(context.Background(), channel.CreateParams{
		OwnerID: 1, Name: "partial-policy", Type: "openai", BaseURL: "https://up.example.com/v1",
		Keys: []channel.KeyChange{{KeyEncrypted: []byte("x")}}, Models: []string{"gpt-4o"}, Status: channel.StatusEnabled,
	})
	require.NoError(t, err)

	router, sid, csrf := adminRouter(t, h, sessions)
	req := withSession(httptest.NewRequest(http.MethodPut, "/api/channels/"+itoa64(created.ID),
		bytes.NewReader([]byte(`{"key_policy":{"strategy":"least_used"}}`))), sid, csrf)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	body := rec.Body.Bytes()
	assert.Equal(t, "least_used", gjson.GetBytes(body, "data.key_policy.strategy").String())
	assert.Equal(t, int64(3), gjson.GetBytes(body, "data.key_policy.auto_disable.threshold").Int())
	assert.JSONEq(t, `[401,403]`, gjson.GetBytes(body, "data.key_policy.auto_disable.status_codes").Raw)
}

// A concurrent edit can remove a key between the handler's read and its write;
// that is a conflict, not a server error.
func TestChannelUpdate_StaleKeyIDIsConflict(t *testing.T) {
	h, store, _, sessions := newChannelHandlerFixture(t)
	created, err := store.CreateChannel(context.Background(), channel.CreateParams{
		OwnerID: 1, Name: "stale-key", Type: "openai", BaseURL: "https://up.example.com/v1",
		Keys: []channel.KeyChange{{KeyEncrypted: []byte("x")}}, Models: []string{"gpt-4o"}, Status: channel.StatusEnabled,
	})
	require.NoError(t, err)
	store.updateErr = channel.ErrKeyNotFound

	router, sid, csrf := adminRouter(t, h, sessions)
	req := withSession(httptest.NewRequest(http.MethodPut, "/api/channels/"+itoa64(created.ID),
		bytes.NewReader([]byte(`{"keys":[{"id":`+itoa64(created.Keys[0].ID)+`,"label":"gone"}]}`))), sid, csrf)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
	assert.Equal(t, "key_not_found", gjson.GetBytes(rec.Body.Bytes(), "error.code").String())
}

// An explicit api_key must not let a foreign key_id skip ownership validation.
func TestFetchModels_ExplicitAPIKeyStillValidatesKeyID(t *testing.T) {
	h, store, _, sessions := newChannelHandlerFixture(t)
	created, err := store.CreateChannel(context.Background(), channel.CreateParams{
		OwnerID: 1, Name: "probe-keyid", Type: "openai", BaseURL: "https://up.example.com/v1",
		Keys: []channel.KeyChange{{KeyEncrypted: []byte("x")}}, Models: []string{"gpt-4o"}, Status: channel.StatusEnabled,
	})
	require.NoError(t, err)

	router, sid, csrf := adminRouter(t, h, sessions)
	body := `{"type":"openai","base_url":"https://up.example.com/v1","api_key":"sk-explicit-12345678","channel_id":` +
		itoa64(created.ID) + `,"key_id":999999}`
	req := withSession(httptest.NewRequest(http.MethodPost, "/api/channels/fetch-models",
		bytes.NewReader([]byte(body))), sid, csrf)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	assert.Contains(t, gjson.GetBytes(rec.Body.Bytes(), "error.message").String(), "key_id does not belong to this channel")
}

// Normalize repairs an unknown strategy, so validation must look at the raw
// value or a typo would be accepted and silently stored as round_robin.
func TestChannelUpdate_UnknownStrategyIsRejected(t *testing.T) {
	h, store, _, sessions := newChannelHandlerFixture(t)
	created, err := store.CreateChannel(context.Background(), channel.CreateParams{
		OwnerID: 1, Name: "bad-strategy", Type: "openai", BaseURL: "https://up.example.com/v1",
		Keys: []channel.KeyChange{{KeyEncrypted: []byte("x")}}, Models: []string{"gpt-4o"}, Status: channel.StatusEnabled,
	})
	require.NoError(t, err)

	router, sid, csrf := adminRouter(t, h, sessions)
	for _, body := range []string{
		`{"key_policy":{"strategy":"typo"}}`,
		`{"key_policy":{"strategy":"round_robin","cooldown_minutes":-1}}`,
		`{"key_policy":{"strategy":"round_robin","auto_disable":{"threshold":-5}}}`,
	} {
		req := withSession(httptest.NewRequest(http.MethodPut, "/api/channels/"+itoa64(created.ID),
			bytes.NewReader([]byte(body))), sid, csrf)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		assert.Equal(t, http.StatusBadRequest, rec.Code, "body %s must be rejected, got %s", body, rec.Body.String())
	}
}
