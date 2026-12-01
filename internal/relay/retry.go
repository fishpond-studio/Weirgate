package relay

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"

	"github.com/fishpond-studio/Weirgate/internal/channel"
	"github.com/fishpond-studio/Weirgate/protocol/dto"
)

const maxUpstreamErrorReadBytes = 4096

// shouldRetry decides whether an attempt error warrants degrading to the next
// priority tier. Once streaming bytes have been written to the client, retrying
// is strictly forbidden.
func shouldRetry(gwErr *GatewayError, startedWriting bool) bool {
	if gwErr == nil || startedWriting {
		return false
	}
	return gwErr.Retryable
}

// classifyTransportError maps a network/context error before response headers
// arrive into a GatewayError.
func classifyTransportError(err error, clientCanceled bool, timedOut bool) *GatewayError {
	if clientCanceled {
		return &GatewayError{
			Code:            "client_gone",
			Status:          499,
			Message:         "client closed request",
			Retryable:       false,
			Cause:           err,
			UpstreamSummary: SanitizeUpstreamError(err.Error()),
		}
	}
	var netErr net.Error
	if timedOut || errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &netErr) && netErr.Timeout()) {
		return &GatewayError{
			Code:            "upstream_timeout",
			Status:          http.StatusGatewayTimeout,
			Message:         Safe5xxMessage,
			Retryable:       true,
			Cause:           err,
			UpstreamSummary: SanitizeUpstreamError(err.Error()),
		}
	}
	return &GatewayError{
		Code:            "upstream_error",
		Status:          http.StatusBadGateway,
		Message:         Safe5xxMessage,
		Retryable:       true,
		Cause:           err,
		UpstreamSummary: SanitizeUpstreamError(err.Error()),
	}
}

// parseUpstreamError inspects a non-2xx HTTP response from an upstream channel
// (capped at 4 KiB) and normalizes it into a GatewayError.
func parseUpstreamError(proto channel.Protocol, statusCode int, body io.Reader) *GatewayError {
	raw, _ := io.ReadAll(io.LimitReader(body, maxUpstreamErrorReadBytes))

	var extractedMsg string
	var extractedType string
	var extractedCode string

	switch proto {
	case channel.ProtocolOpenAI:
		var oa dto.OpenAIErrorBody
		if json.Unmarshal(raw, &oa) == nil && oa.Error.Message != "" {
			extractedMsg = oa.Error.Message
			extractedType = oa.Error.Type
			extractedCode = oa.Error.Code
		}
	case channel.ProtocolClaude:
		var cl dto.ClaudeErrorBody
		if json.Unmarshal(raw, &cl) == nil && cl.Error.Message != "" {
			extractedMsg = cl.Error.Message
			extractedType = cl.Error.Type
		}
	case channel.ProtocolGemini:
		var gem dto.GeminiErrorBody
		if json.Unmarshal(raw, &gem) == nil && gem.Error.Message != "" {
			extractedMsg = gem.Error.Message
			extractedType = gem.Error.Status
		}
	}

	summarySrc := extractedMsg
	if summarySrc == "" {
		summarySrc = string(raw)
	}
	summary := SanitizeUpstreamError(fmt.Sprintf("status=%d %s", statusCode, summarySrc))

	// 5xx responses are retryable and must NOT leak upstream internal messages.
	if statusCode >= 500 {
		return &GatewayError{
			Code:            "upstream_error",
			Status:          http.StatusBadGateway,
			Message:         Safe5xxMessage,
			Retryable:       true,
			Cause:           fmt.Errorf("upstream returned %d", statusCode),
			UpstreamSummary: summary,
		}
	}

	// 429 from an upstream channel is retryable on fallback channels.
	if statusCode == http.StatusTooManyRequests {
		msg := Sanitize(extractedMsg)
		if msg == "" {
			msg = "upstream rate limit exceeded"
		}
		return &GatewayError{
			Code:            "rate_limited",
			Status:          http.StatusTooManyRequests,
			Message:         msg,
			UpstreamType:    extractedType,
			Retryable:       true,
			Cause:           fmt.Errorf("upstream returned 429"),
			UpstreamSummary: summary,
		}
	}

	// Other 4xx errors (400, 401, 403, 404, 422...) are not retryable — an
	// upstream rejecting the request body or its own API key will reject the
	// retry too, so another attempt only burns latency. Retry budget goes to
	// 429, 5xx and transport failures. 4xx bodies keep the upstream
	// error.message so the caller can act on it.
	code := extractedCode
	if code == "" {
		code = map4xxCode(statusCode)
	}
	msg := Sanitize(extractedMsg)
	if msg == "" {
		msg = fmt.Sprintf("upstream returned status %d", statusCode)
	}
	return &GatewayError{
		Code:            code,
		Status:          statusCode,
		Message:         msg,
		UpstreamType:    extractedType,
		Retryable:       false,
		Cause:           fmt.Errorf("upstream returned %d", statusCode),
		UpstreamSummary: summary,
	}
}

func map4xxCode(status int) string {
	switch status {
	case http.StatusUnauthorized:
		return "unauthorized"
	case http.StatusForbidden:
		return "forbidden"
	case http.StatusNotFound:
		return "model_not_found"
	default:
		return "invalid_request"
	}
}
