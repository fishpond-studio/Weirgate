package channelquota

import (
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/fishpond-studio/Weirgate/internal/channel"
)

type endpointKind string

const (
	kindOpenRouter endpointKind = "openrouter"
	kindDeepSeek   endpointKind = "deepseek"
	kindMoonshot   endpointKind = "moonshot"
	kindNewAPI     endpointKind = "newapi"
	kindSub2API    endpointKind = "sub2api"
)

type quotaEndpoint struct {
	path   string
	kind   endpointKind
	strict bool
}

func IsSupported(ch *channel.Channel) bool {
	if ch.QuotaConfig.Enabled {
		return true
	}
	if ch.Type == channel.ProtocolClaude {
		return false
	}
	if ch.Type != channel.ProtocolOpenAI {
		return true
	}
	u, err := url.Parse(ch.BaseURL)
	return err != nil || !strings.EqualFold(u.Hostname(), "api.openai.com")
}

func (p *prober) compatible() Snapshot {
	u, err := url.Parse(p.channel.BaseURL)
	if err != nil {
		return Failure("invalid_config", "渠道上游地址无效")
	}
	var authErr, hardErr error
	host := strings.ToLower(u.Hostname())
	for _, endpoint := range compatibleEndpoints(host) {
		resp, err := p.get(endpoint.path, true)
		if err != nil {
			var reqErr *requestError
			if errors.As(err, &reqErr) {
				switch reqErr.code {
				case "unsupported":
					continue
				case "unauthorized":
					authErr = err
					continue
				case "rate_limited", "redirect_refused":
					return failureSnapshot(err)
				}
			}
			hardErr = err
			continue
		}
		items, recognized, err := parseEndpoint(endpoint.kind, resp.body, endpoint.strict)
		if err != nil {
			if endpoint.strict {
				return failureSnapshot(err)
			}
			hardErr = err
			continue
		}
		if recognized {
			return okSnapshot(sourceFor(endpoint.kind), items)
		}
	}

	headers := p.headers()
	if headers.State != StateUnsupported {
		return headers
	}
	if authErr != nil {
		return failureSnapshot(authErr)
	}
	if hardErr != nil {
		return failureSnapshot(hardErr)
	}
	return Unsupported()
}

func compatibleEndpoints(host string) []quotaEndpoint {
	var endpoints []quotaEndpoint
	add := func(path string, kind endpointKind, strict bool) {
		endpoints = append(endpoints, quotaEndpoint{path: path, kind: kind, strict: strict})
	}
	switch host {
	case "openrouter.ai":
		add("/api/v1/credits", kindOpenRouter, true)
	case "api.deepseek.com":
		add("/user/balance", kindDeepSeek, true)
	case "api.moonshot.cn", "api.moonshot.ai":
		add("/v1/users/me/balance", kindMoonshot, true)
	default:
		add("/api/usage/token", kindNewAPI, false)
		add("/v1/usage", kindSub2API, false)
		add("/api/v1/credits", kindOpenRouter, false)
		add("/user/balance", kindDeepSeek, false)
		add("/v1/users/me/balance", kindMoonshot, false)
	}
	return endpoints
}

func sourceFor(kind endpointKind) string {
	switch kind {
	case kindOpenRouter:
		return SourceOpenRouterCredits
	case kindDeepSeek:
		return SourceDeepSeekBalance
	case kindMoonshot:
		return SourceMoonshotBalance
	case kindNewAPI:
		return SourceNewAPIBalance
	case kindSub2API:
		return SourceSub2APIBalance
	default:
		return ""
	}
}

func (p *prober) headers() Snapshot {
	resp, err := p.get("/models", false)
	if resp != nil {
		if items := parseRateLimitHeaders(resp.header, p.service.now()); len(items) > 0 {
			return okSnapshot(SourceResponseHeaders, items)
		}
	}
	if err != nil {
		if resp != nil && (resp.status == http.StatusNotFound || resp.status == http.StatusMethodNotAllowed) {
			return Unsupported()
		}
		return failureSnapshot(err)
	}
	return Unsupported()
}

