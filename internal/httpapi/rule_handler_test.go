package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fishpond-studio/Weirgate/internal/auth"
	"github.com/fishpond-studio/Weirgate/internal/channel"
)

type fakeRules struct {
	rules  map[int64]channel.Rule
	nextID int64
}

func newFakeRules() *fakeRules {
	return &fakeRules{rules: make(map[int64]channel.Rule), nextID: 1}
}

func (f *fakeRules) RulesForChannel(_ context.Context, channelID int64) ([]channel.Rule, error) {
	var out []channel.Rule
	for _, r := range f.rules {
		if r.ChannelID == channelID {
			out = append(out, r)
		}
	}
	return out, nil
}

func (f *fakeRules) RuleByID(_ context.Context, ruleID int64) (*channel.Rule, error) {
	r, ok := f.rules[ruleID]
	if !ok {
		return nil, channel.ErrRuleNotFound
	}
	return &r, nil
}

func (f *fakeRules) CreateRule(_ context.Context, channelID, _ int64, rt channel.RuleType, cfg json.RawMessage, enabled bool, _ channel.AuditEntry) (*channel.Rule, error) {
	r := channel.Rule{
		ID:        f.nextID,
		ChannelID: channelID,
		Type:      rt,
		Config:    append([]byte(nil), cfg...),
		Enabled:   enabled,
	}
	f.nextID++
	f.rules[r.ID] = r
	return &r, nil
}

func (f *fakeRules) UpdateRule(_ context.Context, ruleID int64, cfg json.RawMessage, enabled *bool, _ channel.AuditEntry) (*channel.Rule, error) {
	r, ok := f.rules[ruleID]
	if !ok {
		return nil, channel.ErrRuleNotFound
	}
	if len(cfg) > 0 {
		r.Config = append([]byte(nil), cfg...)
	}
	if enabled != nil {
		r.Enabled = *enabled
	}
	f.rules[ruleID] = r
	return &r, nil
}

func (f *fakeRules) DeleteRule(_ context.Context, ruleID int64, _ channel.AuditEntry) (int64, error) {
	r, ok := f.rules[ruleID]
	if !ok {
		return 0, channel.ErrRuleNotFound
	}
	delete(f.rules, ruleID)
	return r.ChannelID, nil
}

func TestValidateRuleAllSixTypes(t *testing.T) {
	t.Parallel()

	valid := []struct {
		rt  string
		cfg string
	}{
		{"time_window", `{"windows":[{"days":["mon","tue"],"start":"00:00","end":"06:00"}],"timezone":"UTC","action":"skip"}`},
		{"usage_percent", `{"basis":"custom","period":"day","metric":"tokens","threshold_percent":80,"baseline":1000}`},
		{"concurrency", `{"limit":8,"action":"queue","queue_timeout_seconds":5}`},
		{"context_limit", `{"max_context_tokens":128000,"max_output_tokens":4096}`},
		{"cooldown", `{"consecutive_failures":5,"failure_rate":0.5,"min_requests":10,"window_seconds":60,"cooldown_seconds":300,"max_cooldown_seconds":600}`},
		{"reject", `{"status_code":503,"message":"maintenance","until":"2026-11-06T00:00:00Z"}`},
	}
	for _, tc := range valid {
		require.NoError(t, validateRule(tc.rt, json.RawMessage(tc.cfg)), tc.rt)
	}

	invalid := []struct {
		rt  string
		cfg string
	}{
		{"bogus", `{}`},
		{"reject", ``},
		{"reject", `[]`},
		{"time_window", `{}`},
		{"time_window", `{"windows":[{"start":"99:00","end":"06:00"}]}`},
		{"time_window", `{"windows":[{"days":["funday"],"start":"00:00","end":"06:00"}]}`},
		{"usage_percent", `{"basis":"bad","period":"day","threshold_percent":50}`},
		{"usage_percent", `{"basis":"custom","period":"day","threshold_percent":50}`},
		{"usage_percent", `{"basis":"channel_total","period":"day","threshold_percent":120}`},
		{"concurrency", `{"limit":0}`},
		{"context_limit", `{"max_context_tokens":0}`},
		{"cooldown", `{"window_seconds":60,"cooldown_seconds":300}`},
		{"cooldown", `{"consecutive_failures":3,"window_seconds":0,"cooldown_seconds":300}`},
		{"reject", `{"status_code":200}`},
		{"reject", `{"until":"not-a-date"}`},
	}
	for _, tc := range invalid {
		assert.Error(t, validateRule(tc.rt, json.RawMessage(tc.cfg)), tc.rt+":"+tc.cfg)
	}
}

