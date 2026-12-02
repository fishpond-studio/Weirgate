package httpapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fishpond-studio/Weirgate/internal/auth"
	"github.com/fishpond-studio/Weirgate/internal/relay"
	"github.com/fishpond-studio/Weirgate/internal/store/postgres"
	"github.com/fishpond-studio/Weirgate/migrations"
)

// TestNotifySettingsEndToEndWithPostgres exercises GET/PUT through the real
// router, session middleware, CSRF check, and PostgreSQL store.
func TestNotifySettingsEndToEndWithPostgres(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test skipped in -short mode")
	}
	dsn := os.Getenv("WEIRGATE_TEST_DB_DSN")
	if dsn == "" {
		t.Skip("WEIRGATE_TEST_DB_DSN not set")
	}

	db, err := sql.Open("pgx", dsn)
	require.NoError(t, err)
	db.SetMaxOpenConns(1)
	ctx := context.Background()

	var schema string
	require.NoError(t, db.QueryRowContext(ctx, `SELECT 'test_' || replace(gen_random_uuid()::text, '-', '')`).Scan(&schema))
	_, err = db.ExecContext(ctx, `CREATE SCHEMA `+schema)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `SET search_path TO `+schema)
	require.NoError(t, err)
	t.Cleanup(func() {
		_, _ = db.ExecContext(context.Background(), `SET search_path TO public`)
		_, _ = db.ExecContext(context.Background(), `DROP SCHEMA `+schema+` CASCADE`)
		_ = db.Close()
	})
	require.NoError(t, postgres.Migrate(ctx, db, migrations.FS()))

	store := postgres.NewStore(db)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	admin := seedE2EUser(t, store, "notify-admin", "notify-admin@example.com", auth.RoleAdmin)
	regular := seedE2EUser(t, store, "notify-user", "notify-user@example.com", auth.RoleUser)

	sessions := auth.NewSessionManager(&memSessions{items: map[string]*auth.Session{}}, []byte("sec"), time.Hour)
	adminSid, adminSess, err := sessions.NewSession(ctx, admin)
	require.NoError(t, err)
	userSid, userSess, err := sessions.NewSession(ctx, regular)
	require.NoError(t, err)

	gw := httptest.NewServer(NewRouter(RouterConfig{
		Health:            &HealthHandler{DB: store, Redis: okPinger{}, CacheAge: func() time.Duration { return 0 }, Version: "e2e", StartedAt: time.Now()},
		Auth:              &AuthHandler{Users: store, Session: sessions},
		AI:                &AIHandler{Models: store, Relay: relay.New(relay.Config{Logger: logger})},
		Notify:            &NotifySettingsHandler{Settings: store},
		SessionMiddleware: SessionMiddleware(sessions, store),
		TokenMiddleware:   AuthMiddleware(auth.NewAuthenticator(store)),
		PublicOrigin:      "https://gw.example.com",
	}))
	t.Cleanup(gw.Close)

	do := func(method, body, sid, csrf string) *http.Response {
		var reader io.Reader
		if body != "" {
			reader = strings.NewReader(body)
		}
		req, err := http.NewRequest(method, gw.URL+"/api/notify-settings", reader)
		require.NoError(t, err)
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		req.Header.Set("Origin", "https://gw.example.com")
		req.AddCookie(&http.Cookie{Name: sessionCookie, Value: sid})
		if csrf != "" {
			req.Header.Set("X-CSRF-Token", csrf)
			req.AddCookie(&http.Cookie{Name: "weirgate_csrf", Value: csrf})
		}
		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		return resp
	}

	// Empty list renders as [] not null.
	resp := do(http.MethodGet, "", adminSid, "")
	require.Equal(t, http.StatusOK, resp.StatusCode)
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	assert.Contains(t, string(body), `"items":[]`)

	// Non-admin is rejected before touching the store.
	resp = do(http.MethodGet, "", userSid, "")
	assert.Equal(t, http.StatusForbidden, resp.StatusCode)
	resp.Body.Close()

	resp = do(http.MethodPut,
		`{"scene":"error_rate","channel":"feishu","enabled":true,"config":{"threshold":0.1}}`,
		userSid, userSess.CSRFToken)
	assert.Equal(t, http.StatusForbidden, resp.StatusCode)
	resp.Body.Close()

	// Admin creates a row; the response echoes it with a server-assigned id.
	resp = do(http.MethodPut,
		`{"scene":"error_rate","channel":"feishu","enabled":true,"config":{"threshold":0.1}}`,
		adminSid, adminSess.CSRFToken)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	var created struct {
		Success bool `json:"success"`
		Data    struct {
			ID      int64           `json:"id"`
			Scene   string          `json:"scene"`
			Channel string          `json:"channel"`
			Enabled bool            `json:"enabled"`
			Config  json.RawMessage `json:"config"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(body, &created))
	require.True(t, created.Success)
	require.NotZero(t, created.Data.ID)
	assert.Equal(t, "error_rate", created.Data.Scene)
	assert.JSONEq(t, `{"threshold":0.1}`, string(created.Data.Config))
	firstID := created.Data.ID

	// Upserting the same (scene, channel) updates in place and keeps the id.
	resp = do(http.MethodPut,
		`{"scene":"error_rate","channel":"feishu","enabled":false,"config":{"threshold":0.25}}`,
		adminSid, adminSess.CSRFToken)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	require.NoError(t, json.Unmarshal(body, &created))
	assert.Equal(t, firstID, created.Data.ID)
	assert.False(t, created.Data.Enabled)

	// The list reflects the update.
	resp = do(http.MethodGet, "", adminSid, "")
	require.Equal(t, http.StatusOK, resp.StatusCode)
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	var listed struct {
		Data struct {
			Items []struct {
				ID      int64           `json:"id"`
				Enabled bool            `json:"enabled"`
				Config  json.RawMessage `json:"config"`
			} `json:"items"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(body, &listed))
	require.Len(t, listed.Data.Items, 1)
	assert.Equal(t, firstID, listed.Data.Items[0].ID)
	assert.False(t, listed.Data.Items[0].Enabled)
	assert.JSONEq(t, `{"threshold":0.25}`, string(listed.Data.Items[0].Config))

	// The write landed in audit_logs with the documented object identity.
	var action, objectType, objectID string
	require.NoError(t, db.QueryRowContext(ctx, `
SELECT action, object_type, object_id FROM audit_logs
WHERE object_type = 'notify_setting' ORDER BY id DESC LIMIT 1`).Scan(&action, &objectType, &objectID))
	assert.Equal(t, "notify_setting.update", action)
	assert.Equal(t, "error_rate:feishu", objectID)

	// Invalid pair is rejected by the handler with 400 and writes nothing.
	resp = do(http.MethodPut,
		`{"scene":"weekly_digest","channel":"slack","enabled":true,"config":{}}`,
		adminSid, adminSess.CSRFToken)
	assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
	resp.Body.Close()

	var count int
	require.NoError(t, db.QueryRowContext(ctx, `SELECT count(*) FROM notify_settings`).Scan(&count))
	assert.Equal(t, 1, count)
}

func seedE2EUser(t *testing.T, store *postgres.Store, subject, email string, role int) *auth.User {
	t.Helper()
	u, _, err := store.UpsertOIDCUser(context.Background(), auth.OIDCIdentity{
		Issuer: "https://idp.test", Subject: subject, Email: email, EmailVerified: true, Name: subject,
	})
	require.NoError(t, err)
	require.NoError(t, store.SetUserRole(context.Background(), u.ID, role))
	return u
}
