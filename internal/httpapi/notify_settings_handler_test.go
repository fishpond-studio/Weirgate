package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/fishpond-studio/Weirgate/internal/auth"
	"github.com/fishpond-studio/Weirgate/internal/channel"
	"github.com/fishpond-studio/Weirgate/internal/notify"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// --- fake ------------------------------------------------------------------

type fakeNotifySettings struct {
	rows      map[string]notify.Setting
	audits    []channel.AuditEntry
	listErr   error
	upsertErr error
	lastUser  int64
}

func newFakeNotifySettings() *fakeNotifySettings {
	return &fakeNotifySettings{rows: map[string]notify.Setting{}}
}

func notifyKey(scene notify.Scene, ch notify.Channel) string {
	return string(scene) + ":" + string(ch)
}

func (f *fakeNotifySettings) seed(s notify.Setting) notify.Setting {
	if s.UpdatedAt.IsZero() {
		s.UpdatedAt = time.Now()
	}
	if s.ID == 0 {
		s.ID = int64(len(f.rows) + 1)
	}
	f.rows[notifyKey(s.Scene, s.Channel)] = s
	return s
}

func (f *fakeNotifySettings) ListNotifySettings(context.Context) ([]notify.Setting, error) {
	if f.listErr != nil {
		return nil, f.listErr
	}
	out := make([]notify.Setting, 0, len(f.rows))
	for _, s := range f.rows {
		out = append(out, s)
	}
	return out, nil
}

func (f *fakeNotifySettings) UpsertNotifySettingWithAudit(_ context.Context, s notify.Setting, userID int64, audit channel.AuditEntry) (notify.Setting, error) {
	if f.upsertErr != nil {
		return notify.Setting{}, f.upsertErr
	}
	if existing, ok := f.rows[notifyKey(s.Scene, s.Channel)]; ok {
		s.ID = existing.ID
	}
	s = f.seed(s)
	s.UpdatedBy = &userID
	f.audits = append(f.audits, audit)
	f.lastUser = userID
	return s, nil
}

// --- fixture ---------------------------------------------------------------

func newNotifyFixture(t *testing.T) (*NotifySettingsHandler, *fakeNotifySettings, *auth.SessionManager) {
	t.Helper()
	settings := newFakeNotifySettings()
	handler := &NotifySettingsHandler{Settings: settings}
	sessions := auth.NewSessionManager(&memSessions{items: map[string]*auth.Session{}}, []byte("k"), time.Hour)
	return handler, settings, sessions
}

func notifyRouter(t *testing.T, h *NotifySettingsHandler, sessions *auth.SessionManager, u *auth.User) (http.Handler, string, string) {
	t.Helper()
	sessionID, sess, err := sessions.NewSession(context.Background(), u)
	require.NoError(t, err)

	mux := http.NewServeMux()
	h.RegisterRoutes(mux)
	router := SessionMiddleware(sessions, lookupFor(u))(CSRFMiddleware("https://gw.example.com")(mux))
	return router, sessionID, sess.CSRFToken
}

func notifyAdmin(t *testing.T, h *NotifySettingsHandler, sessions *auth.SessionManager) (http.Handler, string, string) {
	t.Helper()
	return notifyRouter(t, h, sessions, &auth.User{ID: 1, Name: "admin", Role: auth.RoleAdmin})
}

func notifyUser(t *testing.T, h *NotifySettingsHandler, sessions *auth.SessionManager) (http.Handler, string, string) {
	t.Helper()
	return notifyRouter(t, h, sessions, &auth.User{ID: 2, Name: "user", Role: auth.RoleUser})
}

// --- tests -----------------------------------------------------------------

func TestNotifySettingsList_AdminOnly(t *testing.T) {
	h, settings, sessions := newNotifyFixture(t)
	by := int64(1)
	settings.seed(notify.Setting{Scene: notify.SceneErrorRate, Channel: notify.ChannelFeishu,
		Enabled: true, Config: json.RawMessage(`{"threshold":0.1}`), UpdatedBy: &by})

	userRouter, userSid, userCsrf := notifyUser(t, h, sessions)
	rec := doTokenRequest(t, userRouter, "GET", "/api/notify-settings", "", userSid, userCsrf)
	assert.Equal(t, http.StatusForbidden, rec.Code)

	adminRouter, sid, csrf := notifyAdmin(t, h, sessions)
	rec = doTokenRequest(t, adminRouter, "GET", "/api/notify-settings", "", sid, csrf)
	require.Equal(t, http.StatusOK, rec.Code)

	data := decodeData(t, rec)
	items := data["items"].([]any)
	require.Len(t, items, 1)
	item := items[0].(map[string]any)
	assert.Equal(t, "error_rate", item["scene"])
	assert.Equal(t, "feishu", item["channel"])
	assert.Equal(t, true, item["enabled"])
	assert.Equal(t, map[string]any{"threshold": 0.1}, item["config"])
	assert.NotEmpty(t, item["updated_at"])
	assert.NotZero(t, item["id"])
	assert.EqualValues(t, 1, item["updated_by"])
}

