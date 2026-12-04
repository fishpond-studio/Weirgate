package httpapi

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/fishpond-studio/Weirgate/internal/auth"
	"github.com/fishpond-studio/Weirgate/internal/channel"
	"github.com/fishpond-studio/Weirgate/internal/channelquota"
	"github.com/fishpond-studio/Weirgate/internal/relay"
)

// ChannelRepository is the persistence surface the handler needs.
type ChannelRepository interface {
	CreateChannel(ctx context.Context, p channel.CreateParams) (*channel.Record, error)
	UpdateChannel(ctx context.Context, id int64, p channel.UpdateParams) (*channel.Record, error)
	DisableChannel(ctx context.Context, id int64, reason string, audit channel.AuditEntry) (*channel.Record, error)
	GetChannel(ctx context.Context, id int64) (*channel.Record, error)
	ListRecords(ctx context.Context, f channel.Filter) ([]*channel.Record, int64, error)
	SetChannelKeyStatus(ctx context.Context, channelID, keyID int64, status int, audit channel.AuditEntry) (*channel.Record, error)
}

// ChannelHandler serves the channel endpoints.
type ChannelHandler struct {
	Channels  ChannelRepository
	Cipher    Cipher
	Decrypter Decrypter
	Tester    ChannelTester
	Cache     CacheNotifier
	Models    ModelLister
	Health    HealthReporter
	Quota     ChannelQuotaService
}

// Cipher encrypts channel API keys.
type Cipher interface {
	Encrypt(plaintext string) ([]byte, error)
}

// Decrypter decrypts stored channel API keys when running connectivity tests.
type Decrypter interface {
	Decrypt(data []byte) (string, error)
}

// ChannelTester probes an upstream channel with a test prompt.
type ChannelTester interface {
	TestChannel(ctx context.Context, ch *channel.Channel, publicModel, prompt string) relay.ChannelTestResult
}

// CacheNotifier asks the channel cache to rebuild.
type CacheNotifier interface {
	NotifyChange()
}

// HealthReporter reports the current health label for a channel.
type HealthReporter interface {
	Health(channelID int64) string
}

type ChannelQuotaService interface {
	Snapshot(channelID int64) channelquota.Snapshot
	ForceRefresh(context.Context, *channel.Channel) channelquota.Snapshot
	Probe(context.Context, *channel.Channel) channelquota.Snapshot
	Invalidate(channelID int64)
}

// RegisterRoutes mounts channel endpoints on mux. Channel configuration is
// admin-only; normal users see abstracted metrics via /api/model-stats.
func (h *ChannelHandler) RegisterRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/channels", requireAdmin(h.list))
	mux.HandleFunc("POST /api/channels", requireAdmin(h.create))
	mux.HandleFunc("GET /api/channels/{id}", requireAdmin(h.get))
	mux.HandleFunc("PUT /api/channels/{id}", requireAdmin(h.update))
	mux.HandleFunc("DELETE /api/channels/{id}", requireAdmin(h.remove))
	mux.HandleFunc("POST /api/channels/{id}/test", requireAdmin(h.testConnectivity))
	mux.HandleFunc("POST /api/channels/{id}/keys/{keyId}/enable", requireAdmin(h.enableKey))
	mux.HandleFunc("POST /api/channels/{id}/keys/{keyId}/disable", requireAdmin(h.disableKey))
	mux.HandleFunc("GET /api/channels/{id}/quota", requireAdmin(h.getQuota))
	mux.HandleFunc("POST /api/channels/{id}/quota", requireAdmin(h.refreshQuota))
	mux.HandleFunc("POST /api/channels/quota/refresh", requireAdmin(h.refreshQuotas))
	mux.HandleFunc("POST /api/channels/quota/test", requireAdmin(h.testQuota))
	mux.HandleFunc("POST /api/channels/fetch-models", requireAdmin(h.fetchModels))
	mux.HandleFunc("POST /api/channels/test", requireAdmin(h.testTransient))
	mux.HandleFunc("GET /api/models", requireAdmin(h.models))
}

// channelView is the wire shape; base_url, model_mapping and keys are
// owner/admin only.
type channelView struct {
	ID                 int64                 `json:"id"`
	OwnerID            int64                 `json:"owner_id"`
	OwnerName          string                `json:"owner_name"`
	Name               string                `json:"name"`
	Type               string                `json:"type"`
	Models             []string              `json:"models"`
	Priority           int64                 `json:"priority"`
	Weight             int                   `json:"weight"`
	Status             int                   `json:"status"`
	DisabledReason     string                `json:"disabled_reason,omitempty"`
	Health             string                `json:"health"`
	CreatedAt          string                `json:"created_at"`
	UpdatedAt          string                `json:"updated_at"`
	CanEdit            bool                  `json:"can_edit"`
	BaseURL            string                `json:"base_url,omitempty"`
	ModelMapping       map[string]string     `json:"model_mapping,omitempty"`
	Keys               []channelKeyView      `json:"keys,omitempty"`
	AutoDisable        channel.AutoDisable   `json:"auto_disable"`
	KeyPolicy          channel.KeyPolicy     `json:"key_policy"`
	KeysEnabled        int                   `json:"keys_enabled"`
	ProxyConfigured    bool                  `json:"proxy_configured"`
	QuotaConfig        channel.QuotaConfig   `json:"quota_config"`
	QuotaKeyConfigured bool                  `json:"quota_key_configured"`
	Quota              channelquota.Snapshot `json:"quota"`
}

