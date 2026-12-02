package channelquota

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/fishpond-studio/Weirgate/internal/channel"
	"github.com/fishpond-studio/Weirgate/internal/relay"
)

const maxResponseBytes = 1 << 20

type requestError struct {
	code       string
	message    string
	retryAfter int
}

func (e *requestError) Error() string { return e.message }

type probeResponse struct {
	status int
	header http.Header
	body   []byte
}

type prober struct {
	service *Service
	ctx     context.Context
	channel *channel.Channel
	client  httpDoer
}

func newHTTPClient(ch *channel.Channel) (httpDoer, error) {
	timeout := 10 * time.Second
	if ch.QuotaConfig.Enabled {
		seconds := ch.QuotaConfig.TimeoutSeconds
		if seconds < 1 || seconds > 30 {
			seconds = 10
		}
		timeout = time.Duration(seconds) * time.Second
	}
	if ch.ProxyURL == "" {
		return &http.Client{Timeout: timeout, CheckRedirect: noRedirect}, nil
	}
	u, err := url.Parse(ch.ProxyURL)
	if err != nil || u.Host == "" {
		return nil, errors.New("invalid proxy URL")
	}
	switch u.Scheme {
	case "http", "https", "socks5", "socks5h":
	default:
		return nil, errors.New("unsupported proxy scheme")
	}
	transport, err := relay.NewProxiedTransport(ch.ProxyURL, timeout)
	if err != nil {
		return nil, err
	}
	return &http.Client{Transport: transport, Timeout: timeout, CheckRedirect: noRedirect}, nil
}

// net/http copies authentication headers to redirect targets, so quota probes must never follow them.
func noRedirect(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

func (p *prober) get(path string, root bool) (*probeResponse, error) {
	target, err := quotaURL(p.channel.BaseURL, path, root)
	if err != nil {
		return nil, &requestError{code: "invalid_config", message: "渠道上游地址无效"}
	}
	req, err := http.NewRequestWithContext(p.ctx, http.MethodGet, target, nil)
	if err != nil {
		return nil, &requestError{code: "invalid_config", message: "渠道上游地址无效"}
	}
	req.Header.Set("Accept", "application/json")
	apiKey := p.channel.PrimaryKey()
	switch p.channel.Type {
	case channel.ProtocolGemini:
		req.Header.Set("x-goog-api-key", apiKey)
	default:
		if apiKey != "" {
			req.Header.Set("Authorization", "Bearer "+apiKey)
		}
	}

	return p.do(req)
}

func (p *prober) do(req *http.Request) (*probeResponse, error) {
	resp, err := p.client.Do(req)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(p.ctx.Err(), context.DeadlineExceeded) {
			return nil, &requestError{code: "timeout", message: "查询上游额度超时"}
		}
		return nil, &requestError{code: "network_error", message: "无法连接上游额度接口"}
	}
	defer func() { _ = resp.Body.Close() }()
	result := &probeResponse{status: resp.StatusCode, header: resp.Header}
	if resp.StatusCode >= http.StatusOK && resp.StatusCode < http.StatusMultipleChoices {
		body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
		if err != nil {
			return result, &requestError{code: "upstream_error", message: "读取上游额度响应失败"}
		}
		if len(body) > maxResponseBytes {
			return result, &requestError{code: "response_too_large", message: "上游额度响应超过大小限制"}
		}
		result.body = body
	}
	if resp.StatusCode >= http.StatusMultipleChoices && resp.StatusCode < http.StatusBadRequest {
		return result, &requestError{code: "redirect_refused", message: "上游额度接口返回重定向，已拒绝跟随"}
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return result, &requestError{code: "unauthorized", message: "上游额度接口鉴权失败"}
	}
	if resp.StatusCode == http.StatusTooManyRequests {
		return result, &requestError{
			code:       "rate_limited",
			message:    "上游额度接口请求过于频繁",
			retryAfter: retryAfterSeconds(resp.Header.Get("Retry-After")),
		}
	}
	if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusMethodNotAllowed {
		return result, &requestError{code: "unsupported", message: "上游不支持该额度接口"}
	}
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return result, &requestError{code: "upstream_error", message: "上游额度接口暂时不可用"}
	}
	return result, nil
}

func quotaURL(baseURL, path string, root bool) (string, error) {
	u, err := url.Parse(baseURL)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return "", errors.New("invalid base URL")
	}
	u.RawQuery = ""
	u.Fragment = ""
	u.RawPath = ""
	if root {
		u.Path = path
	} else {
		u.Path = strings.TrimRight(u.Path, "/") + path
	}
	return u.String(), nil
}

func retryAfterSeconds(raw string) int {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0
	}
	if seconds, err := strconv.Atoi(raw); err == nil {
		if seconds < 0 {
			return 0
		}
		if seconds > 86400 {
			return 86400
		}
		return seconds
	}
	if when, err := http.ParseTime(raw); err == nil {
		seconds := int(time.Until(when).Seconds())
		if seconds < 0 {
			return 0
		}
		if seconds > 86400 {
			return 86400
		}
		return seconds
	}
	return 0
}

func failureSnapshot(err error) Snapshot {
	var reqErr *requestError
	if !errors.As(err, &reqErr) {
		reqErr = &requestError{code: "upstream_error", message: "查询上游额度失败"}
	}
	snapshot := Failure(reqErr.code, reqErr.message)
	snapshot.Error.RetryAfterSeconds = reqErr.retryAfter
	return snapshot
}

func okSnapshot(source string, items []Item) Snapshot {
	if len(items) == 0 {
		return Unsupported()
	}
	sortItems(items)
	return Snapshot{State: StateOK, Source: source, Items: items}
}
