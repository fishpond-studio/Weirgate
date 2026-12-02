package httpapi

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/fishpond-studio/Weirgate/internal/channel"
	"github.com/fishpond-studio/Weirgate/internal/channelquota"
)

type refreshChannelQuotasRequest struct {
	IDs []int64 `json:"ids"`
}

type testChannelQuotaRequest struct {
	ChannelID   int64               `json:"channel_id"`
	KeyID       int64               `json:"key_id"`
	BaseURL     string              `json:"base_url"`
	APIKey      string              `json:"api_key"`
	ProxyURL    string              `json:"proxy_url"`
	QuotaKey    string              `json:"quota_key"`
	QuotaConfig channel.QuotaConfig `json:"quota_config"`
}

const quotaRefreshConcurrency = 4

var quotaRefreshSlots = make(chan struct{}, quotaRefreshConcurrency)

func (h *ChannelHandler) getQuota(w http.ResponseWriter, r *http.Request) {
	if h.Quota == nil {
		writeAdminError(w, http.StatusServiceUnavailable, "unavailable", "channel quota service is not configured")
		return
	}
	id, ok := pathID(r)
	if !ok {
		writeAdminError(w, http.StatusBadRequest, "invalid_request", "invalid channel id")
		return
	}
	rec, err := h.Channels.GetChannel(r.Context(), id)
	if err != nil {
		if errors.Is(err, channel.ErrNotFound) {
			writeAdminError(w, http.StatusNotFound, "not_found", "channel not found")
			return
		}
		writeAdminError(w, http.StatusInternalServerError, "internal_error", "failed to load channel")
		return
	}
	if !channelquota.IsSupported(rec.AsChannel()) {
		writeAdminOK(w, channelquota.Unsupported())
		return
	}
	writeAdminOK(w, h.Quota.Snapshot(id))
}

func (h *ChannelHandler) refreshQuota(w http.ResponseWriter, r *http.Request) {
	if h.Quota == nil {
		writeAdminError(w, http.StatusServiceUnavailable, "unavailable", "channel quota service is not configured")
		return
	}
	id, ok := pathID(r)
	if !ok {
		writeAdminError(w, http.StatusBadRequest, "invalid_request", "invalid channel id")
		return
	}
	rec, err := h.Channels.GetChannel(r.Context(), id)
	if err != nil {
		if errors.Is(err, channel.ErrNotFound) {
			writeAdminError(w, http.StatusNotFound, "not_found", "channel not found")
			return
		}
		writeAdminError(w, http.StatusInternalServerError, "internal_error", "failed to load channel")
		return
	}
	if !channelquota.IsSupported(rec.AsChannel()) {
		writeAdminOK(w, channelquota.Unsupported())
		return
	}
	ch, failure := h.resolveQuotaChannel(rec, 0)
	if failure != nil {
		writeAdminOK(w, *failure)
		return
	}
	writeAdminOK(w, h.Quota.ForceRefresh(r.Context(), ch))
}