func parseRateLimitHeaders(header http.Header, now time.Time) []Item {
	items := make([]Item, 0, 2)
	for _, family := range []struct {
		key   string
		label string
		unit  string
	}{
		{key: "requests", label: "请求速率", unit: "requests"},
		{key: "tokens", label: "Token 速率", unit: "tokens"},
	} {
		limit, ok := parseHeaderNumber(header.Get("x-ratelimit-limit-" + family.key))
		if !ok {
			continue
		}
		item := Item{Key: family.key, Label: family.label, Limit: floatPointer(limit), Unit: family.unit}
		if remaining, ok := parseHeaderNumber(header.Get("x-ratelimit-remaining-" + family.key)); ok {
			item.Remaining = floatPointer(remaining)
			if remaining >= 0 && remaining <= limit {
				used := limit - remaining
				item.Used = floatPointer(used)
			}
		}
		item.ResetAt = parseOpenAIReset(header.Get("x-ratelimit-reset-"+family.key), now)
		items = append(items, item)
	}
	return items
}

func parseHeaderNumber(raw string) (float64, bool) {
	value, err := strconv.ParseFloat(strings.TrimSpace(raw), 64)
	return value, err == nil && !math.IsNaN(value) && !math.IsInf(value, 0) && value >= 0
}

func parseOpenAIReset(raw string, now time.Time) string {
	raw = strings.TrimSpace(raw)
	if duration, err := time.ParseDuration(raw); err == nil && duration >= 0 {
		return now.Add(duration).UTC().Format(time.RFC3339)
	}
	if seconds, err := strconv.ParseFloat(raw, 64); err == nil && seconds >= 0 && !math.IsInf(seconds, 0) && seconds <= float64(math.MaxInt64)/float64(time.Second) {
		return now.Add(time.Duration(seconds * float64(time.Second))).UTC().Format(time.RFC3339)
	}
	if resetAt, err := time.Parse(time.RFC3339, raw); err == nil {
		return resetAt.UTC().Format(time.RFC3339)
	}
	return ""
}

func parseEndpoint(kind endpointKind, body []byte, strict bool) ([]Item, bool, error) {
	var envelope struct {
		Success *bool `json:"success"`
	}
	if json.Unmarshal(body, &envelope) == nil && envelope.Success != nil && !*envelope.Success {
		if strict {
			return nil, false, &requestError{code: "upstream_error", message: "上游额度接口拒绝查询"}
		}
		return nil, false, nil //nolint:nilerr // Speculative endpoints ignore business errors and continue probing.
	}
	var items []Item
	var recognized bool
	var err error
	switch kind {
	case kindOpenRouter:
		items, recognized, err = parseOpenRouter(body)
	case kindDeepSeek:
		items, recognized, err = parseDeepSeek(body)
	case kindMoonshot:
		items, recognized, err = parseMoonshot(body)
	case kindNewAPI:
		items, recognized, err = parseNewAPI(body)
	case kindSub2API:
		items, recognized, err = parseSub2API(body)
	}
	if err != nil && strict {
		return nil, false, &requestError{code: "invalid_response", message: "上游额度响应格式无效"}
	}
	if err != nil {
		return nil, false, nil //nolint:nilerr // Speculative endpoints ignore malformed responses and continue probing.
	}
	return items, recognized, nil
}