func TestNotifySettingsList_NullUpdatedByWhenNeverWritten(t *testing.T) {
	h, settings, sessions := newNotifyFixture(t)
	settings.seed(notify.Setting{Scene: notify.SceneUsageDaily, Channel: notify.ChannelSlack,
		Enabled: true, Config: json.RawMessage(`{}`)})
	router, sid, csrf := notifyAdmin(t, h, sessions)

	rec := doTokenRequest(t, router, "GET", "/api/notify-settings", "", sid, csrf)
	require.Equal(t, http.StatusOK, rec.Code)
	item := decodeData(t, rec)["items"].([]any)[0].(map[string]any)
	assert.Nil(t, item["updated_by"], "a row nobody has written reports null")
}

func TestNotifySettingsUpsert_RejectsOversizedConfig(t *testing.T) {
	h, settings, sessions := newNotifyFixture(t)
	router, sid, csrf := notifyAdmin(t, h, sessions)

	big := `{"pad":"` + strings.Repeat("x", notify.MaxConfigBytes) + `"}`
	rec := doTokenRequest(t, router, "PUT", "/api/notify-settings",
		`{"scene":"error_rate","channel":"feishu","enabled":true,"config":`+big+`}`, sid, csrf)
	assert.Equal(t, http.StatusBadRequest, rec.Code)
	assert.Empty(t, settings.audits)
	assert.Empty(t, settings.rows)
}

func TestNotifySettingsList_EmptyIsArrayNotNull(t *testing.T) {
	h, _, sessions := newNotifyFixture(t)
	router, sid, csrf := notifyAdmin(t, h, sessions)

	rec := doTokenRequest(t, router, "GET", "/api/notify-settings", "", sid, csrf)
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Contains(t, rec.Body.String(), `"items":[]`)
}

func TestNotifySettingsList_StoreFailure(t *testing.T) {
	h, settings, sessions := newNotifyFixture(t)
	settings.listErr = context.DeadlineExceeded
	router, sid, csrf := notifyAdmin(t, h, sessions)

	rec := doTokenRequest(t, router, "GET", "/api/notify-settings", "", sid, csrf)
	assert.Equal(t, http.StatusInternalServerError, rec.Code)
}

func TestNotifySettingsUpsert_WritesAuditAndEchoesRow(t *testing.T) {
	h, settings, sessions := newNotifyFixture(t)
	router, sid, csrf := notifyAdmin(t, h, sessions)

	rec := doTokenRequest(t, router, "PUT", "/api/notify-settings",
		`{"scene":"error_rate","channel":"feishu","enabled":true,"config":{"threshold":0.1}}`, sid, csrf)
	require.Equal(t, http.StatusOK, rec.Code)

	data := decodeData(t, rec)
	assert.Equal(t, "error_rate", data["scene"])
	assert.Equal(t, "feishu", data["channel"])
	assert.Equal(t, true, data["enabled"])
	assert.Equal(t, map[string]any{"threshold": 0.1}, data["config"])
	assert.NotZero(t, data["id"])

	require.Len(t, settings.audits, 1)
	assert.Equal(t, "notify_setting.update", settings.audits[0].Action)
	assert.EqualValues(t, 1, settings.audits[0].ActorUserID)
	assert.EqualValues(t, 1, settings.lastUser)
}

func TestNotifySettingsUpsert_UpdateKeepsID(t *testing.T) {
	h, settings, sessions := newNotifyFixture(t)
	settings.seed(notify.Setting{ID: 42, Scene: notify.SceneErrorRate, Channel: notify.ChannelFeishu,
		Enabled: true, Config: json.RawMessage(`{"threshold":0.1}`)})
	router, sid, csrf := notifyAdmin(t, h, sessions)

	rec := doTokenRequest(t, router, "PUT", "/api/notify-settings",
		`{"scene":"error_rate","channel":"feishu","enabled":false,"config":{"threshold":0.2}}`, sid, csrf)
	require.Equal(t, http.StatusOK, rec.Code)

	data := decodeData(t, rec)
	assert.EqualValues(t, 42, data["id"])
	assert.Equal(t, false, data["enabled"])
}