// channelKeyView never carries the secret, only a short hint so an admin can
// tell two keys of the same account apart.
type channelKeyView struct {
	ID            int64   `json:"id"`
	Label         string  `json:"label"`
	Hint          string  `json:"hint"`
	Weight        int     `json:"weight"`
	Status        int     `json:"status"`
	DisabledAt    *string `json:"disabled_at"`
	DisabledUntil *string `json:"disabled_until"`
	CreatedAt     string  `json:"created_at"`
	UpdatedAt     string  `json:"updated_at"`
}

func (h *ChannelHandler) newChannelView(rec *channel.Record, viewer *auth.User) channelView {
	keysEnabled := 0
	for _, k := range rec.Keys {
		if k.Status == channel.StatusEnabled {
			keysEnabled++
		}
	}
	v := channelView{
		ID:                 rec.ID,
		OwnerID:            rec.OwnerID,
		OwnerName:          rec.OwnerName,
		Name:               rec.Name,
		Type:               rec.Type,
		Models:             rec.Models,
		Priority:           rec.Priority,
		Weight:             rec.Weight,
		Status:             rec.Status,
		DisabledReason:     rec.DisabledReason,
		Health:             "unknown",
		CreatedAt:          rec.CreatedAt.UTC().Format(time.RFC3339),
		UpdatedAt:          rec.UpdatedAt.UTC().Format(time.RFC3339),
		CanEdit:            canEditChannel(viewer, rec.OwnerID),
		AutoDisable:        rec.AutoDisable,
		KeyPolicy:          rec.KeyPolicy,
		KeysEnabled:        keysEnabled,
		ProxyConfigured:    len(rec.ProxyURLEnc) > 0,
		QuotaConfig:        rec.QuotaConfig.Normalize(),
		QuotaKeyConfigured: len(rec.QuotaKeyEnc) > 0,
		Quota:              channelquota.Unknown(),
	}
	if h.Quota != nil {
		if !channelquota.IsSupported(rec.AsChannel()) {
			v.Quota = channelquota.Unsupported()
		} else {
			v.Quota = h.Quota.Snapshot(rec.ID)
		}
	}
	if h.Health != nil {
		v.Health = h.Health.Health(rec.ID)
	}
	if canEditChannel(viewer, rec.OwnerID) {
		v.BaseURL = rec.BaseURL
		v.ModelMapping = rec.ModelMapping
		v.Keys = h.keyViews(rec.Keys)
	}
	return v
}

func (h *ChannelHandler) keyViews(keys []channel.KeyRecord) []channelKeyView {
	views := make([]channelKeyView, 0, len(keys))
	for _, k := range keys {
		views = append(views, channelKeyView{
			ID:            k.ID,
			Label:         k.Label,
			Hint:          h.keyHint(k.KeyEncrypted),
			Weight:        k.Weight,
			Status:        k.Status,
			DisabledAt:    formatTimePtr(k.DisabledAt),
			DisabledUntil: formatTimePtr(k.DisabledUntil),
			CreatedAt:     k.CreatedAt.UTC().Format(time.RFC3339),
			UpdatedAt:     k.UpdatedAt.UTC().Format(time.RFC3339),
		})
	}
	return views
}

// keyHint drops to empty on a key that cannot be decrypted: one unreadable row
// must not turn the whole channel listing into an error.
func (h *ChannelHandler) keyHint(enc []byte) string {
	if h.Decrypter == nil {
		return ""
	}
	plain, err := h.Decrypter.Decrypt(enc)
	if err != nil {
		return ""
	}
	// Runes, not bytes: slicing bytes could cut a multi-byte code point in half.
	r := []rune(plain)
	if len(r) <= 4 {
		return plain
	}
	return string(r[len(r)-4:])
}

func formatTimePtr(t *time.Time) *string {
	if t == nil {
		return nil
	}
	s := t.UTC().Format(time.RFC3339)
	return &s
}

// canEditChannel is the single source of truth for channel permissions.
func canEditChannel(u *auth.User, ownerID int64) bool {
	if u == nil {
		return false
	}
	return u.IsAdmin() || u.ID == ownerID
}

