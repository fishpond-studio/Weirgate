package httpapi

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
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
	"github.com/tidwall/gjson"

	"github.com/fishpond-studio/Weirgate/internal/auth"
	"github.com/fishpond-studio/Weirgate/internal/channel"
	"github.com/fishpond-studio/Weirgate/internal/cryptox"
	"github.com/fishpond-studio/Weirgate/internal/relay"
	"github.com/fishpond-studio/Weirgate/internal/store/postgres"
	"github.com/fishpond-studio/Weirgate/internal/usage"
	"github.com/fishpond-studio/Weirgate/migrations"
)

// TestM5UsageEndToEnd exercises the full M5 acceptance path against a real
// PostgreSQL: relay -> async recorder -> usage_logs -> query APIs with
// permission scoping, plus hourly aggregation and rule snapshot supply.
func TestM5UsageEndToEnd(t *testing.T) {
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

	// Upstream: success on /ok model, HTTP 500 on /fail model.
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if strings.Contains(string(body), "fail-model") {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = io.WriteString(w, `{"error":{"message":"boom","type":"server_error"}}`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{
			"id":"chatcmpl-1","object":"chat.completion","model":"gpt-4o",
			"choices":[{"index":0,"message":{"role":"assistant","content":"pong"},"finish_reason":"stop"}],
			"usage":{"prompt_tokens":12,"completion_tokens":5,"total_tokens":17}
		}`)
	}))
	t.Cleanup(upstream.Close)

	alice, _, err := store.UpsertOIDCUser(ctx, auth.OIDCIdentity{
		Issuer: "https://idp.test", Subject: "alice", Email: "alice@example.com", EmailVerified: true, Name: "Alice",
	})
	require.NoError(t, err)
	require.NoError(t, store.SetUserRole(ctx, alice.ID, auth.RoleAdmin))
	bob, _, err := store.UpsertOIDCUser(ctx, auth.OIDCIdentity{
		Issuer: "https://idp.test", Subject: "bob", Email: "bob@example.com", EmailVerified: true, Name: "Bob",
	})
	require.NoError(t, err)

	alicePlain, aliceHash, err := cryptox.GenerateToken()
	require.NoError(t, err)
	_, err = store.CreateToken(ctx, alice.ID, aliceHash, "alice", nil)
	require.NoError(t, err)
	bobPlain, bobHash, err := cryptox.GenerateToken()
	require.NoError(t, err)
	_, err = store.CreateToken(ctx, bob.ID, bobHash, "bob", nil)
	require.NoError(t, err)

	cipher, err := cryptox.NewCipher(bytes.Repeat([]byte{0x22}, 32))
	require.NoError(t, err)
	encKey, err := cipher.Encrypt("sk-provider-secret-123456")
	require.NoError(t, err)
	chRec, err := store.CreateChannel(ctx, channel.CreateParams{
		OwnerID: alice.ID, Name: "m5-oa", Type: "openai", BaseURL: upstream.URL + "/v1",
		Keys: []channel.KeyChange{{KeyEncrypted: encKey}}, Models: []string{"ok-model", "fail-model"}, Priority: 10, Status: channel.StatusEnabled,
		Audit: channel.AuditEntry{ActorUserID: alice.ID, Action: "channel.create"},
	})
	require.NoError(t, err)

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	cacheMgr := channel.NewManager(store, cipher, logger)
	require.NoError(t, cacheMgr.Rebuild(ctx))

	recorder := usage.NewRecorder(store, usage.RecorderOptions{
		BatchSize:     func() int { return 2 },
		FlushInterval: func() time.Duration { return 50 * time.Millisecond },
		FallbackDir:   t.TempDir(),
		Logger:        logger,
	})
	recorderCtx, cancelRecorder := context.WithCancel(context.Background())
	recorderDone := make(chan struct{})
	go func() { defer close(recorderDone); recorder.Run(recorderCtx) }()
	t.Cleanup(func() { cancelRecorder(); <-recorderDone })

	rly := relay.New(relay.Config{
		Cache:    cacheMgr.Get,
		Recorder: usage.RelayRecorder{Recorder: recorder},
		Logger:   logger,
	})

	sessions := auth.NewSessionManager(&memSessions{items: map[string]*auth.Session{}}, []byte("sec"), time.Hour)
	aliceSID, _, err := sessions.NewSession(ctx, &auth.User{ID: alice.ID, Name: "Alice", Role: auth.RoleAdmin})
	require.NoError(t, err)
	bobSID, _, err := sessions.NewSession(ctx, &auth.User{ID: bob.ID, Name: "Bob", Role: auth.RoleUser})
	require.NoError(t, err)

	health := usage.NewHealthSnapshot(store, nil, nil, logger, nil)
	// Wrap with the RequestID middleware exactly as production does
	// (cmd/weirgate/main.go). Without it every usage row carries an empty
	// request_id, and because usage_logs dedupes on (request_id, created_at),
	// two requests finishing in the same microsecond collapse into one row --
	// the intermittent "expected 4, actual 3" in issue #28. The middleware
	// mints a distinct id per request, so the idempotency key can never collide.
	gw := httptest.NewServer(RequestID(NewRouter(RouterConfig{
		Health: &HealthHandler{DB: store, Redis: okPinger{}, CacheAge: cacheMgr.Age, Version: "m5", StartedAt: time.Now()},
		Auth:   &AuthHandler{Users: store, Session: sessions},
		AI:     &AIHandler{Models: store, Relay: rly},
		Channel: &ChannelHandler{
			Channels: store, Cipher: cipher, Decrypter: cipher, Tester: rly, Cache: cacheMgr, Models: store,
			Health: health,
		},
		Usage:             &UsageHandler{Usage: store},
		SessionMiddleware: SessionMiddleware(sessions, store),
		TokenMiddleware:   AuthMiddleware(auth.NewAuthenticator(store)),
		PublicOrigin:      "https://gw.example.com",
	})))
	t.Cleanup(gw.Close)

	chat := func(token, model string) int {
		req, _ := http.NewRequest(http.MethodPost, gw.URL+"/v1/chat/completions", strings.NewReader(
			fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":"hi"}]}`, model)))
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		return resp.StatusCode
	}

	// Alice: two successes; Bob: one success + one upstream failure.
	require.Equal(t, http.StatusOK, chat(alicePlain, "ok-model"))
	require.Equal(t, http.StatusOK, chat(alicePlain, "ok-model"))
	require.Equal(t, http.StatusOK, chat(bobPlain, "ok-model"))
	require.Equal(t, http.StatusBadGateway, chat(bobPlain, "fail-model"))

	// Wait for the async batches to land.
	deadline := time.Now().Add(10 * time.Second)
	var total int64
	for time.Now().Before(deadline) {
		require.NoError(t, db.QueryRowContext(ctx, `SELECT count(*) FROM usage_logs`).Scan(&total))
		if total == 4 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	require.Equal(t, int64(4), total, "every request must produce exactly one usage row")

	// The rows must be distinguishable by request id, not merely by timestamp:
	// the idempotency index is (request_id, created_at), so empty ids would let
	// two requests in the same microsecond collapse into one row (issue #28).
	var emptyIDs, distinctIDs int64
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT count(*) FILTER (WHERE request_id = ''), count(DISTINCT request_id) FROM usage_logs`).
		Scan(&emptyIDs, &distinctIDs))
	assert.Zero(t, emptyIDs, "usage rows must carry a request id")
	assert.EqualValues(t, 4, distinctIDs, "each request needs its own id")

	start := time.Now().UTC().Add(-time.Hour).Format(time.RFC3339)
	end := time.Now().UTC().Add(time.Hour).Format(time.RFC3339)

	apiGet := func(sid, path string) (int, string) {
		req, _ := http.NewRequest(http.MethodGet, gw.URL+path, nil)
		req.AddCookie(&http.Cookie{Name: sessionCookie, Value: sid})
		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		return resp.StatusCode, string(body)
	}

	// Admin summary sees all four requests and one error.
	status, body := apiGet(aliceSID, "/api/usage/summary?start="+start+"&end="+end+"&group_by=model")
	require.Equal(t, http.StatusOK, status)
	assert.Equal(t, int64(4), gjson.Get(body, "data.total.requests").Int())
	assert.Equal(t, int64(1), gjson.Get(body, "data.total.errors").Int())

	// Bob's summary is pinned to Bob even when he asks for alice's user_id.
	status, body = apiGet(bobSID, "/api/usage/summary?start="+start+"&end="+end+"&user_id="+fmt.Sprint(alice.ID))
	require.Equal(t, http.StatusOK, status)
	assert.Equal(t, int64(2), gjson.Get(body, "data.total.requests").Int())
	assert.Equal(t, int64(1), gjson.Get(body, "data.total.errors").Int())

	// Bob's detail query never returns Alice's rows.
	status, body = apiGet(bobSID, "/api/usage/logs?start="+start+"&end="+end)
	require.Equal(t, http.StatusOK, status)
	assert.Equal(t, int64(2), gjson.Get(body, "data.total").Int())
	for _, item := range gjson.Get(body, "data.items").Array() {
		assert.Equal(t, bob.ID, item.Get("user_id").Int())
	}

	// Timeseries (hour) reflects all traffic for admin.
	status, body = apiGet(aliceSID, "/api/usage/timeseries?start="+start+"&end="+end+"&interval=hour")
	require.Equal(t, http.StatusOK, status)
	var hourlyTotal int64
	for _, item := range gjson.Get(body, "data.items").Array() {
		hourlyTotal += item.Get("requests").Int()
	}
	assert.Equal(t, int64(4), hourlyTotal)

	// Channel test must not write usage.
	reqTest, _ := http.NewRequest(http.MethodPost, gw.URL+"/api/channels/"+fmt.Sprint(chRec.ID)+"/test",
		strings.NewReader(`{"model":"ok-model","prompt":"hello"}`))
	reqTest.AddCookie(&http.Cookie{Name: sessionCookie, Value: aliceSID})
	respTest, err := http.DefaultClient.Do(reqTest)
	require.NoError(t, err)
	_, _ = io.Copy(io.Discard, respTest.Body)
	_ = respTest.Body.Close()
	time.Sleep(300 * time.Millisecond)
	require.NoError(t, db.QueryRowContext(ctx, `SELECT count(*) FROM usage_logs`).Scan(&total))
	assert.Equal(t, int64(4), total, "channel connectivity test must not write usage_logs")

	// Rule snapshot supply: usage_percent totals per channel.
	rows, err := store.UsageByChannelModel(ctx, time.Now().Add(-time.Hour), time.Now().Add(time.Hour))
	require.NoError(t, err)
	var tokens int64
	for _, row := range rows {
		if row.ChannelID == chRec.ID {
			tokens += row.Tokens
		}
	}
	assert.Equal(t, int64(3*17), tokens)

	// Health snapshot: 3/4 success = 75% -> degraded.
	health.Refresh(ctx)
	assert.Equal(t, usage.HealthDegraded, health.Health(chRec.ID))

	status, body = apiGet(aliceSID, "/api/channels")
	require.Equal(t, http.StatusOK, status)
	assert.Equal(t, "degraded", gjson.Get(body, "data.items.0.health").String())
}
