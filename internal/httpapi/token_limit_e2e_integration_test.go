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

// TestTokenDailyLimitEndToEndWithPostgres drives create → list → patch through
// the real router, session middleware and PostgreSQL store, proving the new
// column survives the whole path.
func TestTokenDailyLimitEndToEndWithPostgres(t *testing.T) {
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
	admin := seedE2EUser(t, store, "limit-admin", "limit-admin@example.com", auth.RoleAdmin)

	sessions := auth.NewSessionManager(&memSessions{items: map[string]*auth.Session{}}, []byte("sec"), time.Hour)
	sid, sess, err := sessions.NewSession(ctx, admin)
	require.NoError(t, err)

	gw := httptest.NewServer(NewRouter(RouterConfig{
		Health:            &HealthHandler{DB: store, Redis: okPinger{}, CacheAge: func() time.Duration { return 0 }, Version: "e2e", StartedAt: time.Now()},
		Auth:              &AuthHandler{Users: store, Session: sessions},
		AI:                &AIHandler{Models: store, Relay: relay.New(relay.Config{Logger: logger})},
		Token:             &TokenHandler{Tokens: store},
		SessionMiddleware: SessionMiddleware(sessions, store),
		TokenMiddleware:   AuthMiddleware(auth.NewAuthenticator(store)),
		PublicOrigin:      "https://gw.example.com",
	}))
	t.Cleanup(gw.Close)

	// do issues a request and returns the status plus the decoded data
	// envelope. It closes the body itself so no caller can leak one; reading
	// in the helper also keeps bodyclose satisfied without suppressing it.
	do := func(t *testing.T, method, path, body, csrf string) (int, map[string]any) {
		t.Helper()
		var reader io.Reader
		if body != "" {
			reader = strings.NewReader(body)
		}
		req, err := http.NewRequest(method, gw.URL+path, reader)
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
		defer func() { _ = resp.Body.Close() }()

		raw, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		var payload struct {
			Success bool           `json:"success"`
			Data    map[string]any `json:"data"`
		}
		require.NoError(t, json.Unmarshal(raw, &payload), "%s", raw)
		return resp.StatusCode, payload.Data
	}

	// Create with a limit.
	status, created := do(t, http.MethodPost, "/api/tokens", `{"name":"limited","daily_token_limit":25000}`, sess.CSRFToken)
	require.Equal(t, http.StatusCreated, status)
	id := int64(created["id"].(float64))
	assert.EqualValues(t, 25000, created["daily_token_limit"])

	// List reflects it.
	status, listed := do(t, http.MethodGet, "/api/tokens", "", "")
	require.Equal(t, http.StatusOK, status)
	items := listed["items"].([]any)
	require.Len(t, items, 1)
	assert.EqualValues(t, 25000, items[0].(map[string]any)["daily_token_limit"])

	// Patch raises it.
	status, patched := do(t, http.MethodPatch, "/api/tokens/"+itoa64(id), `{"daily_token_limit":50000}`, sess.CSRFToken)
	require.Equal(t, http.StatusOK, status)
	assert.EqualValues(t, 50000, patched["daily_token_limit"])

	// Patch to zero clears the ceiling (unlimited).
	status, cleared := do(t, http.MethodPatch, "/api/tokens/"+itoa64(id), `{"daily_token_limit":0}`, sess.CSRFToken)
	require.Equal(t, http.StatusOK, status)
	assert.EqualValues(t, 0, cleared["daily_token_limit"])

	// The audit trail records both limit changes.
	var count int
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT count(*) FROM audit_logs WHERE action = 'token.limit'`).Scan(&count))
	assert.Equal(t, 2, count)
}