func (h *ChannelHandler) list(w http.ResponseWriter, r *http.Request) {
	viewer, ok := UserFrom(r.Context())
	if !ok {
		writeAdminError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
		return
	}

	f := channel.Filter{
		Type:  r.URL.Query().Get("type"),
		Model: r.URL.Query().Get("model"),
		Page:  atoiDefault(r.URL.Query().Get("page"), 1),
		Size:  atoiDefault(r.URL.Query().Get("page_size"), 50),
	}
	if v := r.URL.Query().Get("status"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			writeAdminError(w, http.StatusBadRequest, "invalid_request", "status must be 1 or 2")
			return
		}
		f.Status = &n
	}
	if r.URL.Query().Get("mine") == "1" {
		owner := viewer.ID
		f.Owner = &owner
	}

	records, total, err := h.Channels.ListRecords(r.Context(), f)
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, "internal_error", "failed to list channels")
		return
	}

	items := make([]channelView, 0, len(records))
	for _, rec := range records {
		items = append(items, h.newChannelView(rec, viewer))
	}
	writeAdminOK(w, map[string]any{
		"items":     items,
		"total":     total,
		"page":      f.Page,
		"page_size": f.Limit(),
	})
}

type createChannelRequest struct {
	Name         string               `json:"name"`
	Type         string               `json:"type"`
	BaseURL      string               `json:"base_url"`
	Keys         []channelKeyInput    `json:"keys"`
	KeyPolicy    *channel.KeyPolicy   `json:"key_policy"`
	Models       []string             `json:"models"`
	ModelMapping map[string]string    `json:"model_mapping"`
	Priority     *int64               `json:"priority"`
	Weight       *int                 `json:"weight"`
	Status       *int                 `json:"status"`
	AutoDisable  *channel.AutoDisable `json:"auto_disable"`
	ProxyURL     string               `json:"proxy_url"`
	QuotaConfig  *channel.QuotaConfig `json:"quota_config"`
	QuotaKey     string               `json:"quota_key"`
}

// channelKeyInput is one key of a create/update request. On update an entry
// with a non-zero ID keeps the stored secret when Key is empty.
type channelKeyInput struct {
	ID     int64  `json:"id"`
	Label  string `json:"label"`
	Key    string `json:"key"`
	Weight *int   `json:"weight"`
}

func (h *ChannelHandler) create(w http.ResponseWriter, r *http.Request) {
	viewer, ok := UserFrom(r.Context())
	if !ok {
		writeAdminError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
		return
	}

	var req createChannelRequest
	if err := decodeJSON(w, r, &req); err != nil {
		writeAdminError(w, http.StatusBadRequest, "invalid_request", "malformed JSON body")
		return
	}
	if err := validateCreate(req); err != nil {
		writeAdminError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}

	keys, err := h.encryptKeys(req.Keys)
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, "internal_error", "failed to encrypt API key")
		return
	}

	priority := int64(0)
	if req.Priority != nil {
		priority = *req.Priority
	}
	weight := 0
	if req.Weight != nil {
		weight = *req.Weight
	}
	status := channel.StatusEnabled
	if req.Status != nil {
		status = *req.Status
	}

	createParams := channel.CreateParams{
		OwnerID:      viewer.ID,
		Name:         req.Name,
		Type:         req.Type,
		BaseURL:      strings.TrimSuffix(req.BaseURL, "/"),
		Keys:         keys,
		KeyPolicy:    channel.KeyPolicy{}.Normalize(),
		Models:       req.Models,
		ModelMapping: req.ModelMapping,
		Priority:     priority,
		Weight:       weight,
		Status:       status,
		QuotaConfig:  channel.QuotaConfig{},
		Audit:        auditEntry(r, viewer, "channel.create"),
	}
	if req.KeyPolicy != nil {
		createParams.KeyPolicy = req.KeyPolicy.Normalize()
	}
	if req.AutoDisable != nil {
		createParams.AutoDisable = *req.AutoDisable
	}
	if req.QuotaConfig != nil {
		createParams.QuotaConfig = req.QuotaConfig.Normalize()
	}
	if createParams.QuotaConfig.Enabled && quotaNeedsQuotaKey(createParams.QuotaConfig) {
		enc, err := h.Cipher.Encrypt(req.QuotaKey)
		if err != nil {
			writeAdminError(w, http.StatusInternalServerError, "internal_error", "failed to encrypt quota credential")
			return
		}
		createParams.QuotaKeyEnc = enc
	}
	if req.ProxyURL != "" {
		enc, err := h.Cipher.Encrypt(req.ProxyURL)
		if err != nil {
			writeAdminError(w, http.StatusInternalServerError, "internal_error", "failed to encrypt proxy URL")
			return
		}
		createParams.ProxyURLEnc = enc
	}
	rec, err := h.Channels.CreateChannel(r.Context(), createParams)
	switch {
	case errors.Is(err, channel.ErrNameTaken):
		writeAdminError(w, http.StatusConflict, "name_taken", "a channel with that name already exists")
		return
	case err != nil:
		writeAdminError(w, http.StatusInternalServerError, "internal_error", "failed to create channel")
		return
	}

	h.Cache.NotifyChange()
	if h.Quota != nil {
		h.Quota.Invalidate(rec.ID)
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"success": true,
		"data":    h.newChannelView(rec, viewer),
	})
}

