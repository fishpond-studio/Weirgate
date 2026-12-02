package httpapi

import (
	"bytes"
	"context"
	"database/sql"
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
	"github.com/fishpond-studio/Weirgate/migrations"
)

func TestM3EndToEndWithPostgres(t *testing.T) {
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

	// Spin up mock OpenAI, Claude, and Gemini upstreams.
	oaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if gjson.GetBytes(body, "stream").Bool() {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			fl := w.(http.Flusher)
			_, _ = io.WriteString(w, "data: {\"id\":\"s-oa\",\"model\":\"gpt-4o\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"OA stream\"}}]}\n\n")
			fl.Flush()
			_, _ = io.WriteString(w, "data: {\"id\":\"s-oa\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":6,\"completion_tokens\":2,\"total_tokens\":8}}\n\n")
			fl.Flush()
			_, _ = io.WriteString(w, "data: [DONE]\n\n")
			fl.Flush()
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"oa-1","object":"chat.completion","model":"gpt-4o","choices":[{"index":0,"message":{"role":"assistant","content":"OA non-stream"},"finish_reason":"stop"}],"usage":{"prompt_tokens":5,"completion_tokens":2,"total_tokens":7}}`)
	}))
	t.Cleanup(oaSrv.Close)

	clSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if gjson.GetBytes(body, "stream").Bool() {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			fl := w.(http.Flusher)
			_, _ = io.WriteString(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_e2e\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"claude-sonnet-4-6\",\"content\":[],\"usage\":{\"input_tokens\":7,\"output_tokens\":0}}}\n\n")
			fl.Flush()
			_, _ = io.WriteString(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n")
			fl.Flush()
			_, _ = io.WriteString(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"Claude stream\"}}\n\n")
			fl.Flush()
			_, _ = io.WriteString(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
			fl.Flush()
			_, _ = io.WriteString(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":2}}\n\n")
			fl.Flush()
			_, _ = io.WriteString(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
			fl.Flush()
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"msg_1","type":"message","role":"assistant","model":"claude-sonnet-4-6","content":[{"type":"text","text":"Claude non-stream"}],"stop_reason":"end_turn","usage":{"input_tokens":7,"output_tokens":3}}`)
	}))
	t.Cleanup(clSrv.Close)

	gemSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, ":batchEmbedContents") {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"embeddings":[{"values":[0.3,0.7]}]}`)
			return
		}
		if r.URL.Query().Get("alt") == "sse" {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			fl := w.(http.Flusher)
			_, _ = io.WriteString(w, "data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"Gemini stream\"}]}}]}\n\n")
			fl.Flush()
			_, _ = io.WriteString(w, "data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\" ok\"}]},\"finishReason\":\"STOP\"}],\"usageMetadata\":{\"promptTokenCount\":4,\"candidatesTokenCount\":3}}\n\n")
			fl.Flush()
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"responseId":"gem_1","modelVersion":"gemini-2.5-pro","candidates":[{"index":0,"content":{"role":"model","parts":[{"text":"Gemini non-stream"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":4,"candidatesTokenCount":3}}`)
	}))
	t.Cleanup(gemSrv.Close)

	store := postgres.NewStore(db)
	user, _, err := store.UpsertOIDCUser(ctx, auth.OIDCIdentity{
		Issuer: "https://idp.test", Subject: "admin-1", Email: "admin@example.com", EmailVerified: true, Name: "Admin",
	})
	require.NoError(t, err)
	require.NoError(t, store.SetUserRole(ctx, user.ID, auth.RoleAdmin))

	plainToken, tokenHash, err := cryptox.GenerateToken()
	require.NoError(t, err)
	_, err = store.CreateToken(ctx, user.ID, tokenHash, "e2e-token", nil)
	require.NoError(t, err)

	cipher, err := cryptox.NewCipher(bytes.Repeat([]byte{0x11}, 32))
	require.NoError(t, err)
	encKey, err := cipher.Encrypt("sk-provider-secret-123456")
	require.NoError(t, err)

	_, err = store.CreateChannel(ctx, channel.CreateParams{
		OwnerID: user.ID, Name: "e2e-oa", Type: "openai", BaseURL: oaSrv.URL + "/v1",
		Keys: []channel.KeyChange{{KeyEncrypted: encKey}}, Models: []string{"oa-model"}, Priority: 10, Status: channel.StatusEnabled,
		Audit: channel.AuditEntry{ActorUserID: user.ID, Action: "channel.create"},
	})
	require.NoError(t, err)

	clRec, err := store.CreateChannel(ctx, channel.CreateParams{
		OwnerID: user.ID, Name: "e2e-cl", Type: "claude", BaseURL: clSrv.URL + "/v1",
		Keys: []channel.KeyChange{{KeyEncrypted: encKey}}, Models: []string{"cl-model"},
		ModelMapping: map[string]string{"cl-model": "claude-sonnet-4-6"}, Priority: 10, Status: channel.StatusEnabled,
		Audit: channel.AuditEntry{ActorUserID: user.ID, Action: "channel.create"},
	})
	require.NoError(t, err)

	_, err = store.CreateChannel(ctx, channel.CreateParams{
		OwnerID: user.ID, Name: "e2e-gem", Type: "gemini", BaseURL: gemSrv.URL + "/v1beta",
		Keys: []channel.KeyChange{{KeyEncrypted: encKey}}, Models: []string{"gem-model", "gem-embed"},
		ModelMapping: map[string]string{"gem-model": "gemini-2.5-pro", "gem-embed": "text-embedding-004"}, Priority: 10, Status: channel.StatusEnabled,
		Audit: channel.AuditEntry{ActorUserID: user.ID, Action: "channel.create"},
	})
	require.NoError(t, err)

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	cacheMgr := channel.NewManager(store, cipher, logger)
	require.NoError(t, cacheMgr.Rebuild(ctx))

	rly := relay.New(relay.Config{Cache: cacheMgr.Get, Logger: logger})
	sessions := auth.NewSessionManager(&memSessions{items: map[string]*auth.Session{}}, []byte("sec"), time.Hour)
	sid, sess, err := sessions.NewSession(ctx, &auth.User{ID: user.ID, Name: "Admin", Role: auth.RoleAdmin})
	require.NoError(t, err)

	gw := httptest.NewServer(NewRouter(RouterConfig{
		Health: &HealthHandler{DB: store, Redis: okPinger{}, CacheAge: cacheMgr.Age, Version: "e2e", StartedAt: time.Now()},
		Auth:   &AuthHandler{Users: store, Session: sessions},
		AI:     &AIHandler{Models: store, Relay: rly},
		Channel: &ChannelHandler{
			Channels: store, Cipher: cipher, Decrypter: cipher, Tester: rly, Cache: cacheMgr, Models: store,
		},
		SessionMiddleware: SessionMiddleware(sessions, store),
		TokenMiddleware:   AuthMiddleware(auth.NewAuthenticator(store)),
		PublicOrigin:      "https://gw.example.com",
	}))
	t.Cleanup(gw.Close)

	// 1. OpenAI client -> Claude upstream (streaming)
	req1, _ := http.NewRequest(http.MethodPost, gw.URL+"/v1/chat/completions", strings.NewReader(`{
		"model":"cl-model","stream":true,"messages":[{"role":"user","content":"hi"}]
	}`))
	req1.Header.Set("Authorization", "Bearer "+plainToken)
	resp1, err := http.DefaultClient.Do(req1)
	require.NoError(t, err)
	body1, _ := io.ReadAll(resp1.Body)
	resp1.Body.Close()
	assert.Equal(t, http.StatusOK, resp1.StatusCode)
	assert.Contains(t, string(body1), "Claude stream")
	assert.Contains(t, string(body1), "data: [DONE]")

	// 2. Claude client (x-api-key) -> Gemini upstream (streaming)
	req2, _ := http.NewRequest(http.MethodPost, gw.URL+"/v1/messages", strings.NewReader(`{
		"model":"gem-model","max_tokens":128,"stream":true,"messages":[{"role":"user","content":"hi"}]
	}`))
	req2.Header.Set("x-api-key", plainToken)
	resp2, err := http.DefaultClient.Do(req2)
	require.NoError(t, err)
	body2, _ := io.ReadAll(resp2.Body)
	resp2.Body.Close()
	assert.Equal(t, http.StatusOK, resp2.StatusCode)
	assert.Contains(t, string(body2), "Gemini stream")
	assert.Contains(t, string(body2), "event: message_stop")

	// 3. Claude client -> OpenAI upstream (streaming)
	req3, _ := http.NewRequest(http.MethodPost, gw.URL+"/v1/messages", strings.NewReader(`{
		"model":"oa-model","max_tokens":128,"stream":true,"messages":[{"role":"user","content":"hi"}]
	}`))
	req3.Header.Set("x-api-key", plainToken)
	resp3, err := http.DefaultClient.Do(req3)
	require.NoError(t, err)
	body3, _ := io.ReadAll(resp3.Body)
	resp3.Body.Close()
	assert.Equal(t, http.StatusOK, resp3.StatusCode)
	assert.Contains(t, string(body3), "OA stream")
	assert.Contains(t, string(body3), "event: message_stop")

	// 4. OpenAI embeddings -> Gemini upstream
	req4, _ := http.NewRequest(http.MethodPost, gw.URL+"/v1/embeddings", strings.NewReader(`{
		"model":"gem-embed","input":"embed me"
	}`))
	req4.Header.Set("Authorization", "Bearer "+plainToken)
	resp4, err := http.DefaultClient.Do(req4)
	require.NoError(t, err)
	body4, _ := io.ReadAll(resp4.Body)
	resp4.Body.Close()
	assert.Equal(t, http.StatusOK, resp4.StatusCode)
	assert.InDelta(t, 0.7, gjson.GetBytes(body4, "data.0.embedding.1").Float(), 1e-6)

	// 5. POST /api/channels/{id}/test against real PG-stored encrypted key
	req5, _ := http.NewRequest(http.MethodPost, gw.URL+"/api/channels/"+itoa64(clRec.ID)+"/test", strings.NewReader(`{"model":"cl-model","prompt":"hello"}`))
	req5.AddCookie(&http.Cookie{Name: sessionCookie, Value: sid})
	req5.AddCookie(&http.Cookie{Name: "weirgate_csrf", Value: sess.CSRFToken})
	req5.Header.Set("X-CSRF-Token", sess.CSRFToken)
	resp5, err := http.DefaultClient.Do(req5)
	require.NoError(t, err)
	body5, _ := io.ReadAll(resp5.Body)
	resp5.Body.Close()
	assert.Equal(t, http.StatusOK, resp5.StatusCode)
	assert.True(t, gjson.GetBytes(body5, "data.ok").Bool())
}
