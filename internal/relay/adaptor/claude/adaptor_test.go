package claude

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fishpond-studio/Weirgate/protocol/canon"
)

func TestBuildURL(t *testing.T) {
	a := &Adaptor{}
	assert.Equal(t, "https://api.anthropic.com/v1/messages", a.BuildURL("https://api.anthropic.com/v1", "", false))
	assert.Equal(t, "https://api.anthropic.com/v1/messages", a.BuildURL("https://api.anthropic.com/v1/", "", true))
}

func TestSetHeaders_AnthropicShape(t *testing.T) {
	a := &Adaptor{}
	h := http.Header{}
	a.SetHeaders(h, "sk-ant-key", true)

	// Claude authenticates with x-api-key, not Bearer, and requires a version.
	assert.Equal(t, "sk-ant-key", h.Get("x-api-key"))
	assert.Empty(t, h.Get("Authorization"))
	assert.NotEmpty(t, h.Get("anthropic-version"))
	assert.Equal(t, "text/event-stream", h.Get("Accept"))
}

func TestTransformRequest_AppliesDefaultMaxTokens(t *testing.T) {
	a := &Adaptor{}
	body, err := a.TransformRequest(&canon.ChatRequest{
		Model:    "claude-sonnet-4-6",
		Messages: []canon.Message{{Role: "user", Content: []canon.ContentBlock{{Type: "text", Text: "hi"}}}},
	}, 128)
	require.NoError(t, err)
	// Claude always sends max_tokens; the default must fill it.
	assert.Contains(t, string(body), `"max_tokens":128`)
}

func TestParseResponse(t *testing.T) {
	a := &Adaptor{}
	got, err := a.ParseResponse([]byte(`{
		"id":"msg_1","model":"claude-sonnet-4-6","role":"assistant",
		"content":[{"type":"text","text":"hello"}],
		"stop_reason":"end_turn",
		"usage":{"input_tokens":4,"output_tokens":2}
	}`), "fallback")
	require.NoError(t, err)
	require.NotEmpty(t, got.Content)
	assert.Equal(t, "hello", got.Content[0].Text)
	assert.Equal(t, "claude-sonnet-4-6", got.Model)
}

func TestParseResponse_FallsBackToModelName(t *testing.T) {
	a := &Adaptor{}
	got, err := a.ParseResponse([]byte(`{
		"id":"msg_1","role":"assistant","content":[{"type":"text","text":"x"}],
		"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}
	}`), "requested-model")
	require.NoError(t, err)
	assert.Equal(t, "requested-model", got.Model)
}

func TestParseResponse_RejectsGarbage(t *testing.T) {
	a := &Adaptor{}
	_, err := a.ParseResponse([]byte(`<html>`), "m")
	require.Error(t, err)
}

func TestParseStream_EmitsMessageStop(t *testing.T) {
	a := &Adaptor{}
	body := strings.Join([]string{
		"event: message_start",
		`data: {"type":"message_start","message":{"id":"msg_1","model":"claude-sonnet-4-6","usage":{"input_tokens":3}}}`,
		"",
		"event: content_block_delta",
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"hi"}}`,
		"",
		"event: message_stop",
		`data: {"type":"message_stop"}`,
		"",
	}, "\n")

	ch, err := a.ParseStream(context.Background(), strings.NewReader(body), "m")
	require.NoError(t, err)

	var sawStop bool
	for ev := range ch {
		if ev.Type == canon.EventMessageStop {
			sawStop = true
		}
	}
	assert.True(t, sawStop)
}