func (h *ChannelHandler) get(w http.ResponseWriter, r *http.Request) {
	viewer, ok := UserFrom(r.Context())
	if !ok {
		writeAdminError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
		return
	}
	id, ok := pathID(r)
	if !ok {
		writeAdminError(w, http.StatusBadRequest, "invalid_request", "invalid channel id")
		return
	}

	rec, err := h.Channels.GetChannel(r.Context(), id)
	if errors.Is(err, channel.ErrNotFound) {
		writeAdminError(w, http.StatusNotFound, "not_found", "channel not found")
		return
	}
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, "internal_error", "failed to load channel")
		return
	}
	writeAdminOK(w, h.newChannelView(rec, viewer))
}

type updateChannelRequest struct {
	Name         *string              `json:"name"`
	BaseURL      *string              `json:"base_url"`
	Keys         *[]channelKeyInput   `json:"keys"`
	KeyPolicy    *channel.KeyPolicy   `json:"key_policy"`
	Models       []string             `json:"models"`
	ModelMapping *map[string]string   `json:"model_mapping"`
	Priority     *int64               `json:"priority"`
	Weight       *int                 `json:"weight"`
	Status       *int                 `json:"status"`
	AutoDisable  *channel.AutoDisable `json:"auto_disable"`
	ProxyURL     *string              `json:"proxy_url"`
	QuotaConfig  *channel.QuotaConfig `json:"quota_config"`
	QuotaKey     string               `json:"quota_key"`
}

func (h *ChannelHandler) update(w http.ResponseWriter, r *http.Request) {
	viewer, ok := UserFrom(r.Context())
	if !ok {
		writeAdminError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
		return
	}
	id, ok := pathID(r)
	if !ok {
		writeAdminError(w, http.StatusBadRequest, "invalid_request", "invalid channel id")
		return
	}

	current, err := h.Channels.GetChannel(r.Context(), id)
	if errors.Is(err, channel.ErrNotFound) {
		writeAdminError(w, http.StatusNotFound, "not_found", "channel not found")
		return
	}
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, "internal_error", "failed to load channel")
		return
	}
	if !canEditChannel(viewer, current.OwnerID) {
		writeAdminError(w, http.StatusForbidden, "forbidden", "only the channel owner or an admin can modify this channel")
		return
	}

	var req updateChannelRequest
	if err := decodeJSON(w, r, &req); err != nil {
		writeAdminError(w, http.StatusBadRequest, "invalid_request", "malformed JSON body")
		return
	}
	if err := validateUpdate(req, current); err != nil {
		writeAdminError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}

	params := channel.UpdateParams{
		Name:        req.Name,
		Models:      req.Models,
		Priority:    req.Priority,
		Weight:      req.Weight,
		Status:      req.Status,
		AutoDisable: req.AutoDisable,
		Audit:       auditEntry(r, viewer, "channel.update"),
	}
	if req.BaseURL != nil {
		trimmed := strings.TrimSuffix(*req.BaseURL, "/")
		params.BaseURL = &trimmed
	}
	if req.ModelMapping != nil {
		params.ModelMapping = *req.ModelMapping
	}
	if req.Keys != nil {
		keys, err := h.encryptKeys(*req.Keys)
		if err != nil {
			writeAdminError(w, http.StatusInternalServerError, "internal_error", "failed to encrypt API key")
			return
		}
		params.Keys = keys
	}
	if req.KeyPolicy != nil {
		policy := req.KeyPolicy.Normalize()
		params.KeyPolicy = &policy
	}
	if req.ProxyURL != nil {
		if *req.ProxyURL == "" {
			params.ProxyURLEnc = []byte{} // explicit clear; nil keeps the existing proxy
		} else {
			enc, err := h.Cipher.Encrypt(*req.ProxyURL)
			if err != nil {
				writeAdminError(w, http.StatusInternalServerError, "internal_error", "failed to encrypt proxy URL")
				return
			}
			params.ProxyURLEnc = enc
		}
	}
	if req.QuotaConfig != nil {
		config := req.QuotaConfig.Normalize()
		params.QuotaConfig = &config
		if config.Enabled && quotaNeedsQuotaKey(config) {
			if req.QuotaKey != "" {
				enc, err := h.Cipher.Encrypt(req.QuotaKey)
				if err != nil {
					writeAdminError(w, http.StatusInternalServerError, "internal_error", "failed to encrypt quota credential")
					return
				}
				params.QuotaKeyEnc = enc
			}
		} else {
			params.QuotaKeyEnc = []byte{}
		}
	} else if req.QuotaKey != "" {
		enc, err := h.Cipher.Encrypt(req.QuotaKey)
		if err != nil {
			writeAdminError(w, http.StatusInternalServerError, "internal_error", "failed to encrypt quota credential")
			return
		}
		params.QuotaKeyEnc = enc
	}

	rec, err := h.Channels.UpdateChannel(r.Context(), id, params)
	switch {
	case errors.Is(err, channel.ErrNameTaken):
		writeAdminError(w, http.StatusConflict, "name_taken", "a channel with that name already exists")
		return
	case errors.Is(err, channel.ErrNotFound):
		writeAdminError(w, http.StatusNotFound, "not_found", "channel not found")
		return
	case errors.Is(err, channel.ErrKeyNotFound):
		// A concurrent edit removed a key this request still references.
		writeAdminError(w, http.StatusConflict, "key_not_found", "a referenced key no longer belongs to this channel")
		return
	case errors.Is(err, channel.ErrNoKeys):
		writeAdminError(w, http.StatusBadRequest, "invalid_request", "a channel requires at least one API key")
		return
	case err != nil:
		writeAdminError(w, http.StatusInternalServerError, "internal_error", "failed to update channel")
		return
	}

	h.Cache.NotifyChange()
	if h.Quota != nil {
		h.Quota.Invalidate(rec.ID)
	}
	writeAdminOK(w, h.newChannelView(rec, viewer))
}

