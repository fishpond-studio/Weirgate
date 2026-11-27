package channel

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/url"
	"regexp"
	"strings"
)

const (
	QuotaAuthNone       = "none"
	QuotaAuthChannelKey = "channel_key"
	QuotaAuthCustomKey  = "custom_key"

	QuotaMethodGet  = "GET"
	QuotaMethodPost = "POST"

	QuotaModeDeclarative = "declarative"
	QuotaModeScript      = "script"
)

type QuotaConfig struct {
	Enabled                bool              `json:"enabled"`
	Mode                   string            `json:"mode"`
	URL                    string            `json:"url"`
	Method                 string            `json:"method"`
	AuthSource             string            `json:"auth_source"`
	AuthHeader             string            `json:"auth_header"`
	AuthPrefix             string            `json:"auth_prefix"`
	Headers                map[string]string `json:"headers"`
	Body                   string            `json:"body"`
	Items                  []QuotaConfigItem `json:"items"`
	Script                 string            `json:"script"`
	TimeoutSeconds         int               `json:"timeout_seconds"`
	RefreshIntervalMinutes int               `json:"refresh_interval_minutes"`
}

type QuotaConfigItem struct {
	Key           string  `json:"key"`
	Label         string  `json:"label"`
	Scope         string  `json:"scope"`
	Unit          string  `json:"unit"`
	Window        string  `json:"window"`
	LimitPath     string  `json:"limit_path"`
	UsedPath      string  `json:"used_path"`
	RemainingPath string  `json:"remaining_path"`
	UnlimitedPath string  `json:"unlimited_path"`
	ResetPath     string  `json:"reset_path"`
	Divisor       float64 `json:"divisor"`
}

var (
	quotaKeyPattern         = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,63}$`)
	quotaHeaderPattern      = regexp.MustCompile("^[!#$%&'*+\\-.^_`|~0-9A-Za-z]+$")
	quotaPlaceholderPattern = regexp.MustCompile(`\{\{([^{}]+)\}\}`)
)

func (c QuotaConfig) Normalize() QuotaConfig {
	if !c.Enabled {
		return QuotaConfig{}
	}
	c.Mode = strings.ToLower(strings.TrimSpace(c.Mode))
	if c.Mode == "" {
		c.Mode = QuotaModeDeclarative
	}
	if c.TimeoutSeconds == 0 {
		c.TimeoutSeconds = 10
	}
	c.URL = strings.TrimSpace(c.URL)
	c.Method = strings.ToUpper(strings.TrimSpace(c.Method))
	if c.Method == "" {
		c.Method = QuotaMethodGet
	}
	c.AuthSource = strings.ToLower(strings.TrimSpace(c.AuthSource))
	if c.AuthSource == "" {
		c.AuthSource = QuotaAuthNone
	}
	c.AuthHeader = strings.TrimSpace(c.AuthHeader)
	if c.AuthHeader == "" {
		c.AuthHeader = "Authorization"
	}
	c.Items = append([]QuotaConfigItem(nil), c.Items...)
	for i := range c.Items {
		c.Items[i].Key = strings.TrimSpace(c.Items[i].Key)
		c.Items[i].Label = strings.TrimSpace(c.Items[i].Label)
		c.Items[i].Scope = strings.TrimSpace(c.Items[i].Scope)
		c.Items[i].Unit = strings.TrimSpace(c.Items[i].Unit)
		c.Items[i].Window = strings.ToLower(strings.TrimSpace(c.Items[i].Window))
		if c.Items[i].Divisor == 0 {
			c.Items[i].Divisor = 1
		}
	}
	if c.Mode == QuotaModeScript {
		c.URL = ""
		c.Method = ""
		c.Headers = nil
		c.Body = ""
		c.Items = nil
	} else {
		c.Script = ""
	}
	return c
}