func parseOpenRouter(body []byte) ([]Item, bool, error) {
	var doc struct {
		Data struct {
			TotalCredits *float64 `json:"total_credits"`
			TotalUsage   *float64 `json:"total_usage"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		return nil, false, err
	}
	if doc.Data.TotalCredits == nil && doc.Data.TotalUsage == nil {
		return nil, false, nil
	}
	item := Item{Key: "credit_balance", Label: "账户额度", Unit: "usd", Limit: doc.Data.TotalCredits, Used: doc.Data.TotalUsage}
	if doc.Data.TotalCredits != nil && doc.Data.TotalUsage != nil {
		remaining := *doc.Data.TotalCredits - *doc.Data.TotalUsage
		if math.IsNaN(remaining) || math.IsInf(remaining, 0) {
			return nil, false, errors.New("non-finite quota balance")
		}
		item.Remaining = floatPointer(remaining)
	}
	return []Item{item}, true, nil
}

func parseDeepSeek(body []byte) ([]Item, bool, error) {
	var doc struct {
		BalanceInfos []struct {
			Currency       string   `json:"currency"`
			CurrentBalance *float64 `json:"current_balance"`
		} `json:"balance_infos"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		return nil, false, err
	}
	items := make([]Item, 0, len(doc.BalanceInfos))
	for _, balance := range doc.BalanceInfos {
		if balance.CurrentBalance == nil {
			continue
		}
		currency := strings.ToLower(balance.Currency)
		if currency == "" {
			currency = "usd"
		}
		items = append(items, Item{Key: "balance_" + currency, Label: "账户余额", Scope: strings.ToUpper(balance.Currency), Remaining: balance.CurrentBalance, Unit: currency})
	}
	return items, len(items) > 0, nil
}

func parseMoonshot(body []byte) ([]Item, bool, error) {
	var doc struct {
		Data struct {
			AvailableBalance *float64 `json:"available_balance"`
			Currency         string   `json:"currency"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		return nil, false, err
	}
	if doc.Data.AvailableBalance == nil {
		return nil, false, nil
	}
	currency := strings.ToLower(doc.Data.Currency)
	if currency == "" {
		currency = "usd"
	}
	return []Item{{Key: "balance", Label: "账户余额", Remaining: doc.Data.AvailableBalance, Unit: currency}}, true, nil
}

func parseNewAPI(body []byte) ([]Item, bool, error) {
	var doc struct {
		Data struct {
			TotalAvailable *float64 `json:"total_available"`
			Unlimited      bool     `json:"unlimited_quota"`
			UserQuota      *struct {
				TotalAvailable *float64 `json:"total_available"`
			} `json:"user_quota"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		return nil, false, err
	}
	if doc.Data.TotalAvailable == nil && !doc.Data.Unlimited && doc.Data.UserQuota == nil {
		return nil, false, nil
	}
	items := make([]Item, 0, 2)
	if doc.Data.Unlimited {
		items = append(items, Item{Key: "key_balance", Label: "密钥额度", Unit: "usd", Unlimited: true})
	} else if doc.Data.TotalAvailable != nil {
		remaining := *doc.Data.TotalAvailable / 500000
		items = append(items, Item{Key: "key_balance", Label: "密钥额度", Unit: "usd", Remaining: floatPointer(remaining)})
	}
	if doc.Data.UserQuota != nil && doc.Data.UserQuota.TotalAvailable != nil {
		remaining := *doc.Data.UserQuota.TotalAvailable / 500000
		items = append(items, Item{Key: "account_balance", Label: "账户额度", Unit: "usd", Remaining: floatPointer(remaining)})
	}
	return items, len(items) > 0, nil
}

func parseSub2API(body []byte) ([]Item, bool, error) {
	var doc struct {
		Remaining *float64 `json:"remaining"`
		Data      struct {
			Balance *float64 `json:"balance"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		return nil, false, err
	}
	if doc.Remaining != nil {
		return []Item{{Key: "balance", Label: "密钥余额", Unit: "usd", Remaining: doc.Remaining}}, true, nil
	}
	if doc.Data.Balance != nil {
		return []Item{{Key: "account_balance", Label: "账户余额", Unit: "usd", Remaining: doc.Data.Balance}}, true, nil
	}
	return nil, false, nil
}

func floatPointer(value float64) *float64 { return &value }

func sortItems(items []Item) {
	sort.Slice(items, func(i, j int) bool {
		if items[i].Scope != items[j].Scope {
			return items[i].Scope < items[j].Scope
		}
		return items[i].Key < items[j].Key
	})
}