func (h *ChannelHandler) remove(w http.ResponseWriter, r *http.Request) {
	viewer, ok := UserFrom(r.Context())
	if !ok {
		writeAdminError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
		return
	}
	id, ok := pathID(r)
	if !ok {
		writeAdminError(w, http.StatusBadRequest, "invalid_request", "invalid channel id")
		return
	}

	current, err := h.Channels.GetChannel(r.Context(), id)
	if errors.Is(err, channel.ErrNotFound) {
		writeAdminError(w, http.StatusNotFound, "not_found", "channel not found")
		return
	}
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, "internal_error", "failed to load channel")
		return
	}
	if !canEditChannel(viewer, current.OwnerID) {
		writeAdminError(w, http.StatusForbidden, "forbidden", "only the channel owner or an admin can delete this channel")
		return
	}

	rec, err := h.Channels.DisableChannel(r.Context(), id, channel.DisableReasonManual, auditEntry(r, viewer, "channel.delete"))
	if errors.Is(err, channel.ErrNotFound) {
		writeAdminError(w, http.StatusNotFound, "not_found", "channel not found")
		return
	}
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, "internal_error", "failed to delete channel")
		return
	}

	h.Cache.NotifyChange()
	if h.Quota != nil {
		h.Quota.Invalidate(rec.ID)
	}
	writeAdminOK(w, h.newChannelView(rec, viewer))
}

func (h *ChannelHandler) enableKey(w http.ResponseWriter, r *http.Request) {
	h.setKeyStatus(w, r, channel.StatusEnabled, "channel_key.enable")
}

func (h *ChannelHandler) disableKey(w http.ResponseWriter, r *http.Request) {
	h.setKeyStatus(w, r, channel.StatusDisabled, "channel_key.disable")
}

// setKeyStatus is the manual counterpart of the relay's key auto-disable: an
// operator pulls one key out of the pool or puts a cooled-down key back.
func (h *ChannelHandler) setKeyStatus(w http.ResponseWriter, r *http.Request, status int, action string) {
	viewer, ok := UserFrom(r.Context())
	if !ok {
		writeAdminError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
		return
	}
	id, ok := pathID(r)
	if !ok {
		writeAdminError(w, http.StatusBadRequest, "invalid_request", "invalid channel id")
		return
	}
	keyID, err := strconv.ParseInt(r.PathValue("keyId"), 10, 64)
	if err != nil || keyID <= 0 {
		writeAdminError(w, http.StatusBadRequest, "invalid_request", "invalid channel key id")
		return
	}

	current, err := h.Channels.GetChannel(r.Context(), id)
	if errors.Is(err, channel.ErrNotFound) {
		writeAdminError(w, http.StatusNotFound, "not_found", "channel not found")
		return
	}
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, "internal_error", "failed to load channel")
		return
	}
	if !canEditChannel(viewer, current.OwnerID) {
		writeAdminError(w, http.StatusForbidden, "forbidden", "only the channel owner or an admin can modify this channel")
		return
	}

	rec, err := h.Channels.SetChannelKeyStatus(r.Context(), id, keyID, status, auditEntry(r, viewer, action))
	if errors.Is(err, channel.ErrKeyNotFound) {
		writeAdminError(w, http.StatusNotFound, "not_found", "channel key not found")
		return
	}
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, "internal_error", "failed to update channel key")
		return
	}

	h.Cache.NotifyChange()
	if h.Quota != nil {
		h.Quota.Invalidate(rec.ID)
	}
	writeAdminOK(w, h.newChannelView(rec, viewer))
}

type testChannelRequest struct {
	Model string `json:"model"`
	// KeyID narrows the test to one key of the pool; zero means the primary key.
	KeyID  int64  `json:"key_id"`
	Prompt string `json:"prompt"`
}

