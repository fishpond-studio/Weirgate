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

	"github.com/fishpond-studio/Weirgate/internal/auth"
	"github.com/fishpond-studio/Weirgate/internal/channel"
	"github.com/fishpond-studio/Weirgate/internal/relay"
)

// ChannelRepository is the persistence surface the handler needs.
type ChannelRepository interface {
	CreateChannel(ctx context.Context, p channel.CreateParams) (*channel.Record, error)
	UpdateChannel(ctx context.Context, id int64, p channel.UpdateParams) (*channel.Record, error)
	DisableChannel(ctx context.Context, id int64, audit channel.AuditEntry) (*channel.Record, error)
	GetChannel(ctx context.Context, id int64) (*channel.Record, error)
	ListRecords(ctx context.Context, f channel.Filter) ([]*channel.Record, int64, error)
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

// RegisterRoutes mounts channel endpoints on mux. Channel configuration is
// admin-only; normal users see abstracted metrics via /api/model-stats.
func (h *ChannelHandler) RegisterRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/channels", requireAdmin(h.list))
	mux.HandleFunc("POST /api/channels", requireAdmin(h.create))
	mux.HandleFunc("GET /api/channels/{id}", requireAdmin(h.get))
	mux.HandleFunc("PUT /api/channels/{id}", requireAdmin(h.update))
	mux.HandleFunc("DELETE /api/channels/{id}", requireAdmin(h.remove))
	mux.HandleFunc("POST /api/channels/{id}/test", requireAdmin(h.testConnectivity))
	mux.HandleFunc("POST /api/channels/fetch-models", requireAdmin(h.fetchModels))
	mux.HandleFunc("POST /api/channels/test", requireAdmin(h.testTransient))
	mux.HandleFunc("GET /api/models", requireAdmin(h.models))
}

// channelView is the wire shape; base_url and model_mapping are owner/admin only.
type channelView struct {
	ID           int64             `json:"id"`
	OwnerID      int64             `json:"owner_id"`
	OwnerName    string            `json:"owner_name"`
	Name         string            `json:"name"`
	Type         string            `json:"type"`
	Models       []string          `json:"models"`
	Priority     int64             `json:"priority"`
	Weight       int               `json:"weight"`
	Status       int               `json:"status"`
	Health       string            `json:"health"`
	CreatedAt    string            `json:"created_at"`
	UpdatedAt    string            `json:"updated_at"`
	CanEdit      bool              `json:"can_edit"`
	BaseURL      string            `json:"base_url,omitempty"`
	ModelMapping map[string]string `json:"model_mapping,omitempty"`
}

