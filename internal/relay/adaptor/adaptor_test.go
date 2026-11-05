package adaptor

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fishpond-studio/Weirgate/protocol/canon"
)

func TestRegistryAndAdaptors(t *testing.T) {
	t.Parallel()

	var nilReg *Registry
	_, ok := nilReg.Chat("openai")
	assert.False(t, ok)
	_, ok = nilReg.Embedding("openai")
	assert.False(t, ok)

	reg := NewRegistry()

	// OpenAI chat + embedding
	oaChat, ok := reg.Chat("openai")
	require.True(t, ok)
	assert.Equal(t, "openai", oaChat.Name())
	assert.True(t, oaChat.ExpectsTerminal())
	assert.Equal(t, "https://api.openai.com/v1/chat/completions", oaChat.BuildURL("https://api.openai.com/v1/", "gpt-4o", false))

	h := make(http.Header)
	oaChat.SetHeaders(h, "sk-test", true)
	assert.Equal(t, "Bearer sk-test", h.Get("Authorization"))
	assert.Equal(t, "text/event-stream", h.Get("Accept"))

	oaEmb, ok := reg.Embedding("openai")
	require.True(t, ok)
	assert.Equal(t, "https://api.openai.com/v1/embeddings", oaEmb.BuildEmbeddingURL("https://api.openai.com/v1/", "text-embedding-3-small"))
	eh := make(http.Header)
	oaEmb.SetEmbeddingHeaders(eh, "sk-emb")
	assert.Equal(t, "Bearer sk-emb", eh.Get("Authorization"))

	embBytes, err := oaEmb.TransformEmbeddingRequest(&canon.EmbeddingRequest{
		Model:          "m",
		Inputs:         []string{"hello"},
		EncodingFormat: "float",
	}, "text-embedding-3-small")
	require.NoError(t, err)
	assert.Contains(t, string(embBytes), `"text-embedding-3-small"`)

	embResp, err := oaEmb.ParseEmbeddingResponse([]byte(`{
		"object":"list",
		"data":[{"object":"embedding","index":0,"embedding":[0.1,0.2]}],
		"usage":{"prompt_tokens":2,"total_tokens":2}
	}`), "text-embedding-3-small")
	require.NoError(t, err)
	assert.Equal(t, "text-embedding-3-small", embResp.Model)

	// Claude chat only (no embedding)
	clChat, ok := reg.Chat("claude")
	require.True(t, ok)
	assert.Equal(t, "claude", clChat.Name())
	assert.True(t, clChat.ExpectsTerminal())
	assert.Equal(t, "https://api.anthropic.com/v1/messages", clChat.BuildURL("https://api.anthropic.com/v1/", "claude-sonnet-4-6", true))
	_, ok = reg.Embedding("claude")
	assert.False(t, ok, "claude must not register an EmbeddingAdaptor")

	chHdr := make(http.Header)
	clChat.SetHeaders(chHdr, "cl-key", false)
	assert.Equal(t, "cl-key", chHdr.Get("x-api-key"))
	assert.Equal(t, "2023-06-01", chHdr.Get("anthropic-version"))

	clStream, err := clChat.ParseStream(context.Background(), strings.NewReader(
		"event: message_start\n"+
			"data: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_1\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"claude-sonnet-4-6\",\"content\":[],\"usage\":{\"input_tokens\":4,\"output_tokens\":1}}}\n\n"+
			"event: content_block_start\n"+
			"data: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n"+
			"event: content_block_delta\n"+
			"data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"Hi\"}}\n\n"+
			"event: content_block_stop\n"+
			"data: {\"type\":\"content_block_stop\",\"index\":0}\n\n"+
			"event: message_delta\n"+
			"data: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":2}}\n\n"+
			"event: message_stop\n"+
			"data: {\"type\":\"message_stop\"}\n\n",
	), "claude-sonnet-4-6")
	require.NoError(t, err)
	var clTypes []canon.StreamEventType
	for ev := range clStream {
		clTypes = append(clTypes, ev.Type)
	}
	assert.Contains(t, clTypes, canon.EventTextDelta)
	assert.Equal(t, canon.EventMessageStop, clTypes[len(clTypes)-1])

	// Gemini chat + embedding
	gemChat, ok := reg.Chat("gemini")
	require.True(t, ok)
	assert.Equal(t, "gemini", gemChat.Name())
	assert.False(t, gemChat.ExpectsTerminal())
	assert.Equal(t, "https://generativelanguage.googleapis.com/v1beta/models/gemini-2.5-pro:generateContent",
		gemChat.BuildURL("https://generativelanguage.googleapis.com/v1beta/", "gemini-2.5-pro", false))
	assert.Equal(t, "https://generativelanguage.googleapis.com/v1beta/models/gemini-2.5-pro:streamGenerateContent?alt=sse",
		gemChat.BuildURL("https://generativelanguage.googleapis.com/v1beta/", "gemini-2.5-pro", true))

	gemHdr := make(http.Header)
	gemChat.SetHeaders(gemHdr, "gem-key", true)
	assert.Equal(t, "gem-key", gemHdr.Get("x-goog-api-key"))
	assert.Equal(t, "text/event-stream", gemHdr.Get("Accept"))

	gemEmb, ok := reg.Embedding("gemini")
	require.True(t, ok)
	assert.Equal(t, "https://generativelanguage.googleapis.com/v1beta/models/text-embedding-004:batchEmbedContents",
		gemEmb.BuildEmbeddingURL("https://generativelanguage.googleapis.com/v1beta/", "text-embedding-004"))
}
