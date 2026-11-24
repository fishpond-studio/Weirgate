package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sort"
	"testing"
	"time"

	"github.com/fishpond-studio/Weirgate/internal/auth"
	"github.com/fishpond-studio/Weirgate/internal/channel"
	"github.com/fishpond-studio/Weirgate/internal/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// --- fakes -----------------------------------------------------------------

type fakeSettings struct {
	rows      map[string]config.SettingRow
	audits    []channel.AuditEntry
	listErr   error
	upsertErr error
	lastKey   string
	lastValue json.RawMessage
	lastUser  int64
}

func newFakeSettings() *fakeSettings {
	return &fakeSettings{rows: map[string]config.SettingRow{}}
}

func (f *fakeSettings) seed(key, value string, updatedBy *int64) {
	f.rows[key] = config.SettingRow{
		Key: key, Value: json.RawMessage(value), UpdatedAt: time.Now(), UpdatedBy: updatedBy,
	}
}

func (f *fakeSettings) ListSettings(context.Context) ([]config.SettingRow, error) {
	if f.listErr != nil {
		return nil, f.listErr
	}
	keys := make([]string, 0, len(f.rows))
	for k := range f.rows {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]config.SettingRow, 0, len(keys))
	for _, k := range keys {
		out = append(out, f.rows[k])
	}
	return out, nil
}

func (f *fakeSettings) UpsertSettingWithAudit(_ context.Context, key string, value json.RawMessage, userID int64, audit channel.AuditEntry) error {
	if f.upsertErr != nil {
		return f.upsertErr
	}
	f.seed(key, string(value), &userID)
	f.audits = append(f.audits, audit)
	f.lastKey = key
	f.lastValue = value
	f.lastUser = userID
	return nil
}

type fakeSettingsConfig struct {
	validateErr error
	reloadErr   error
	reloads     int
}

func (f *fakeSettingsConfig) ValidateUpdate(string, json.RawMessage) error { return f.validateErr }

func (f *fakeSettingsConfig) Reload(context.Context) error {
	f.reloads++
	return f.reloadErr
}

// --- helpers ---------------------------------------------------------------

func newSettingsFixture(t *testing.T) (*SettingsHandler, *fakeSettings, *fakeSettingsConfig, *auth.SessionManager) {
	t.Helper()
	settings := newFakeSettings()
	cfg := &fakeSettingsConfig{}
	handler := &SettingsHandler{Settings: settings, Config: cfg}
	sessions := auth.NewSessionManager(&memSessions{items: map[string]*auth.Session{}}, []byte("k"), time.Hour)
	return handler, settings, cfg, sessions
}

func settingsRouter(t *testing.T, h *SettingsHandler, sessions *auth.SessionManager, u *auth.User) (http.Handler, string, string) {
	t.Helper()
	sessionID, sess, err := sessions.NewSession(context.Background(), u)
	require.NoError(t, err)

	mux := http.NewServeMux()
	h.RegisterRoutes(mux)
	router := SessionMiddleware(sessions, lookupFor(u))(CSRFMiddleware("https://gw.example.com")(mux))
	return router, sessionID, sess.CSRFToken
}

func settingsAdmin(t *testing.T, h *SettingsHandler, sessions *auth.SessionManager) (http.Handler, string, string) {
	t.Helper()
	return settingsRouter(t, h, sessions, &auth.User{ID: 1, Name: "admin", Role: auth.RoleAdmin})
}

func settingsUser(t *testing.T, h *SettingsHandler, sessions *auth.SessionManager) (http.Handler, string, string) {
	t.Helper()
	return settingsRouter(t, h, sessions, &auth.User{ID: 2, Name: "user", Role: auth.RoleUser})
}

// --- tests -----------------------------------------------------------------

func TestSettingsList_AdminOnly(t *testing.T) {
	h, settings, _, sessions := newSettingsFixture(t)
	by := int64(1)
	settings.seed("relay.max_retries", `2`, &by)
	settings.seed("usage.retain_days", `90`, nil)

	userRouter, userSid, userCsrf := settingsUser(t, h, sessions)
	rec := doTokenRequest(t, userRouter, "GET", "/api/settings", "", userSid, userCsrf)
	assert.Equal(t, http.StatusForbidden, rec.Code)

	adminRouter, sid, csrf := settingsAdmin(t, h, sessions)
	rec = doTokenRequest(t, adminRouter, "GET", "/api/settings", "", sid, csrf)
	require.Equal(t, http.StatusOK, rec.Code)
	data := decodeData(t, rec)
	assert.EqualValues(t, 2, data["total"])
	items := data["items"].([]any)
	require.Len(t, items, 2)
	first := items[0].(map[string]any)
	assert.Equal(t, "relay.max_retries", first["key"])
	assert.EqualValues(t, 2, first["value"])
	assert.EqualValues(t, 1, first["updated_by"])
	assert.NotEmpty(t, first["updated_at"])
	second := items[1].(map[string]any)
	assert.Nil(t, second["updated_by"])
}