func (h *ChannelHandler) testConnectivity(w http.ResponseWriter, r *http.Request) {
	viewer, ok := UserFrom(r.Context())
	if !ok {
		writeAdminError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
		return
	}
	id, ok := pathID(r)
	if !ok {
		writeAdminError(w, http.StatusBadRequest, "invalid_request", "invalid channel id")
		return
	}

	rec, err := h.Channels.GetChannel(r.Context(), id)
	if errors.Is(err, channel.ErrNotFound) {
		writeAdminError(w, http.StatusNotFound, "not_found", "channel not found")
		return
	}
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, "internal_error", "failed to load channel")
		return
	}
	if !canEditChannel(viewer, rec.OwnerID) {
		writeAdminError(w, http.StatusForbidden, "forbidden", "only the channel owner or an admin can test this channel")
		return
	}
	if h.Tester == nil || h.Decrypter == nil {
		writeAdminError(w, http.StatusServiceUnavailable, "unavailable", "channel tester is not configured")
		return
	}

	var req testChannelRequest
	if err := decodeJSON(w, r, &req); err != nil && !errors.Is(err, io.EOF) {
		writeAdminError(w, http.StatusBadRequest, "invalid_request", "malformed JSON body")
		return
	}

	key, ok := probeKey(rec, req.KeyID)
	if !ok {
		writeAdminError(w, http.StatusBadRequest, "invalid_request", "key_id does not belong to this channel")
		return
	}
	apiKey, err := h.Decrypter.Decrypt(key.KeyEncrypted)
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, "internal_error", "failed to decrypt channel API key")
		return
	}
	ch := rec.AsChannel()
	ch.Keys = []channel.Key{{ID: key.ID, Secret: apiKey, Status: channel.StatusEnabled}}
	if len(rec.ProxyURLEnc) > 0 {
		proxyURL, err := h.Decrypter.Decrypt(rec.ProxyURLEnc)
		if err != nil {
			writeAdminError(w, http.StatusInternalServerError, "internal_error", "failed to decrypt channel proxy")
			return
		}
		ch.ProxyURL = proxyURL
	}

	res := h.Tester.TestChannel(r.Context(), ch, req.Model, req.Prompt)
	writeAdminOK(w, res)
}

func (h *ChannelHandler) models(w http.ResponseWriter, r *http.Request) {
	models, err := h.Models.ListModels(r.Context())
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, "internal_error", "failed to list models")
		return
	}
	if models == nil {
		models = []string{}
	}
	writeAdminOK(w, map[string]any{"items": models})
}

// Validation helpers.

var channelNamePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)

func validateCreate(req createChannelRequest) error {
	if !channelNamePattern.MatchString(req.Name) {
		return errors.New("name must be 1-128 characters of letters, digits, dot, underscore or dash")
	}
	if !channel.Protocol(req.Type).Valid() {
		return errors.New("type must be openai, claude or gemini")
	}
	if err := validateBaseURL(req.BaseURL); err != nil {
		return err
	}
	if err := validateKeys(req.Keys, nil); err != nil {
		return err
	}
	if req.KeyPolicy != nil {
		if err := validateKeyPolicy(*req.KeyPolicy); err != nil {
			return err
		}
	}
	if err := validateModels(req.Models, req.ModelMapping); err != nil {
		return err
	}
	if req.Weight != nil && (*req.Weight < 0 || *req.Weight > 1000) {
		return errors.New("weight must be between 0 and 1000")
	}
	if req.Status != nil && (*req.Status != channel.StatusEnabled && *req.Status != channel.StatusDisabled) {
		return errors.New("status must be 1 or 2")
	}
	if req.AutoDisable != nil {
		if err := validateAutoDisable(*req.AutoDisable); err != nil {
			return err
		}
	}
	if err := validateProxyURL(req.ProxyURL); err != nil {
		return err
	}
	if req.QuotaConfig != nil || req.QuotaKey != "" {
		config := channel.QuotaConfig{}
		if req.QuotaConfig != nil {
			config = req.QuotaConfig.Normalize()
		}
		if err := validateQuotaConfig(config, false, req.QuotaKey); err != nil {
			return err
		}
	}
	return nil
}

// validateProxyURL accepts empty (direct) or http/https/socks5/socks5h URLs.
func validateProxyURL(raw string) error {
	if raw == "" {
		return nil
	}
	if len(raw) > 2048 {
		return errors.New("proxy_url is too long")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return errors.New("proxy_url must be a valid URL")
	}
	switch u.Scheme {
	case "http", "https", "socks5", "socks5h":
	default:
		return errors.New("proxy_url scheme must be http, https, socks5 or socks5h")
	}
	if u.Host == "" {
		return errors.New("proxy_url must include a host")
	}
	return nil
}

func validateAutoDisable(ad channel.AutoDisable) error {
	if ad.Threshold < 1 || ad.Threshold > 1000 {
		return errors.New("auto_disable.threshold must be between 1 and 1000")
	}
	if ad.LatencySeconds < 0 || ad.LatencySeconds > 3600 {
		return errors.New("auto_disable.latency_seconds must be between 0 and 3600")
	}
	if len(ad.StatusCodes) > 50 {
		return errors.New("auto_disable.status_codes accepts at most 50 entries")
	}
	for _, code := range ad.StatusCodes {
		if code < 100 || code > 599 {
			return errors.New("auto_disable.status_codes entries must be HTTP status codes (100-599)")
		}
	}
	if len(ad.Keywords) > 50 {
		return errors.New("auto_disable.keywords accepts at most 50 entries")
	}
	for _, kw := range ad.Keywords {
		if strings.TrimSpace(kw) == "" || utf8.RuneCountInString(kw) > 128 {
			return errors.New("auto_disable.keywords entries must be 1-128 non-blank characters")
		}
	}
	return nil
}

