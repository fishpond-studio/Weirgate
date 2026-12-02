package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/fishpond-studio/Weirgate/internal/channel"
	"github.com/fishpond-studio/Weirgate/internal/relay"
)

type fetchModelsRequest struct {
	Type      string `json:"type"`
	BaseURL   string `json:"base_url"`
	APIKey    string `json:"api_key"`
	ProxyURL  string `json:"proxy_url"`
	ChannelID int64  `json:"channel_id"`
	KeyID     int64  `json:"key_id"`
}

// probeNoRedirect never follows redirects: net/http copies the initial
// request's headers (including Authorization / x-api-key / x-goog-api-key)
// onto redirect requests, so a malicious or compromised upstream could 302
// the probe to an attacker host and harvest the admin's upstream API key.
// A redirect response is surfaced as an upstream error instead. Applies to
// every probe client, including proxied ones.
func probeNoRedirect(*http.Request, []*http.Request) error {
	return http.ErrUseLastResponse
}

// fetchModels proxies the upstream model catalog so the channel form can
// offer a checkable list. The API key may be empty for keyless upstreams.
func (h *ChannelHandler) fetchModels(w http.ResponseWriter, r *http.Request) {
	var req fetchModelsRequest
	if err := decodeJSON(w, r, &req); err != nil {
		writeAdminError(w, http.StatusBadRequest, "invalid_request", "malformed JSON body")
		return
	}
	if !channel.Protocol(req.Type).Valid() {
		writeAdminError(w, http.StatusBadRequest, "invalid_request", "type must be openai, claude or gemini")
		return
	}
	if err := validateBaseURL(req.BaseURL); err != nil {
		writeAdminError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}

	if err := h.resolveStoredProbeSecrets(r, req.ChannelID, req.KeyID, &req.ProxyURL, &req.APIKey); err != nil {
		writeAdminError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	if err := validateProxyURL(req.ProxyURL); err != nil {
		writeAdminError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	client := &http.Client{CheckRedirect: probeNoRedirect}
	if req.ProxyURL != "" {
		tr, err := relay.NewProxiedTransport(req.ProxyURL, 10*time.Second)
		if err != nil {
			writeAdminError(w, http.StatusBadRequest, "invalid_request", err.Error())
			return
		}
		client = &http.Client{Transport: tr, CheckRedirect: probeNoRedirect}
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	url := strings.TrimSuffix(req.BaseURL, "/") + "/models"
	upReq, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		writeAdminError(w, http.StatusBadRequest, "invalid_request", "base_url must be a valid URL")
		return
	}
	switch channel.Protocol(req.Type) {
	case channel.ProtocolOpenAI:
		if req.APIKey != "" {
			upReq.Header.Set("Authorization", "Bearer "+req.APIKey)
		}
	case channel.ProtocolClaude:
		upReq.Header.Set("x-api-key", req.APIKey)
		upReq.Header.Set("anthropic-version", "2023-06-01")
	case channel.ProtocolGemini:
		upReq.Header.Set("x-goog-api-key", req.APIKey)
	}
	upReq.Header.Set("Accept", "application/json")

	resp, err := client.Do(upReq)
	if err != nil {
		writeAdminError(w, http.StatusBadGateway, "upstream_error", "failed to reach upstream")
		return
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		writeAdminError(w, http.StatusBadGateway, "upstream_error", "failed to read upstream response")
		return
	}
	if resp.StatusCode != http.StatusOK {
		writeAdminError(w, http.StatusBadGateway, "upstream_error",
			"upstream returned "+itoa(resp.StatusCode))
		return
	}

	ids, err := parseModelCatalog(channel.Protocol(req.Type), body)
	if err != nil {
		writeAdminError(w, http.StatusBadGateway, "upstream_error", "upstream response is not a model catalog")
		return
	}
	writeAdminOK(w, map[string]any{"items": ids})
}

// resolveStoredProbeSecrets fills empty proxy/key from a saved channel so
// edit-mode probes work without echoing secrets back to the form.
func (h *ChannelHandler) resolveStoredProbeSecrets(r *http.Request, channelID, keyID int64, proxyURL, apiKey *string) error {
	if channelID <= 0 {
		return nil
	}
	if keyID == 0 && *proxyURL != "" && *apiKey != "" {
		return nil
	}
	rec, err := h.Channels.GetChannel(r.Context(), channelID)
	if err != nil {
		return errors.New("channel_id does not reference an existing channel")
	}
	// Ownership is checked before the credential source matters: an explicit
	// api_key must not let a foreign key_id slip through unvalidated, since the
	// contract promises 400 for it either way.
	if keyID != 0 {
		if _, ok := rec.KeyByID(keyID); !ok {
			return errors.New("key_id does not belong to this channel")
		}
	}
	if *proxyURL != "" && *apiKey != "" {
		return nil
	}
	if *proxyURL == "" && len(rec.ProxyURLEnc) > 0 {
		if h.Decrypter == nil {
			return errors.New("channel decrypter is not configured")
		}
		dec, err := h.Decrypter.Decrypt(rec.ProxyURLEnc)
		if err != nil {
			return errors.New("failed to decrypt stored proxy")
		}
		*proxyURL = dec
	}
	if *apiKey == "" {
		if h.Decrypter == nil {
			return errors.New("channel decrypter is not configured")
		}
		key, ok := probeKey(rec, keyID)
		if !ok {
			return errors.New("key_id does not belong to this channel")
		}
		dec, err := h.Decrypter.Decrypt(key.KeyEncrypted)
		if err != nil {
			return errors.New("failed to decrypt stored API key")
		}
		*apiKey = dec
	}
	return nil
}

// probeKey is the stored key a channel-scoped probe uses: the one keyID names,
// or the channel's primary key when the caller did not pick one.
func probeKey(rec *channel.Record, keyID int64) (channel.KeyRecord, bool) {
	if keyID != 0 {
		return rec.KeyByID(keyID)
	}
	return rec.PrimaryKeyRecord()
}

// parseModelCatalog extracts model IDs from the three upstream shapes.
func parseModelCatalog(proto channel.Protocol, body []byte) ([]string, error) {
	seen := map[string]bool{}
	ids := make([]string, 0)
	add := func(id string) {
		id = strings.TrimSpace(id)
		if id != "" && !seen[id] {
			seen[id] = true
			ids = append(ids, id)
		}
	}

	if proto == channel.ProtocolGemini {
		var doc struct {
			Models []struct {
				Name string `json:"name"`
			} `json:"models"`
		}
		if err := json.Unmarshal(body, &doc); err != nil {
			return nil, err
		}
		for _, m := range doc.Models {
			add(strings.TrimPrefix(m.Name, "models/"))
		}
	} else {
		var doc struct {
			Data []struct {
				ID string `json:"id"`
			} `json:"data"`
		}
		if err := json.Unmarshal(body, &doc); err != nil {
			return nil, err
		}
		for _, m := range doc.Data {
			add(m.ID)
		}
	}
	sort.Strings(ids)
	return ids, nil
}

type transientTestRequest struct {
	Type      string `json:"type"`
	BaseURL   string `json:"base_url"`
	APIKey    string `json:"api_key"`
	Model     string `json:"model"`
	Prompt    string `json:"prompt"`
	ProxyURL  string `json:"proxy_url"`
	ChannelID int64  `json:"channel_id"`
	KeyID     int64  `json:"key_id"`
}

// testTransient probes an unsaved channel configuration so the create form
// can verify connectivity before persisting anything.
func (h *ChannelHandler) testTransient(w http.ResponseWriter, r *http.Request) {
	var req transientTestRequest
	if err := decodeJSON(w, r, &req); err != nil {
		writeAdminError(w, http.StatusBadRequest, "invalid_request", "malformed JSON body")
		return
	}
	if !channel.Protocol(req.Type).Valid() {
		writeAdminError(w, http.StatusBadRequest, "invalid_request", "type must be openai, claude or gemini")
		return
	}
	if err := validateBaseURL(req.BaseURL); err != nil {
		writeAdminError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	if err := h.resolveStoredProbeSecrets(r, req.ChannelID, req.KeyID, &req.ProxyURL, &req.APIKey); err != nil {
		writeAdminError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	if len(req.APIKey) < 8 {
		writeAdminError(w, http.StatusBadRequest, "invalid_request", "api_key must be at least 8 characters")
		return
	}
	if strings.TrimSpace(req.Model) == "" || len(req.Model) > 255 {
		writeAdminError(w, http.StatusBadRequest, "invalid_request", "model is required (1-255 characters)")
		return
	}
	if err := validateProxyURL(req.ProxyURL); err != nil {
		writeAdminError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	if h.Tester == nil {
		writeAdminError(w, http.StatusServiceUnavailable, "unavailable", "channel tester is not configured")
		return
	}

	ch := &channel.Channel{
		Type:     channel.Protocol(req.Type),
		BaseURL:  req.BaseURL,
		Keys:     []channel.Key{{Secret: req.APIKey, Status: channel.StatusEnabled}},
		Models:   []string{req.Model},
		Status:   channel.StatusEnabled,
		ProxyURL: req.ProxyURL,
	}
	res := h.Tester.TestChannel(r.Context(), ch, req.Model, req.Prompt)
	writeAdminOK(w, res)
}
