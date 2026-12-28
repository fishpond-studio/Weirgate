package gemini

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fishpond-studio/Weirgate/protocol/canon"
)

func TestBuildURL_EncodesModelAndStreamMode(t *testing.T) {
	a := &Adaptor{}
	base := "https://generativelanguage.googleapis.com/v1beta"

	assert.Equal(t, base+"/models/gemini-2.5-pro:generateContent",
		a.BuildURL(base, "gemini-2.5-pro", false))
	assert.Equal(t, base+"/models/gemini-2.5-pro:streamGenerateContent?alt=sse",
		a.BuildURL(base, "gemini-2.5-pro", true))
	// A trailing slash on the base must not double up.
	assert.Equal(t, base+"/models/gemini-2.5-pro:generateContent",
		a.BuildURL(base+"/", "gemini-2.5-pro", false))
}

func TestSetHeaders_UsesGoogAPIKey(t *testing.T) {
	a := &Adaptor{}
	h := http.Header{}
	a.SetHeaders(h, "AIza-key", false)

	assert.Equal(t, "AIza-key", h.Get("x-goog-api-key"))
	assert.Empty(t, h.Get("Authorization"), "Gemini uses x-goog-api-key, not Bearer")
	assert.Equal(t, "application/json", h.Get("Accept"))
}

func TestExpectsTerminal(t *testing.T) {
	// Gemini ends on EOF, not a sentinel, so the relay must not wait for one.
	assert.False(t, (&Adaptor{}).ExpectsTerminal())
}

func TestTransformRequest_PutsBudgetInGenerationConfig(t *testing.T) {
	a := &Adaptor{}
	body, err := a.TransformRequest(&canon.ChatRequest{
		Model:    "gemini-2.5-pro",
		Messages: []canon.Message{{Role: "user", Content: []canon.ContentBlock{{Type: "text", Text: "hi"}}}},
	}, 321)
	require.NoError(t, err)
	assert.Contains(t, string(body), `"maxOutputTokens":321`)
}

func TestParseResponse(t *testing.T) {
	a := &Adaptor{}
	got, err := a.ParseResponse([]byte(`{
		"responseId":"r1","modelVersion":"gemini-2.5-pro",
		"candidates":[{"index":0,"content":{"role":"model","parts":[{"text":"hello"}]},"finishReason":"STOP"}],
		"usageMetadata":{"promptTokenCount":4,"candidatesTokenCount":2}
	}`), "fallback")
	require.NoError(t, err)
	require.NotEmpty(t, got.Content)
	assert.Equal(t, "hello", got.Content[0].Text)
}

func TestParseResponse_RejectsGarbage(t *testing.T) {
	a := &Adaptor{}
	_, err := a.ParseResponse([]byte(`nope`), "m")
	require.Error(t, err)
}

func TestParseStream_EOFIsDone(t *testing.T) {
	a := &Adaptor{}
	body := strings.Join([]string{
		`data: {"candidates":[{"content":{"role":"model","parts":[{"text":"hi"}]}}]}`,
		``,
		`data: {"candidates":[{"content":{"role":"model","parts":[{"text":"!"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":3,"candidatesTokenCount":2}}`,
		``,
	}, "\n")

	ch, err := a.ParseStream(context.Background(), strings.NewReader(body), "gemini-2.5-pro")
	require.NoError(t, err)

	var types []canon.StreamEventType
	for ev := range ch {
		types = append(types, ev.Type)
	}
	assert.Contains(t, types, canon.EventTextDelta)
	assert.Contains(t, types, canon.EventMessageStop, "EOF must synthesize the terminal event")
}

func TestBuildEmbeddingURL(t *testing.T) {
	a := &Adaptor{}
	assert.Equal(t, "https://x/v1beta/models/gemini-embedding-001:batchEmbedContents",
		a.BuildEmbeddingURL("https://x/v1beta", "gemini-embedding-001"))
}