func (c QuotaConfig) Validate() error {
	if !c.Enabled {
		return nil
	}
	if c.Mode != QuotaModeDeclarative && c.Mode != QuotaModeScript {
		return errors.New("quota_config.mode must be declarative or script")
	}
	if c.TimeoutSeconds < 1 || c.TimeoutSeconds > 30 {
		return errors.New("quota_config.timeout_seconds must be between 1 and 30")
	}
	if c.RefreshIntervalMinutes < 0 || c.RefreshIntervalMinutes > 1440 {
		return errors.New("quota_config.refresh_interval_minutes must be between 0 and 1440")
	}
	switch c.AuthSource {
	case QuotaAuthNone:
	case QuotaAuthChannelKey, QuotaAuthCustomKey:
		if c.Mode == QuotaModeDeclarative {
			if !quotaHeaderPattern.MatchString(c.AuthHeader) || len(c.AuthHeader) > 128 {
				return errors.New("quota_config.auth_header must be a valid HTTP header name")
			}
			if len(c.AuthPrefix) > 128 || strings.ContainsAny(c.AuthPrefix, "\r\n") {
				return errors.New("quota_config.auth_prefix must be at most 128 characters without newlines")
			}
		}
	default:
		return errors.New("quota_config.auth_source must be none, channel_key or custom_key")
	}
	if c.Mode == QuotaModeScript {
		return c.validateScript()
	}
	if len(c.URL) == 0 || len(c.URL) > 2048 {
		return errors.New("quota_config.url must be 1-2048 characters")
	}
	u, err := url.Parse(c.URL)
	if err != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil || u.Fragment != "" {
		return errors.New("quota_config.url must be an http(s) URL without userinfo or fragment")
	}
	if c.Method != QuotaMethodGet && c.Method != QuotaMethodPost {
		return errors.New("quota_config.method must be GET or POST")
	}
	if len(c.Body) > 16*1024 {
		return errors.New("quota_config.body must not exceed 16384 bytes")
	}
	if c.Body != "" {
		if c.Method != QuotaMethodPost {
			return errors.New("quota_config.body requires POST")
		}
		if !json.Valid([]byte(c.Body)) {
			return errors.New("quota_config.body must be valid JSON")
		}
	}
	if len(c.Headers) > 20 {
		return errors.New("quota_config.headers accepts at most 20 entries")
	}
	seenHeaders := make(map[string]bool, len(c.Headers))
	for name, value := range c.Headers {
		normalizedName := strings.ToLower(name)
		if !quotaHeaderPattern.MatchString(name) || len(name) > 128 {
			return errors.New("quota_config.headers contains an invalid header name")
		}
		if seenHeaders[normalizedName] {
			return fmt.Errorf("quota_config.headers contains duplicate header %s", name)
		}
		seenHeaders[normalizedName] = true
		if len(value) > 1024 || strings.ContainsAny(value, "\r\n") {
			return errors.New("quota_config.headers values must be at most 1024 characters without newlines")
		}
		switch strings.ToLower(name) {
		case "authorization", "proxy-authorization", "cookie", "host", "content-length", "transfer-encoding", "connection":
			return fmt.Errorf("quota_config.headers must not set %s", name)
		}
	}
	if len(c.Items) == 0 || len(c.Items) > 20 {
		return errors.New("quota_config.items must contain 1-20 entries")
	}
	seen := make(map[string]bool, len(c.Items))
	for i, item := range c.Items {
		if !quotaKeyPattern.MatchString(item.Key) {
			return fmt.Errorf("quota_config.items[%d].key is invalid", i)
		}
		if seen[item.Key] {
			return fmt.Errorf("quota_config.items[%d].key is duplicated", i)
		}
		seen[item.Key] = true
		if len(item.Label) == 0 || len(item.Label) > 80 {
			return fmt.Errorf("quota_config.items[%d].label must be 1-80 characters", i)
		}
		if len(item.Scope) > 80 || len(item.Unit) == 0 || len(item.Unit) > 32 {
			return fmt.Errorf("quota_config.items[%d] scope or unit is invalid", i)
		}
		if item.Window != "" && item.Window != "minute" && item.Window != "day" && item.Window != "month" {
			return fmt.Errorf("quota_config.items[%d].window must be minute, day or month", i)
		}
		if math.IsNaN(item.Divisor) || math.IsInf(item.Divisor, 0) || item.Divisor <= 0 || item.Divisor > 1e12 {
			return fmt.Errorf("quota_config.items[%d].divisor must be between 0 and 1e12", i)
		}
		paths := []struct {
			name string
			path string
		}{
			{name: "limit_path", path: item.LimitPath},
			{name: "used_path", path: item.UsedPath},
			{name: "remaining_path", path: item.RemainingPath},
			{name: "unlimited_path", path: item.UnlimitedPath},
			{name: "reset_path", path: item.ResetPath},
		}
		configured := 0
		for _, field := range paths {
			if field.path == "" {
				continue
			}
			if field.name != "reset_path" {
				configured++
			}
			if err := validateQuotaJSONPointer(field.path); err != nil {
				return fmt.Errorf("quota_config.items[%d].%s: %w", i, field.path, err)
			}
		}
		if configured == 0 {
			return fmt.Errorf("quota_config.items[%d] requires a value path", i)
		}
	}
	return nil
}

func (c QuotaConfig) validateScript() error {
	if len(c.Script) == 0 || len(c.Script) > 32*1024 {
		return errors.New("quota_config.script must be 1-32768 characters")
	}
	for _, match := range quotaPlaceholderPattern.FindAllStringSubmatch(c.Script, -1) {
		switch match[1] {
		case "baseUrl":
		case "apiKey":
			if c.AuthSource != QuotaAuthChannelKey {
				return errors.New("quota_config.script apiKey requires channel_key authentication")
			}
		case "quotaKey":
			if c.AuthSource != QuotaAuthCustomKey {
				return errors.New("quota_config.script quotaKey requires custom_key authentication")
			}
		default:
			return fmt.Errorf("quota_config.script contains unsupported variable %s", match[1])
		}
	}
	return nil
}

func validateQuotaJSONPointer(path string) error {
	if !strings.HasPrefix(path, "/") {
		return errors.New("must be a JSON Pointer beginning with /")
	}
	for i := 0; i < len(path); i++ {
		if path[i] != '~' {
			continue
		}
		if i+1 >= len(path) || (path[i+1] != '0' && path[i+1] != '1') {
			return errors.New("contains an invalid JSON Pointer escape")
		}
		i++
	}
	return nil
}
