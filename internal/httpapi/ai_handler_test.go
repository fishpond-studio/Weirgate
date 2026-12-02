package httpapi

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/fishpond-studio/Weirgate/internal/auth"
	"github.com/fishpond-studio/Weirgate/internal/channel"
	"github.com/fishpond-studio/Weirgate/internal/config"
	"github.com/fishpond-studio/Weirgate/internal/cryptox"
	"github.com/fishpond-studio/Weirgate/internal/relay"
)

func TestAIEndpointsAndChannelConnectivityTest(t *testing.T) {
	t.Parallel()

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/chat/completions":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{
				"id":"chatcmpl-1","object":"chat.completion","model":"gpt-4o-2024-08-06",
				"choices":[{"index":0,"message":{"role":"assistant","content":"pong"},"finish_reason":"stop"}],
				"usage":{"prompt_tokens":5,"completion_tokens":1,"total_tokens":6}
			}`)
		case "/v1/embeddings":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{
				"object":"list","model":"text-embedding-3-small",
				"data":[{"object":"embedding","index":0,"embedding":[0.1,0.9]}],
				"usage":{"prompt_tokens":2,"total_tokens":2}
			}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(upstream.Close)

	ch := &channel.Channel{
		ID:           10,
		OwnerID:      1,
		Name:         "oa-main",
		Type:         channel.ProtocolOpenAI,
		BaseURL:      upstream.URL + "/v1",
		Keys:         []channel.Key{{ID: 1, Secret: "sk-upstream-test-key", Status: channel.StatusEnabled}},
		Models:       []string{"gpt-4o", "text-embedding-3-small"},
		ModelMapping: map[string]string{"gpt-4o": "gpt-4o-2024-08-06"},
		Priority:     10,
		Status:       channel.StatusEnabled,
	}
	cache := channel.Build([]*channel.Channel{ch}, map[int64][]string{10: ch.Models}, time.Now())

	rly := relay.New(relay.Config{
		Cache: func() *channel.Cache { return cache },
	})

	expiry := time.Now().Add(time.Hour)
	authenticator := auth.NewAuthenticator(fixedTokens{
		cryptox.HashToken("sk-client-token"): {
			TokenID:   1,
			UserID:    1,
			ExpiresAt: &expiry,
			User:      auth.User{ID: 1, Name: "alice", Role: auth.RoleAdmin},
		},
	})

	sessions := auth.NewSessionManager(&memSessions{items: map[string]*auth.Session{}}, []byte("k"), time.Hour)
	adminSID, adminSess, err := sessions.NewSession(context.Background(), &auth.User{ID: 1, Name: "alice", Role: auth.RoleAdmin})
	require.NoError(t, err)
	userSID, userSess, err := sessions.NewSession(context.Background(), &auth.User{ID: 2, Name: "bob", Role: auth.RoleUser})
	require.NoError(t, err)

	cipher, err := cryptox.NewCipher(bytes.Repeat([]byte{0x42}, 32))
	require.NoError(t, err)
	encKey, err := cipher.Encrypt("sk-upstream-test-key")
	require.NoError(t, err)

	chStore := newFakeChannels()
	created, err := chStore.CreateChannel(context.Background(), channel.CreateParams{
		OwnerID:      1,
		Name:         "oa-main",
		Type:         "openai",
		BaseURL:      upstream.URL + "/v1",
		Keys:         []channel.KeyChange{{KeyEncrypted: encKey}},
		Models:       []string{"gpt-4o"},
		ModelMapping: map[string]string{"gpt-4o": "gpt-4o-2024-08-06"},
		Status:       channel.StatusEnabled,
	})
	require.NoError(t, err)

	settings := config.DefaultSettings()
	settings.RateLimit.TokenPerMinute = 5
	limiter := NewLocalLimiter()

	router := NewRouter(RouterConfig{
		Health: &HealthHandler{DB: okPinger{}, Redis: okPinger{}, Version: "test", StartedAt: time.Now()},
		Auth:   &AuthHandler{Session: sessions},
		AI: &AIHandler{
			Models: staticModels{"gpt-4o", "text-embedding-3-small"},
			Relay:  rly,
		},
		Channel: &ChannelHandler{
			Channels:  chStore,
			Cipher:    cipher,
			Decrypter: cipher,
			Tester:    rly,
			Cache:     &countingNotifier{},
			Models:    staticModels{"gpt-4o"},
		},
		SessionMiddleware: SessionMiddleware(sessions, lookupFor(&auth.User{ID: 1, Role: auth.RoleAdmin}, &auth.User{ID: 2, Role: auth.RoleUser})),
		TokenMiddleware:   AuthMiddleware(authenticator),
		TokenRateLimit: RateLimitByToken(limiter, RateLimitConfig{
			Settings: func() *config.Settings { return &settings },
			Now:      time.Now,
		}),
		PublicOrigin: "https://gw.example.com",
	})

	// 1. POST /v1/chat/completions with Bearer token
	r1 := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{
		"model":"gpt-4o","messages":[{"role":"user","content":"ping"}]
	}`))
	r1.Header.Set("Authorization", "Bearer sk-client-token")
	w1 := httptest.NewRecorder()
	router.ServeHTTP(w1, r1)
	require.Equal(t, http.StatusOK, w1.Code)
	assert.Equal(t, "pong", gjson.GetBytes(w1.Body.Bytes(), "choices.0.message.content").String())

	// 2. POST /v1/messages with x-api-key (Anthropic SDK style, cross-protocol to OpenAI upstream!)
	r2 := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{
		"model":"gpt-4o","max_tokens":64,"messages":[{"role":"user","content":"ping"}]
	}`))
	r2.Header.Set("x-api-key", "sk-client-token")
	w2 := httptest.NewRecorder()
	router.ServeHTTP(w2, r2)
	require.Equal(t, http.StatusOK, w2.Code)
	assert.Equal(t, "message", gjson.GetBytes(w2.Body.Bytes(), "type").String())
	assert.Equal(t, "pong", gjson.GetBytes(w2.Body.Bytes(), "content.0.text").String())

	// 3. POST /v1/messages without auth returns Anthropic error envelope
	r3 := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{}`))
	w3 := httptest.NewRecorder()
	router.ServeHTTP(w3, r3)
	assert.Equal(t, http.StatusUnauthorized, w3.Code)
	assert.Equal(t, "error", gjson.GetBytes(w3.Body.Bytes(), "type").String())
	assert.Equal(t, "authentication_error", gjson.GetBytes(w3.Body.Bytes(), "error.type").String())

	// 4. POST /v1/embeddings
	r4 := httptest.NewRequest(http.MethodPost, "/v1/embeddings", strings.NewReader(`{
		"model":"text-embedding-3-small","input":"hello"
	}`))
	r4.Header.Set("Authorization", "Bearer sk-client-token")
	w4 := httptest.NewRecorder()
	router.ServeHTTP(w4, r4)
	require.Equal(t, http.StatusOK, w4.Code)
	assert.InDelta(t, 0.9, gjson.GetBytes(w4.Body.Bytes(), "data.0.embedding.1").Float(), 1e-6)

	// 5. POST /api/channels/{id}/test: non-owner gets 403, owner/admin gets 200 ok:true
	testURL := "/api/channels/" + itoa64(created.ID) + "/test"
	forbiddenReq := withSession(httptest.NewRequest(http.MethodPost, testURL, strings.NewReader(`{"model":"gpt-4o","prompt":"hi"}`)), userSID, userSess.CSRFToken)
	forbiddenW := httptest.NewRecorder()
	router.ServeHTTP(forbiddenW, forbiddenReq)
	assert.Equal(t, http.StatusForbidden, forbiddenW.Code)

	okReq := withSession(httptest.NewRequest(http.MethodPost, testURL, strings.NewReader(`{"model":"gpt-4o","prompt":"hi"}`)), adminSID, adminSess.CSRFToken)
	okW := httptest.NewRecorder()
	router.ServeHTTP(okW, okReq)
	require.Equal(t, http.StatusOK, okW.Code, okW.Body.String())
	assert.True(t, gjson.GetBytes(okW.Body.Bytes(), "data.ok").Bool())
	assert.Equal(t, "gpt-4o-2024-08-06", gjson.GetBytes(okW.Body.Bytes(), "data.upstream_model").String())
}