func TestNotifySettingsUpsert_IgnoresClientSuppliedID(t *testing.T) {
	h, _, sessions := newNotifyFixture(t)
	router, sid, csrf := notifyAdmin(t, h, sessions)

	rec := doTokenRequest(t, router, "PUT", "/api/notify-settings",
		`{"id":999,"scene":"usage_daily","channel":"slack","enabled":true,"config":{}}`, sid, csrf)
	require.Equal(t, http.StatusOK, rec.Code)

	data := decodeData(t, rec)
	assert.NotEqualValues(t, 999, data["id"], "id is read-only")
	assert.NotZero(t, data["id"])
}

func TestNotifySettingsUpsert_Validation(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{"missing scene", `{"channel":"feishu","enabled":true,"config":{}}`},
		{"missing channel", `{"scene":"error_rate","enabled":true,"config":{}}`},
		{"missing enabled", `{"scene":"error_rate","channel":"feishu","config":{}}`},
		{"null enabled", `{"scene":"error_rate","channel":"feishu","enabled":null,"config":{}}`},
		{"unknown scene", `{"scene":"weekly_digest","channel":"feishu","enabled":true,"config":{}}`},
		{"unknown channel", `{"scene":"error_rate","channel":"email","enabled":true,"config":{}}`},
		{"missing config", `{"scene":"error_rate","channel":"feishu","enabled":true}`},
		{"null config", `{"scene":"error_rate","channel":"feishu","enabled":true,"config":null}`},
		{"array config", `{"scene":"error_rate","channel":"feishu","enabled":true,"config":[1,2]}`},
		{"scalar config", `{"scene":"error_rate","channel":"feishu","enabled":true,"config":5}`},
		{"malformed JSON", `{"scene":`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h, settings, sessions := newNotifyFixture(t)
			router, sid, csrf := notifyAdmin(t, h, sessions)

			rec := doTokenRequest(t, router, "PUT", "/api/notify-settings", tc.body, sid, csrf)
			assert.Equal(t, http.StatusBadRequest, rec.Code)
			assert.Empty(t, settings.audits, "a rejected write must not be audited")
			assert.Empty(t, settings.rows)
		})
	}
}

func TestNotifySettingsUpsert_StoreFailure(t *testing.T) {
	h, settings, sessions := newNotifyFixture(t)
	settings.upsertErr = context.DeadlineExceeded
	router, sid, csrf := notifyAdmin(t, h, sessions)

	rec := doTokenRequest(t, router, "PUT", "/api/notify-settings",
		`{"scene":"error_rate","channel":"feishu","enabled":true,"config":{}}`, sid, csrf)
	assert.Equal(t, http.StatusInternalServerError, rec.Code)
}

func TestNotifySettingsEndpoints_RequireSession(t *testing.T) {
	h, _, sessions := newNotifyFixture(t)
	router, _, _ := notifyAdmin(t, h, sessions)

	rec := doTokenRequest(t, router, "GET", "/api/notify-settings", "", "", "")
	assert.Equal(t, http.StatusUnauthorized, rec.Code)
	rec = doTokenRequest(t, router, "PUT", "/api/notify-settings",
		`{"scene":"error_rate","channel":"feishu","enabled":true,"config":{}}`, "", "")
	assert.Equal(t, http.StatusUnauthorized, rec.Code)
}

func TestNotifySettingsWrite_RequiresCSRF(t *testing.T) {
	h, settings, sessions := newNotifyFixture(t)
	router, sid, _ := notifyAdmin(t, h, sessions)

	rec := doTokenRequest(t, router, "PUT", "/api/notify-settings",
		`{"scene":"error_rate","channel":"feishu","enabled":true,"config":{}}`, sid, "")
	assert.Equal(t, http.StatusForbidden, rec.Code)
	assert.Empty(t, settings.audits)
}

func TestNotifySettingsWrite_ForbiddenForNonAdmin(t *testing.T) {
	h, settings, sessions := newNotifyFixture(t)
	router, sid, csrf := notifyUser(t, h, sessions)

	rec := doTokenRequest(t, router, "PUT", "/api/notify-settings",
		`{"scene":"error_rate","channel":"feishu","enabled":true,"config":{}}`, sid, csrf)
	assert.Equal(t, http.StatusForbidden, rec.Code)
	assert.Empty(t, settings.audits)
	assert.Empty(t, settings.rows)
}