func TestSettingsUpdate_WritesAuditAndReloadsImmediately(t *testing.T) {
	h, settings, cfg, sessions := newSettingsFixture(t)
	router, sid, csrf := settingsAdmin(t, h, sessions)

	rec := doTokenRequest(t, router, "PUT", "/api/settings",
		`{"key":"relay.max_retries","value":3}`, sid, csrf)
	require.Equal(t, http.StatusOK, rec.Code)

	assert.Equal(t, "relay.max_retries", settings.lastKey)
	assert.JSONEq(t, `3`, string(settings.lastValue))
	assert.EqualValues(t, 1, settings.lastUser)
	require.Len(t, settings.audits, 1)
	assert.Equal(t, "setting.update", settings.audits[0].Action)
	assert.EqualValues(t, 1, settings.audits[0].ActorUserID)
	assert.Equal(t, 1, cfg.reloads, "PUT must reload the snapshot immediately")
}

func TestSettingsUpdate_UnknownKeyRejected(t *testing.T) {
	h, settings, cfg, sessions := newSettingsFixture(t)
	cfg.validateErr = config.ErrUnknownSetting
	router, sid, csrf := settingsAdmin(t, h, sessions)

	rec := doTokenRequest(t, router, "PUT", "/api/settings",
		`{"key":"some.future.key","value":true}`, sid, csrf)
	assert.Equal(t, http.StatusBadRequest, rec.Code)
	assert.Empty(t, settings.audits)
	assert.Zero(t, cfg.reloads)
}

func TestSettingsUpdate_InvalidValueRejected(t *testing.T) {
	h, settings, cfg, sessions := newSettingsFixture(t)
	cfg.validateErr = errors.New("relay.max_retries must be between 0 and 5")
	router, sid, csrf := settingsAdmin(t, h, sessions)

	rec := doTokenRequest(t, router, "PUT", "/api/settings",
		`{"key":"relay.max_retries","value":6}`, sid, csrf)
	assert.Equal(t, http.StatusBadRequest, rec.Code)
	assert.Contains(t, rec.Body.String(), "between 0 and 5")
	assert.Empty(t, settings.audits)
	assert.Zero(t, cfg.reloads)
}

func TestSettingsUpdate_Validation(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{"missing key", `{"value":2}`},
		{"missing value", `{"key":"relay.max_retries"}`},
		{"null value", `{"key":"relay.max_retries","value":null}`},
		{"malformed JSON", `{"key":`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h, settings, cfg, sessions := newSettingsFixture(t)
			router, sid, csrf := settingsAdmin(t, h, sessions)
			rec := doTokenRequest(t, router, "PUT", "/api/settings", tc.body, sid, csrf)
			assert.Equal(t, http.StatusBadRequest, rec.Code)
			assert.Empty(t, settings.audits)
			assert.Zero(t, cfg.reloads)
		})
	}
}

func TestSettingsUpdate_ReloadFailure(t *testing.T) {
	h, settings, cfg, sessions := newSettingsFixture(t)
	cfg.reloadErr = errors.New("db down")
	router, sid, csrf := settingsAdmin(t, h, sessions)

	rec := doTokenRequest(t, router, "PUT", "/api/settings",
		`{"key":"relay.max_retries","value":3}`, sid, csrf)
	assert.Equal(t, http.StatusInternalServerError, rec.Code)
	assert.Len(t, settings.audits, 1, "the write itself succeeded")
}

func TestSettingsUpdate_UpsertFailure(t *testing.T) {
	h, settings, cfg, sessions := newSettingsFixture(t)
	settings.upsertErr = errors.New("db down")
	router, sid, csrf := settingsAdmin(t, h, sessions)

	rec := doTokenRequest(t, router, "PUT", "/api/settings",
		`{"key":"relay.max_retries","value":3}`, sid, csrf)
	assert.Equal(t, http.StatusInternalServerError, rec.Code)
	assert.Zero(t, cfg.reloads)
}

func TestSettingsEndpoints_RequireSession(t *testing.T) {
	h, _, _, sessions := newSettingsFixture(t)
	router, _, _ := settingsAdmin(t, h, sessions)

	rec := doTokenRequest(t, router, "GET", "/api/settings", "", "", "")
	assert.Equal(t, http.StatusUnauthorized, rec.Code)
	rec = doTokenRequest(t, router, "PUT", "/api/settings",
		`{"key":"relay.max_retries","value":3}`, "", "")
	assert.Equal(t, http.StatusUnauthorized, rec.Code)
}

func TestSettingsWrite_RequiresCSRF(t *testing.T) {
	h, _, _, sessions := newSettingsFixture(t)
	router, sid, _ := settingsAdmin(t, h, sessions)

	rec := doTokenRequest(t, router, "PUT", "/api/settings",
		`{"key":"relay.max_retries","value":3}`, sid, "")
	assert.Equal(t, http.StatusForbidden, rec.Code)
}

func TestSettingsWrite_ForbiddenForNonAdmin(t *testing.T) {
	h, settings, cfg, sessions := newSettingsFixture(t)
	router, sid, csrf := settingsUser(t, h, sessions)

	rec := doTokenRequest(t, router, "PUT", "/api/settings",
		`{"key":"relay.max_retries","value":3}`, sid, csrf)
	assert.Equal(t, http.StatusForbidden, rec.Code)
	assert.Empty(t, settings.audits)
	assert.Zero(t, cfg.reloads)
}
