package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"

	"github.com/fishpond-studio/Weirgate/internal/channel"
)

// RuleRepository is the persistence surface for channel rules.
type RuleRepository interface {
	RulesForChannel(ctx context.Context, channelID int64) ([]channel.Rule, error)
	RuleByID(ctx context.Context, ruleID int64) (*channel.Rule, error)
	CreateRule(ctx context.Context, channelID, createdBy int64, ruleType channel.RuleType, config json.RawMessage, enabled bool, audit channel.AuditEntry) (*channel.Rule, error)
	UpdateRule(ctx context.Context, ruleID int64, config json.RawMessage, enabled *bool, audit channel.AuditEntry) (*channel.Rule, error)
	DeleteRule(ctx context.Context, ruleID int64, audit channel.AuditEntry) (int64, error)
}

// RuleHandler serves channel rule endpoints.
type RuleHandler struct {
	Rules    RuleRepository
	Channels ChannelRepository
	Cache    CacheNotifier
}

// RegisterRoutes mounts rule endpoints. Rules are part of channel
// configuration and follow its admin-only permission.
func (h *RuleHandler) RegisterRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/channels/{id}/rules", requireAdmin(h.list))
	mux.HandleFunc("POST /api/channels/{id}/rules", requireAdmin(h.create))
	mux.HandleFunc("PUT /api/rules/{id}", requireAdmin(h.update))
	mux.HandleFunc("DELETE /api/rules/{id}", requireAdmin(h.remove))
}

type ruleView struct {
	ID        int64           `json:"id"`
	ChannelID int64           `json:"channel_id"`
	Type      string          `json:"rule_type"`
	Config    json.RawMessage `json:"config"`
	Enabled   bool            `json:"enabled"`
}

func newRuleView(r *channel.Rule) ruleView {
	cfg := r.Config
	if len(cfg) == 0 {
		cfg = json.RawMessage(`{}`)
	}
	return ruleView{ID: r.ID, ChannelID: r.ChannelID, Type: string(r.Type), Config: cfg, Enabled: r.Enabled}
}

// list is readable by any signed-in user: the shared pool should be transparent
// so operators can see why a channel is being skipped.
func (h *RuleHandler) list(w http.ResponseWriter, r *http.Request) {
	channelID, ok := pathID(r)
	if !ok {
		writeAdminError(w, http.StatusBadRequest, "invalid_request", "invalid channel id")
		return
	}

	rules, err := h.Rules.RulesForChannel(r.Context(), channelID)
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, "internal_error", "failed to list rules")
		return
	}

	items := make([]ruleView, 0, len(rules))
	for i := range rules {
		items = append(items, newRuleView(&rules[i]))
	}
	writeAdminOK(w, map[string]any{"items": items})
}

type createRuleRequest struct {
	Type    string          `json:"rule_type"`
	Config  json.RawMessage `json:"config"`
	Enabled *bool           `json:"enabled"`
}

func (h *RuleHandler) create(w http.ResponseWriter, r *http.Request) {
	viewer, ok := UserFrom(r.Context())
	if !ok {
		writeAdminError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
		return
	}
	channelID, ok := pathID(r)
	if !ok {
		writeAdminError(w, http.StatusBadRequest, "invalid_request", "invalid channel id")
		return
	}

	ch, err := h.Channels.GetChannel(r.Context(), channelID)
	if errors.Is(err, channel.ErrNotFound) {
		writeAdminError(w, http.StatusNotFound, "not_found", "channel not found")
		return
	}
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, "internal_error", "failed to load channel")
		return
	}
	if !canEditChannel(viewer, ch.OwnerID) {
		writeAdminError(w, http.StatusForbidden, "forbidden", "only the channel owner or an admin can modify its rules")
		return
	}

	var req createRuleRequest
	if err := decodeJSON(w, r, &req); err != nil {
		writeAdminError(w, http.StatusBadRequest, "invalid_request", "malformed JSON body")
		return
	}
	if err := validateRule(req.Type, req.Config); err != nil {
		writeAdminError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}

	enabled := true
	if req.Enabled != nil {
		enabled = *req.Enabled
	}

	rule, err := h.Rules.CreateRule(r.Context(), channelID, viewer.ID, channel.RuleType(req.Type), req.Config, enabled,
		auditEntry(r, viewer, "rule.create"))
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, "internal_error", "failed to create rule")
		return
	}

	h.Cache.NotifyChange()
	writeJSON(w, http.StatusCreated, map[string]any{"success": true, "data": newRuleView(rule)})
}