func TestRuleHandlerCRUDAndPermissions(t *testing.T) {
	t.Parallel()

	chStore := newFakeChannels()
	chRec, err := chStore.CreateChannel(context.Background(), channel.CreateParams{
		OwnerID: 1, Name: "c1", Type: "openai", BaseURL: "https://u.example.com/v1",
		Keys: []channel.KeyChange{{KeyEncrypted: []byte("k")}}, Models: []string{"gpt-4o"}, Status: channel.StatusEnabled,
	})
	require.NoError(t, err)

	ruleStore := newFakeRules()
	notifier := &countingNotifier{}
	h := &RuleHandler{Rules: ruleStore, Channels: chStore, Cache: notifier}

	sessions := auth.NewSessionManager(&memSessions{items: map[string]*auth.Session{}}, []byte("k"), time.Hour)
	ownerSID, ownerSess, err := sessions.NewSession(context.Background(), &auth.User{ID: 1, Name: "owner", Role: auth.RoleAdmin})
	require.NoError(t, err)
	otherSID, otherSess, err := sessions.NewSession(context.Background(), &auth.User{ID: 2, Name: "other", Role: auth.RoleUser})
	require.NoError(t, err)

	mux := http.NewServeMux()
	h.RegisterRoutes(mux)
	router := SessionMiddleware(sessions, lookupFor(&auth.User{ID: 1, Role: auth.RoleAdmin}, &auth.User{ID: 2}))(CSRFMiddleware("https://gw.example.com")(mux))

	// Normal users cannot create rules (channel configuration is admin-only)
	rForbidden := withSession(httptest.NewRequest(http.MethodPost, "/api/channels/"+itoa64(chRec.ID)+"/rules",
		strings.NewReader(`{"rule_type":"concurrency","config":{"limit":4}}`)), otherSID, otherSess.CSRFToken)
	wForbidden := httptest.NewRecorder()
	router.ServeHTTP(wForbidden, rForbidden)
	assert.Equal(t, http.StatusForbidden, wForbidden.Code)

	// Owner creates rule
	rCreate := withSession(httptest.NewRequest(http.MethodPost, "/api/channels/"+itoa64(chRec.ID)+"/rules",
		strings.NewReader(`{"rule_type":"concurrency","config":{"limit":4}}`)), ownerSID, ownerSess.CSRFToken)
	wCreate := httptest.NewRecorder()
	router.ServeHTTP(wCreate, rCreate)
	require.Equal(t, http.StatusCreated, wCreate.Code)
	assert.Equal(t, 1, notifier.calls)

	// Normal users cannot read rules either
	rList := withSession(httptest.NewRequest(http.MethodGet, "/api/channels/"+itoa64(chRec.ID)+"/rules", nil), otherSID, "")
	wList := httptest.NewRecorder()
	router.ServeHTTP(wList, rList)
	require.Equal(t, http.StatusForbidden, wList.Code)

	// Admin owner reads rules
	rListAdmin := withSession(httptest.NewRequest(http.MethodGet, "/api/channels/"+itoa64(chRec.ID)+"/rules", nil), ownerSID, "")
	wListAdmin := httptest.NewRecorder()
	router.ServeHTTP(wListAdmin, rListAdmin)
	require.Equal(t, http.StatusOK, wListAdmin.Code)
	assert.Contains(t, wListAdmin.Body.String(), `"concurrency"`)

	// Owner updates rule
	rUpdate := withSession(httptest.NewRequest(http.MethodPut, "/api/rules/1",
		strings.NewReader(`{"config":{"limit":10},"enabled":false}`)), ownerSID, ownerSess.CSRFToken)
	wUpdate := httptest.NewRecorder()
	router.ServeHTTP(wUpdate, rUpdate)
	require.Equal(t, http.StatusOK, wUpdate.Code)

	// Owner deletes rule
	rDelete := withSession(httptest.NewRequest(http.MethodDelete, "/api/rules/1", nil), ownerSID, ownerSess.CSRFToken)
	wDelete := httptest.NewRecorder()
	router.ServeHTTP(wDelete, rDelete)
	require.Equal(t, http.StatusOK, wDelete.Code)
}