// validateKeys checks one submitted pool. current is nil on create, where no
// stored key can be referenced and every entry must carry its secret.
func validateKeys(keys []channelKeyInput, current *channel.Record) error {
	if len(keys) == 0 || len(keys) > 64 {
		return errors.New("keys must contain 1-64 entries")
	}
	seenSecret := make(map[string]bool, len(keys))
	seenID := make(map[int64]bool, len(keys))
	for i, k := range keys {
		if utf8.RuneCountInString(k.Label) > 128 || strings.ContainsAny(k.Label, "\r\n") {
			return fmt.Errorf("keys[%d].label must be at most 128 characters without newlines", i)
		}
		weight := 0
		if k.Weight != nil {
			weight = *k.Weight
		}
		if weight < 0 || weight > 1000 {
			return fmt.Errorf("keys[%d].weight must be between 0 and 1000", i)
		}
		if k.Key != "" || k.ID == 0 || current == nil {
			if utf8.RuneCountInString(k.Key) < 8 || utf8.RuneCountInString(k.Key) > 4096 || strings.ContainsAny(k.Key, "\r\n") {
				return fmt.Errorf("keys[%d].key must be 8-4096 characters without newlines", i)
			}
			if seenSecret[k.Key] {
				return errors.New("keys contain a duplicate secret")
			}
			seenSecret[k.Key] = true
		}
		if k.ID != 0 {
			if current == nil {
				return fmt.Errorf("keys[%d].id must be omitted when creating a channel", i)
			}
			if _, ok := current.KeyByID(k.ID); !ok {
				return fmt.Errorf("keys[%d].id does not belong to this channel", i)
			}
			if seenID[k.ID] {
				return fmt.Errorf("keys[%d].id appears more than once", i)
			}
			seenID[k.ID] = true
		}
	}
	return nil
}

// validateKeyPolicy checks the raw request value.
//
// Normalize fills in the documented defaults, but it also silently replaces an
// unknown strategy and clamps out-of-range numbers, so validating the
// normalized copy would accept both. Zero is treated as "omitted" for the
// fields that have a non-zero default; a negative or over-range number is an
// explicit mistake and must be rejected rather than repaired.
func validateKeyPolicy(raw channel.KeyPolicy) error {
	if raw.Strategy != "" && !channel.ValidKeyStrategy(raw.Strategy) {
		return errors.New("key_policy.strategy must be round_robin, weighted_round_robin, random, weighted_random or least_used")
	}
	if raw.AutoDisable.Threshold < 0 || raw.AutoDisable.Threshold > 1000 {
		return errors.New("key_policy.auto_disable.threshold must be between 1 and 1000")
	}
	if raw.CooldownMinutes < 0 || raw.CooldownMinutes > 10080 {
		return errors.New("key_policy.cooldown_minutes must be between 0 and 10080")
	}
	p := raw.Normalize()
	if len(p.AutoDisable.StatusCodes) > 50 {
		return errors.New("key_policy.auto_disable.status_codes accepts at most 50 entries")
	}
	for _, code := range p.AutoDisable.StatusCodes {
		if code < 100 || code > 599 {
			return errors.New("key_policy.auto_disable.status_codes entries must be HTTP status codes (100-599)")
		}
	}
	if len(p.AutoDisable.Keywords) > 50 {
		return errors.New("key_policy.auto_disable.keywords accepts at most 50 entries")
	}
	for _, kw := range p.AutoDisable.Keywords {
		if strings.TrimSpace(kw) == "" || utf8.RuneCountInString(kw) > 128 {
			return errors.New("key_policy.auto_disable.keywords entries must be 1-128 non-blank characters")
		}
	}
	return nil
}

// encryptKeys seals every secret the client sent. An entry that keeps its
// stored secret stays nil so the store leaves that column alone.
func (h *ChannelHandler) encryptKeys(inputs []channelKeyInput) ([]channel.KeyChange, error) {
	changes := make([]channel.KeyChange, 0, len(inputs))
	for _, in := range inputs {
		change := channel.KeyChange{ID: in.ID, Label: in.Label}
		if in.Weight != nil {
			change.Weight = *in.Weight
		}
		if in.Key != "" {
			enc, err := h.Cipher.Encrypt(in.Key)
			if err != nil {
				return nil, err
			}
			change.KeyEncrypted = enc
		}
		changes = append(changes, change)
	}
	return changes, nil
}

