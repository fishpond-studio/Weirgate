// Package convert translates between wire-level DTOs (OpenAI, Claude, Gemini)
// and the canonical intermediate representation (canon).
package convert

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"

	"github.com/fishpond-studio/Weirgate/protocol/canon"
)

// Validation limits defined in docs/02-api-contract.md and docs/10-security.md.
const (
	MaxModelNameLen       = 255
	MaxMessagesCount      = 10000
	MaxMessageContentSize = 1024 * 1024 // 1 MiB
	MaxToolsCount         = 128
	MaxTokensLimit        = 65536
	MaxEmbeddingInputs    = 2048
	MaxEmbeddingItemBytes = 32768
	DefaultMaxTokens      = 4096
)

// Sentinel validation and conversion errors.
var (
	ErrInvalidJSON           = errors.New("invalid JSON payload")
	ErrMissingModel          = errors.New("model is required")
	ErrModelTooLong          = errors.New("model exceeds 255 characters")
	ErrMissingMessages       = errors.New("messages must not be empty")
	ErrTooManyMessages       = errors.New("messages exceeds 10000 items")
	ErrMessageTooLarge       = errors.New("message content exceeds 1MB limit")
	ErrInvalidRole           = errors.New("invalid message role")
	ErrMissingToolCallID     = errors.New("tool message requires tool_call_id")
	ErrUnsupportedN          = errors.New("only n=1 is supported")
	ErrMissingMaxTokens      = errors.New("max_tokens is required")
	ErrMaxTokensTooSmall     = errors.New("max_tokens must be at least 1")
	ErrMaxTokensTooLarge     = errors.New("max_tokens exceeds 65536")
	ErrInvalidTemperature    = errors.New("temperature out of range")
	ErrInvalidTopP           = errors.New("top_p must be in (0, 1]")
	ErrTooManyTools          = errors.New("tools exceeds 128 items")
	ErrInvalidToolType       = errors.New("unsupported tool type")
	ErrMissingToolName       = errors.New("tool name is required")
	ErrInvalidResponseFormat = errors.New("invalid response_format")
	ErrUnsupportedParameter  = errors.New("unsupported parameter")
	ErrMissingInput          = errors.New("embedding input is required")
	ErrTooManyInputs         = errors.New("embedding input exceeds 2048 items")
	ErrInputTooLarge         = errors.New("embedding input item exceeds token limit")
	ErrInvalidEncodingFormat = errors.New("encoding_format must be float or base64")
)

// ClientError wraps a sentinel error with a specific client-safe message that
// maps to HTTP 400 invalid_request.
type ClientError struct {
	Sentinel error
	Message  string
}

func (e *ClientError) Error() string {
	if e.Message != "" {
		return e.Message
	}
	return e.Sentinel.Error()
}

func (e *ClientError) Unwrap() error {
	return e.Sentinel
}

func newClientErr(sentinel error, msg string) error {
	return &ClientError{Sentinel: sentinel, Message: msg}
}

func newUnsupportedParamErr(param, target string) error {
	return &ClientError{
		Sentinel: ErrUnsupportedParameter,
		Message:  fmt.Sprintf("parameter %q is not supported when routing to %s", param, target),
	}
}

// IsClientError reports whether err represents a 400 client validation failure.
func IsClientError(err error) bool {
	var ce *ClientError
	return errors.As(err, &ce)
}

// StreamRenderer renders canonical stream events into an entry protocol's SSE bytes.
type StreamRenderer interface {
	// Render turns one canon StreamEvent into wire SSE bytes.
	// When terminal is true, the stream has reached its normal end marker.
	Render(evt canon.StreamEvent) (payload []byte, terminal bool, err error)
}

// isNonNullJSON reports whether raw is present and not JSON null.
func isNonNullJSON(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null"))
}

// parseImageURI converts a URL or RFC 2397 data URI into an ImageSource.
func parseImageURI(uri string) (*canon.ImageSource, error) {
	if strings.HasPrefix(uri, "data:") {
		rest := strings.TrimPrefix(uri, "data:")
		comma := strings.IndexByte(rest, ',')
		if comma < 0 {
			return nil, newClientErr(ErrInvalidJSON, "malformed data URI in image")
		}
		meta := rest[:comma]
		encoded := rest[comma+1:]
		if !strings.HasSuffix(meta, ";base64") {
			return nil, newClientErr(ErrInvalidJSON, "image data URI must be base64-encoded")
		}
		mediaType := strings.TrimSuffix(meta, ";base64")
		if mediaType == "" {
			mediaType = "application/octet-stream"
		}
		decoded, err := base64.StdEncoding.DecodeString(encoded)
		if err != nil {
			return nil, newClientErr(ErrInvalidJSON, "invalid base64 payload in image data URI")
		}
		return &canon.ImageSource{
			MediaType: mediaType,
			Data:      decoded,
		}, nil
	}
	return &canon.ImageSource{URL: uri}, nil
}

// formatImageDataURI encodes an ImageSource as a URL or data URI for OpenAI.
func formatImageDataURI(img *canon.ImageSource) string {
	if img == nil {
		return ""
	}
	if img.URL != "" {
		return img.URL
	}
	mediaType := img.MediaType
	if mediaType == "" {
		mediaType = "image/png"
	}
	return "data:" + mediaType + ";base64," + base64.StdEncoding.EncodeToString(img.Data)
}

// encodeFloat32Base64 encodes float64 values as little-endian float32 base64
// matching OpenAI's encoding_format="base64" specification.
func encodeFloat32Base64(values []float64) string {
	buf := make([]byte, len(values)*4)
	for i, v := range values {
		binary.LittleEndian.PutUint32(buf[i*4:], math.Float32bits(float32(v)))
	}
	return base64.StdEncoding.EncodeToString(buf)
}

// decodeFloat32Base64 decodes OpenAI's base64 little-endian float32 embedding.
func decodeFloat32Base64(b64 string) ([]float64, error) {
	raw, err := base64.StdEncoding.DecodeString(b64)
	if err != nil || len(raw)%4 != 0 {
		return nil, newClientErr(ErrInvalidJSON, "invalid base64 embedding payload")
	}
	out := make([]float64, len(raw)/4)
	for i := range out {
		bits := binary.LittleEndian.Uint32(raw[i*4:])
		out[i] = float64(math.Float32frombits(bits))
	}
	return out, nil
}

// ensureJSONObject returns raw as a compact JSON object, or "{}" if empty.
func ensureJSONObject(raw json.RawMessage) json.RawMessage {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return json.RawMessage(`{}`)
	}
	if trimmed[0] == '{' && json.Valid(trimmed) {
		var compact bytes.Buffer
		if err := json.Compact(&compact, trimmed); err == nil {
			return json.RawMessage(compact.Bytes())
		}
		return trimmed
	}
	wrapped, _ := json.Marshal(map[string]any{"value": string(trimmed)})
	return wrapped
}