type updateRuleRequest struct {
	Config  json.RawMessage `json:"config"`
	Enabled *bool           `json:"enabled"`
}

func (h *RuleHandler) update(w http.ResponseWriter, r *http.Request) {
	viewer, ok := UserFrom(r.Context())
	if !ok {
		writeAdminError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
		return
	}
	ruleID, ok := pathID(r)
	if !ok {
		writeAdminError(w, http.StatusBadRequest, "invalid_request", "invalid rule id")
		return
	}

	current, err := h.Rules.RuleByID(r.Context(), ruleID)
	if errors.Is(err, channel.ErrRuleNotFound) {
		writeAdminError(w, http.StatusNotFound, "not_found", "rule not found")
		return
	}
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, "internal_error", "failed to load rule")
		return
	}

	ch, err := h.Channels.GetChannel(r.Context(), current.ChannelID)
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, "internal_error", "failed to load channel")
		return
	}
	if !canEditChannel(viewer, ch.OwnerID) {
		writeAdminError(w, http.StatusForbidden, "forbidden", "only the channel owner or an admin can modify its rules")
		return
	}

	var req updateRuleRequest
	if err := decodeJSON(w, r, &req); err != nil {
		writeAdminError(w, http.StatusBadRequest, "invalid_request", "malformed JSON body")
		return
	}
	if len(req.Config) > 0 {
		if err := validateRule(string(current.Type), req.Config); err != nil {
			writeAdminError(w, http.StatusBadRequest, "invalid_request", err.Error())
			return
		}
	}

	rule, err := h.Rules.UpdateRule(r.Context(), ruleID, req.Config, req.Enabled,
		auditEntry(r, viewer, "rule.update"))
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, "internal_error", "failed to update rule")
		return
	}

	h.Cache.NotifyChange()
	writeAdminOK(w, newRuleView(rule))
}

func (h *RuleHandler) remove(w http.ResponseWriter, r *http.Request) {
	viewer, ok := UserFrom(r.Context())
	if !ok {
		writeAdminError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
		return
	}
	ruleID, ok := pathID(r)
	if !ok {
		writeAdminError(w, http.StatusBadRequest, "invalid_request", "invalid rule id")
		return
	}

	current, err := h.Rules.RuleByID(r.Context(), ruleID)
	if errors.Is(err, channel.ErrRuleNotFound) {
		writeAdminError(w, http.StatusNotFound, "not_found", "rule not found")
		return
	}
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, "internal_error", "failed to load rule")
		return
	}

	ch, err := h.Channels.GetChannel(r.Context(), current.ChannelID)
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, "internal_error", "failed to load channel")
		return
	}
	if !canEditChannel(viewer, ch.OwnerID) {
		writeAdminError(w, http.StatusForbidden, "forbidden", "only the channel owner or an admin can modify its rules")
		return
	}

	if _, err := h.Rules.DeleteRule(r.Context(), ruleID, auditEntry(r, viewer, "rule.delete")); err != nil {
		if errors.Is(err, channel.ErrRuleNotFound) {
			writeAdminError(w, http.StatusNotFound, "not_found", "rule not found")
			return
		}
		writeAdminError(w, http.StatusInternalServerError, "internal_error", "failed to delete rule")
		return
	}

	h.Cache.NotifyChange()
	writeAdminOK(w, nil)
}