func validateUpdate(req updateChannelRequest, current *channel.Record) error {
	if req.Name != nil && !channelNamePattern.MatchString(*req.Name) {
		return errors.New("name must be 1-128 characters of letters, digits, dot, underscore or dash")
	}
	if req.BaseURL != nil {
		if err := validateBaseURL(*req.BaseURL); err != nil {
			return err
		}
	}
	if req.Keys != nil {
		if err := validateKeys(*req.Keys, current); err != nil {
			return err
		}
	}
	if req.KeyPolicy != nil {
		if err := validateKeyPolicy(*req.KeyPolicy); err != nil {
			return err
		}
	}
	if req.Models != nil {
		mapping := current.ModelMapping
		if req.ModelMapping != nil {
			mapping = *req.ModelMapping
		}
		if err := validateModels(req.Models, mapping); err != nil {
			return err
		}
	} else if req.ModelMapping != nil {
		if err := validateModels(current.Models, *req.ModelMapping); err != nil {
			return err
		}
	}
	if req.Weight != nil && (*req.Weight < 0 || *req.Weight > 1000) {
		return errors.New("weight must be between 0 and 1000")
	}
	if req.Status != nil && (*req.Status != channel.StatusEnabled && *req.Status != channel.StatusDisabled) {
		return errors.New("status must be 1 or 2")
	}
	if req.AutoDisable != nil {
		if err := validateAutoDisable(*req.AutoDisable); err != nil {
			return err
		}
	}
	if req.ProxyURL != nil {
		if err := validateProxyURL(*req.ProxyURL); err != nil {
			return err
		}
	}
	if req.QuotaConfig != nil || req.QuotaKey != "" {
		config := current.QuotaConfig.Normalize()
		if req.QuotaConfig != nil {
			config = req.QuotaConfig.Normalize()
		}
		if err := validateQuotaConfig(config, len(current.QuotaKeyEnc) > 0, req.QuotaKey); err != nil {
			return err
		}
	}
	return nil
}

func validateQuotaConfig(config channel.QuotaConfig, hasStoredKey bool, suppliedKey string) error {
	if err := config.Validate(); err != nil {
		return err
	}
	if suppliedKey != "" {
		if len(suppliedKey) < 8 || len(suppliedKey) > 4096 || strings.ContainsAny(suppliedKey, "\r\n") {
			return errors.New("quota_key must be 8-4096 characters without newlines")
		}
		if !config.Enabled || config.AuthSource != channel.QuotaAuthCustomKey {
			return errors.New("quota_key requires enabled custom_key authentication")
		}
	}
	if quotaNeedsQuotaKey(config) && !hasStoredKey && suppliedKey == "" {
		return errors.New("quota_key is required for custom_key authentication")
	}
	return nil
}

func quotaNeedsChannelKey(config channel.QuotaConfig) bool {
	if !config.Enabled {
		return true
	}
	if config.Mode == channel.QuotaModeScript {
		return strings.Contains(config.Script, "{{apiKey}}")
	}
	return config.AuthSource == channel.QuotaAuthChannelKey
}

func quotaNeedsQuotaKey(config channel.QuotaConfig) bool {
	if !config.Enabled {
		return false
	}
	if config.Mode == channel.QuotaModeScript {
		return strings.Contains(config.Script, "{{quotaKey}}")
	}
	return config.AuthSource == channel.QuotaAuthCustomKey
}

func validateBaseURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return errors.New("base_url must be a valid URL")
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return errors.New("base_url must use http or https")
	}
	if u.Host == "" {
		return errors.New("base_url must include a host")
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return errors.New("base_url must not contain a query or fragment")
	}
	return nil
}

func validateModels(models []string, mapping map[string]string) error {
	if len(models) == 0 {
		return errors.New("models must not be empty")
	}
	seen := make(map[string]bool, len(models))
	for _, m := range models {
		if strings.TrimSpace(m) == "" || len(m) > 255 {
			return errors.New("each model name must be 1-255 characters")
		}
		if seen[m] {
			return fmt.Errorf("duplicate model %q", m)
		}
		seen[m] = true
	}
	for public, upstream := range mapping {
		if strings.TrimSpace(public) == "" || len(public) > 255 {
			return errors.New("each model_mapping key must be 1-255 characters")
		}
		if strings.TrimSpace(upstream) == "" || len(upstream) > 255 {
			return errors.New("each model_mapping value must be 1-255 characters")
		}
	}
	return nil
}

func auditEntry(r *http.Request, u *auth.User, action string) channel.AuditEntry {
	// Prefer the address resolved once by the ClientIP middleware so the audit
	// trail matches rate limiting and usage records under a trusted proxy.
	ip, ok := ClientIPFrom(r.Context())
	if !ok {
		ip = clientIP(r, false)
	}
	return channel.AuditEntry{
		ActorUserID: u.ID,
		Action:      action,
		IP:          ip,
	}
}

func pathID(r *http.Request) (int64, bool) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		return 0, false
	}
	return id, true
}

func atoiDefault(s string, def int) int {
	n, err := strconv.Atoi(s)
	if err != nil || n <= 0 {
		return def
	}
	return n
}
