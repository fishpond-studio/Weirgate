package channelquota

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/fishpond-studio/Weirgate/internal/channel"
)

func (p *prober) custom() Snapshot {
	config := p.channel.QuotaConfig.Normalize()
	if err := config.Validate(); err != nil {
		return Failure("invalid_config", "自定义额度查询配置无效")
	}
	var body io.Reader
	if config.Body != "" {
		body = strings.NewReader(config.Body)
	}
	req, err := http.NewRequestWithContext(p.ctx, config.Method, config.URL, body)
	if err != nil {
		return Failure("invalid_config", "自定义额度查询地址无效")
	}
	req.Header.Set("Accept", "application/json")
	if config.Body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	for name, value := range config.Headers {
		req.Header.Set(name, value)
	}
	switch config.AuthSource {
	case channel.QuotaAuthChannelKey:
		apiKey := p.channel.PrimaryKey()
		if apiKey == "" {
			return Failure("configuration_error", "渠道 API Key 不可用")
		}
		req.Header.Set(config.AuthHeader, config.AuthPrefix+apiKey)
	case channel.QuotaAuthCustomKey:
		if p.channel.QuotaKey == "" {
			return Failure("configuration_error", "渠道自定义额度凭据不可用")
		}
		req.Header.Set(config.AuthHeader, config.AuthPrefix+p.channel.QuotaKey)
	}

	resp, err := p.do(req)
	if err != nil {
		return failureSnapshot(err)
	}
	document, err := decodeCustomDocument(resp.body)
	if err != nil {
		return Failure("invalid_response", "上游额度响应不是有效 JSON")
	}
	items, err := parseCustomItems(document, config.Items, p.service.now())
	if err != nil {
		return Failure("invalid_response", "上游额度响应缺少有效配置字段")
	}
	return okSnapshot(SourceCustom, items)
}

func decodeCustomDocument(body []byte) (any, error) {
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.UseNumber()
	var document any
	if err := decoder.Decode(&document); err != nil {
		return nil, err
	}
	var extra any
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		return nil, errors.New("multiple JSON values")
	}
	return document, nil
}

func parseCustomItems(document any, configs []channel.QuotaConfigItem, now time.Time) ([]Item, error) {
	items := make([]Item, 0, len(configs))
	for _, config := range configs {
		item := Item{
			Key:    config.Key,
			Label:  config.Label,
			Scope:  config.Scope,
			Unit:   config.Unit,
			Window: config.Window,
		}
		if config.UnlimitedPath != "" {
			value, ok := resolveJSONPointer(document, config.UnlimitedPath)
			if !ok {
				return nil, errors.New("missing unlimited flag")
			}
			unlimited, ok := value.(bool)
			if !ok {
				return nil, errors.New("invalid unlimited flag")
			}
			item.Unlimited = unlimited
		}
		if !item.Unlimited {
			for _, field := range []struct {
				path string
				set  func(float64)
			}{
				{path: config.LimitPath, set: func(value float64) { item.Limit = floatPointer(value) }},
				{path: config.UsedPath, set: func(value float64) { item.Used = floatPointer(value) }},
				{path: config.RemainingPath, set: func(value float64) { item.Remaining = floatPointer(value) }},
			} {
				if field.path == "" {
					continue
				}
				value, ok := resolveJSONPointer(document, field.path)
				if !ok {
					return nil, errors.New("missing numeric value")
				}
				if _, ok := value.(bool); ok {
					return nil, errors.New("invalid numeric value")
				}
				number, ok := quotaNumber(value)
				if !ok || math.IsNaN(number) || math.IsInf(number, 0) {
					return nil, errors.New("invalid numeric value")
				}
				converted := number / config.Divisor
				if math.IsNaN(converted) || math.IsInf(converted, 0) {
					return nil, errors.New("non-finite quota value")
				}
				field.set(converted)
			}
		}
		if config.ResetPath != "" {
			value, ok := resolveJSONPointer(document, config.ResetPath)
			if !ok {
				return nil, errors.New("missing reset time")
			}
			resetAt, err := parseCustomReset(value)
			if err != nil {
				return nil, err
			}
			item.ResetAt = resetAt
		}
		if item.Unlimited || item.Limit != nil || item.Used != nil || item.Remaining != nil {
			items = append(items, item)
		}
	}
	return items, nil
}

func resolveJSONPointer(document any, pointer string) (any, bool) {
	current := document
	if pointer == "" {
		return current, true
	}
	if !strings.HasPrefix(pointer, "/") {
		return nil, false
	}
	for _, raw := range strings.Split(pointer[1:], "/") {
		token := strings.ReplaceAll(strings.ReplaceAll(raw, "~1", "/"), "~0", "~")
		switch node := current.(type) {
		case map[string]any:
			var ok bool
			current, ok = node[token]
			if !ok {
				return nil, false
			}
		case []any:
			index, err := strconv.Atoi(token)
			if err != nil || index < 0 || index >= len(node) {
				return nil, false
			}
			current = node[index]
		default:
			return nil, false
		}
	}
	return current, true
}

func quotaNumber(value any) (float64, bool) {
	switch number := value.(type) {
	case json.Number:
		parsed, err := number.Float64()
		return parsed, err == nil
	case float64:
		return number, true
	case int64:
		return float64(number), true
	case int:
		return float64(number), true
	case string:
		parsed, err := strconv.ParseFloat(strings.TrimSpace(number), 64)
		return parsed, err == nil
	default:
		return 0, false
	}
}

func parseCustomReset(value any) (string, error) {
	var seconds float64
	switch reset := value.(type) {
	case string:
		if parsed, err := time.Parse(time.RFC3339, reset); err == nil {
			return parsed.UTC().Format(time.RFC3339), nil
		}
		parsed, err := strconv.ParseFloat(strings.TrimSpace(reset), 64)
		if err != nil {
			return "", errors.New("invalid reset time")
		}
		seconds = parsed
	default:
		parsed, ok := quotaNumber(value)
		if !ok {
			return "", errors.New("invalid reset time")
		}
		seconds = parsed
	}
	if math.IsNaN(seconds) || math.IsInf(seconds, 0) || seconds < 0 || seconds > 253402300799 {
		return "", errors.New("invalid reset timestamp")
	}
	return time.Unix(int64(seconds), 0).UTC().Format(time.RFC3339), nil
}