func (h *ChannelHandler) newChannelView(rec *channel.Record, viewer *auth.User) channelView {
	v := channelView{
		ID:        rec.ID,
		OwnerID:   rec.OwnerID,
		OwnerName: rec.OwnerName,
		Name:      rec.Name,
		Type:      rec.Type,
		Models:    rec.Models,
		Priority:  rec.Priority,
		Weight:    rec.Weight,
		Status:    rec.Status,
		Health:    "unknown",
		CreatedAt: rec.CreatedAt.UTC().Format(time.RFC3339),
		UpdatedAt: rec.UpdatedAt.UTC().Format(time.RFC3339),
		CanEdit:   canEditChannel(viewer, rec.OwnerID),
	}
	if h.Health != nil {
		v.Health = h.Health.Health(rec.ID)
	}
	if canEditChannel(viewer, rec.OwnerID) {
		v.BaseURL = rec.BaseURL
		v.ModelMapping = rec.ModelMapping
	}
	return v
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
	Name         string            `json:"name"`
	Type         string            `json:"type"`
	BaseURL      string            `json:"base_url"`
	APIKey       string            `json:"api_key"`
	Models       []string          `json:"models"`
	ModelMapping map[string]string `json:"model_mapping"`
	Priority     *int64            `json:"priority"`
	Weight       *int              `json:"weight"`
	Status       *int              `json:"status"`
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

	enc, err := h.Cipher.Encrypt(req.APIKey)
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

	rec, err := h.Channels.CreateChannel(r.Context(), channel.CreateParams{
		OwnerID:      viewer.ID,
		Name:         req.Name,
		Type:         req.Type,
		BaseURL:      strings.TrimSuffix(req.BaseURL, "/"),
		KeyEncrypted: enc,
		Models:       req.Models,
		ModelMapping: req.ModelMapping,
		Priority:     priority,
		Weight:       weight,
		Status:       status,
		Audit:        auditEntry(r, viewer, "channel.create"),
	})
	switch {
	case errors.Is(err, channel.ErrNameTaken):
		writeAdminError(w, http.StatusConflict, "name_taken", "a channel with that name already exists")
		return
	case err != nil:
		writeAdminError(w, http.StatusInternalServerError, "internal_error", "failed to create channel")
		return
	}

	h.Cache.NotifyChange()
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
	Name         *string            `json:"name"`
	BaseURL      *string            `json:"base_url"`
	APIKey       *string            `json:"api_key"`
	Models       []string           `json:"models"`
	ModelMapping *map[string]string `json:"model_mapping"`
	Priority     *int64             `json:"priority"`
	Weight       *int               `json:"weight"`
	Status       *int               `json:"status"`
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
		Name:     req.Name,
		Models:   req.Models,
		Priority: req.Priority,
		Weight:   req.Weight,
		Status:   req.Status,
		Audit:    auditEntry(r, viewer, "channel.update"),
	}
	if req.BaseURL != nil {
		trimmed := strings.TrimSuffix(*req.BaseURL, "/")
		params.BaseURL = &trimmed
	}
	if req.ModelMapping != nil {
		params.ModelMapping = *req.ModelMapping
	}
	if req.APIKey != nil && *req.APIKey != "" {
		enc, err := h.Cipher.Encrypt(*req.APIKey)
		if err != nil {
			writeAdminError(w, http.StatusInternalServerError, "internal_error", "failed to encrypt API key")
			return
		}
		params.KeyEncrypted = enc
	}

	rec, err := h.Channels.UpdateChannel(r.Context(), id, params)
	switch {
	case errors.Is(err, channel.ErrNameTaken):
		writeAdminError(w, http.StatusConflict, "name_taken", "a channel with that name already exists")
		return
	case errors.Is(err, channel.ErrNotFound):
		writeAdminError(w, http.StatusNotFound, "not_found", "channel not found")
		return
	case err != nil:
		writeAdminError(w, http.StatusInternalServerError, "internal_error", "failed to update channel")
		return
	}

	h.Cache.NotifyChange()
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

	rec, err := h.Channels.DisableChannel(r.Context(), id, auditEntry(r, viewer, "channel.delete"))
	if errors.Is(err, channel.ErrNotFound) {
		writeAdminError(w, http.StatusNotFound, "not_found", "channel not found")
		return
	}
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, "internal_error", "failed to delete channel")
		return
	}

	h.Cache.NotifyChange()
	writeAdminOK(w, h.newChannelView(rec, viewer))
}

type testChannelRequest struct {
	Model  string `json:"model"`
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

	apiKey, err := h.Decrypter.Decrypt(rec.KeyEncrypted)
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, "internal_error", "failed to decrypt channel API key")
		return
	}
	ch := rec.AsChannel()
	ch.APIKey = apiKey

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
	if len(req.APIKey) < 8 {
		return errors.New("api_key must be at least 8 characters")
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
	return nil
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
	if req.APIKey != nil && *req.APIKey != "" && len(*req.APIKey) < 8 {
		return errors.New("api_key must be at least 8 characters")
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
	return nil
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
	for public := range mapping {
		if !seen[public] {
			return fmt.Errorf("model_mapping key %q is not in models", public)
		}
	}
	return nil
}

func auditEntry(r *http.Request, u *auth.User, action string) channel.AuditEntry {
	return channel.AuditEntry{
		ActorUserID: u.ID,
		Action:      action,
		IP:          clientIP(r, false),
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