func (h *ChannelHandler) refreshQuotas(w http.ResponseWriter, r *http.Request) {
	if h.Quota == nil {
		writeAdminError(w, http.StatusServiceUnavailable, "unavailable", "channel quota service is not configured")
		return
	}
	var req refreshChannelQuotasRequest
	if err := decodeJSON(w, r, &req); err != nil {
		writeAdminError(w, http.StatusBadRequest, "invalid_request", "malformed JSON body")
		return
	}
	if len(req.IDs) == 0 || len(req.IDs) > 50 {
		writeAdminError(w, http.StatusBadRequest, "invalid_request", "ids must contain 1-50 channels")
		return
	}
	seen := make(map[int64]bool, len(req.IDs))
	for _, id := range req.IDs {
		if id <= 0 || seen[id] {
			writeAdminError(w, http.StatusBadRequest, "invalid_request", "ids must be positive and unique")
			return
		}
		seen[id] = true
	}

	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	type prepared struct {
		channel *channel.Channel
		failure *channelquota.Snapshot
	}
	preparedByID := make(map[int64]prepared, len(req.IDs))
	for _, id := range req.IDs {
		rec, err := h.Channels.GetChannel(ctx, id)
		if err != nil {
			snapshot := channelquota.Failure("internal_error", "加载渠道失败")
			if errors.Is(err, channel.ErrNotFound) {
				snapshot = channelquota.Failure("not_found", "渠道不存在")
			} else if errors.Is(err, context.DeadlineExceeded) {
				snapshot = channelquota.Failure("timeout", "批量查询上游额度超时")
			}
			preparedByID[id] = prepared{failure: &snapshot}
			continue
		}
		if !channelquota.IsSupported(rec.AsChannel()) {
			snapshot := channelquota.Unsupported()
			preparedByID[id] = prepared{failure: &snapshot}
			continue
		}
		ch, failure := h.resolveQuotaChannel(rec, 0)
		preparedByID[id] = prepared{channel: ch, failure: failure}
	}

	type result struct {
		id       int64
		snapshot channelquota.Snapshot
	}
	jobs := make(chan int64, len(req.IDs))
	results := make(chan result, len(req.IDs))
	var workers sync.WaitGroup
	for range quotaRefreshConcurrency {
		workers.Add(1)
		go func() {
			defer workers.Done()
			for id := range jobs {
				item := preparedByID[id]
				if item.failure != nil {
					results <- result{id: id, snapshot: *item.failure}
					continue
				}
				select {
				case quotaRefreshSlots <- struct{}{}:
				case <-ctx.Done():
					results <- result{id: id, snapshot: channelquota.Failure("timeout", "批量查询上游额度超时")}
					continue
				}
				snapshot := h.Quota.ForceRefresh(ctx, item.channel)
				<-quotaRefreshSlots
				results <- result{id: id, snapshot: snapshot}
			}
		}()
	}
	for _, id := range req.IDs {
		jobs <- id
	}
	close(jobs)
	workers.Wait()
	close(results)

	items := make(map[string]channelquota.Snapshot, len(req.IDs))
	for result := range results {
		items[strconv.FormatInt(result.id, 10)] = result.snapshot
	}
	writeAdminOK(w, map[string]any{"items": items})
}

func (h *ChannelHandler) testQuota(w http.ResponseWriter, r *http.Request) {
	if h.Quota == nil {
		writeAdminError(w, http.StatusServiceUnavailable, "unavailable", "channel quota service is not configured")
		return
	}
	var req testChannelQuotaRequest
	if err := decodeJSON(w, r, &req); err != nil {
		writeAdminError(w, http.StatusBadRequest, "invalid_request", "malformed JSON body")
		return
	}
	config := req.QuotaConfig.Normalize()
	if req.ChannelID < 0 {
		writeAdminError(w, http.StatusBadRequest, "invalid_request", "channel_id must be positive")
		return
	}
	if config.Mode != channel.QuotaModeScript {
		writeAdminError(w, http.StatusBadRequest, "invalid_request", "quota_config.mode must be script")
		return
	}
	if err := config.Validate(); err != nil {
		writeAdminError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	if req.BaseURL != "" {
		if err := validateBaseURL(req.BaseURL); err != nil {
			writeAdminError(w, http.StatusBadRequest, "invalid_request", err.Error())
			return
		}
	}
	if req.APIKey != "" && (len(req.APIKey) < 8 || len(req.APIKey) > 4096 || strings.ContainsAny(req.APIKey, "\r\n")) {
		writeAdminError(w, http.StatusBadRequest, "invalid_request", "api_key must be 8-4096 characters without newlines")
		return
	}
	if req.ProxyURL != "" {
		if err := validateProxyURL(req.ProxyURL); err != nil {
			writeAdminError(w, http.StatusBadRequest, "invalid_request", err.Error())
			return
		}
	}

	hasStoredKey := false
	var ch *channel.Channel
	if req.ChannelID > 0 {
		rec, err := h.Channels.GetChannel(r.Context(), req.ChannelID)
		if err != nil {
			writeAdminError(w, http.StatusNotFound, "not_found", "channel not found")
			return
		}
		if req.KeyID != 0 {
			if _, ok := rec.KeyByID(req.KeyID); !ok {
				writeAdminError(w, http.StatusBadRequest, "invalid_request", "key_id does not belong to this channel")
				return
			}
		}
		copyRecord := *rec
		copyRecord.QuotaConfig = config
		hasStoredKey = len(rec.QuotaKeyEnc) > 0
		if req.BaseURL != "" {
			copyRecord.BaseURL = req.BaseURL
		}
		if req.APIKey != "" {
			copyRecord.Keys = nil
		}
		if req.QuotaKey != "" {
			copyRecord.QuotaKeyEnc = nil
		}
		if req.ProxyURL != "" {
			copyRecord.ProxyURLEnc = nil
		}
		var failure *channelquota.Snapshot
		ch, failure = h.resolveQuotaChannel(&copyRecord, req.KeyID)
		if failure != nil {
			writeAdminOK(w, *failure)
			return
		}
	} else {
		if req.BaseURL == "" {
			writeAdminError(w, http.StatusBadRequest, "invalid_request", "base_url is required without channel_id")
			return
		}
		ch = &channel.Channel{Type: channel.ProtocolOpenAI, BaseURL: req.BaseURL, QuotaConfig: config}
	}
	if req.ChannelID == 0 && quotaNeedsChannelKey(config) && req.APIKey == "" {
		writeAdminError(w, http.StatusBadRequest, "invalid_request", "api_key is required for channel_key authentication")
		return
	}
	if req.APIKey != "" {
		ch.Keys = []channel.Key{{Secret: req.APIKey, Status: channel.StatusEnabled}}
	}
	if req.QuotaKey != "" {
		ch.QuotaKey = req.QuotaKey
	}
	if req.ProxyURL != "" {
		ch.ProxyURL = req.ProxyURL
	}
	if err := validateQuotaConfig(config, hasStoredKey, req.QuotaKey); err != nil {
		writeAdminError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	select {
	case quotaRefreshSlots <- struct{}{}:
	case <-ctx.Done():
		writeAdminOK(w, channelquota.Failure("timeout", "查询上游额度超时"))
		return
	}
	defer func() { <-quotaRefreshSlots }()
	writeAdminOK(w, h.Quota.Probe(ctx, ch))
}

func (h *ChannelHandler) resolveQuotaChannel(rec *channel.Record, keyID int64) (*channel.Channel, *channelquota.Snapshot) {
	ch := rec.AsChannel()
	// keyID is validated against the untouched record, so a miss here only
	// means an explicit api_key replaced the stored pool.
	key, _ := probeKey(rec, keyID)
	needsAPIKey := quotaNeedsChannelKey(ch.QuotaConfig)
	needsQuotaKey := quotaNeedsQuotaKey(ch.QuotaConfig)
	needsDecrypt := (needsAPIKey && len(key.KeyEncrypted) > 0) ||
		(needsQuotaKey && len(rec.QuotaKeyEnc) > 0) || len(rec.ProxyURLEnc) > 0
	if needsDecrypt && h.Decrypter == nil {
		snapshot := channelquota.Failure("configuration_error", "渠道凭据解密服务未配置")
		return nil, &snapshot
	}
	if needsAPIKey && len(key.KeyEncrypted) > 0 {
		apiKey, err := h.Decrypter.Decrypt(key.KeyEncrypted)
		if err != nil {
			snapshot := channelquota.Failure("configuration_error", "渠道 API Key 解密失败")
			return nil, &snapshot
		}
		ch.Keys = []channel.Key{{ID: key.ID, Secret: apiKey, Status: channel.StatusEnabled}}
	}
	if needsQuotaKey {
		if len(rec.QuotaKeyEnc) > 0 {
			quotaKey, err := h.Decrypter.Decrypt(rec.QuotaKeyEnc)
			if err != nil {
				snapshot := channelquota.Failure("configuration_error", "渠道自定义额度凭据解密失败")
				return nil, &snapshot
			}
			ch.QuotaKey = quotaKey
		}
	}
	ch.QuotaKeyEnc = nil
	if len(rec.ProxyURLEnc) > 0 {
		proxyURL, err := h.Decrypter.Decrypt(rec.ProxyURLEnc)
		if err != nil {
			snapshot := channelquota.Failure("configuration_error", "渠道代理解密失败")
			return nil, &snapshot
		}
		ch.ProxyURL = proxyURL
	}
	ch.ProxyURLEnc = nil
	return ch, nil
}
