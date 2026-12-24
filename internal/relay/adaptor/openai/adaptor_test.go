package openai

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
	assert.Equal(t, "https://api.example.com/v1/chat/completions", a.BuildURL("https://api.example.com/v1", "", false))
	// A trailing slash must not produce a double slash.
	assert.Equal(t, "https://api.example.com/v1/chat/completions", a.BuildURL("https://api.example.com/v1/", "", false))
	assert.Equal(t, "https://api.example.com/v1/embeddings", a.BuildEmbeddingURL("https://api.example.com/v1/", ""))
}

func TestSetHeaders(t *testing.T) {
	a := &Adaptor{}

	h := http.Header{}
	a.SetHeaders(h, "sk-secret", true)
	assert.Equal(t, "Bearer sk-secret", h.Get("Authorization"))
	assert.Equal(t, "text/event-stream", h.Get("Accept"))

	h = http.Header{}
	a.SetHeaders(h, "sk-secret", false)
	assert.Equal(t, "application/json", h.Get("Accept"))

	eh := http.Header{}
	a.SetEmbeddingHeaders(eh, "sk-secret")
	assert.Equal(t, "Bearer sk-secret", eh.Get("Authorization"))
}

func TestTransformRequest_AppliesDefaultMaxTokens(t *testing.T) {
	a := &Adaptor{}
	body, err := a.TransformRequest(&canon.ChatRequest{
		Model:    "gpt-4o",
		Messages: []canon.Message{{Role: "user", Content: []canon.ContentBlock{{Type: "text", Text: "hi"}}}},
	}, 256)
	require.NoError(t, err)
	assert.Contains(t, string(body), `"max_tokens":256`)
}

func TestTransformRequest_KeepsExplicitMaxTokens(t *testing.T) {
	a := &Adaptor{}
	explicit := 9
	body, err := a.TransformRequest(&canon.ChatRequest{Model: "gpt-4o", MaxTokens: &explicit}, 256)
	require.NoError(t, err)
	assert.Contains(t, string(body), `"max_tokens":9`)
	assert.NotContains(t, string(body), `"max_tokens":256`)
}

func TestParseResponse(t *testing.T) {
	a := &Adaptor{}
	got, err := a.ParseResponse([]byte(`{
		"id":"chatcmpl-1","model":"gpt-4o",
		"choices":[{"index":0,"message":{"role":"assistant","content":"hello"},"finish_reason":"stop"}],
		"usage":{"prompt_tokens":3,"completion_tokens":2,"total_tokens":5}
	}`), "fallback")
	require.NoError(t, err)
	require.NotEmpty(t, got.Content)
	assert.Equal(t, "hello", got.Content[0].Text)
}

func TestParseResponse_RejectsGarbage(t *testing.T) {
	a := &Adaptor{}
	_, err := a.ParseResponse([]byte(`not json`), "m")
	require.Error(t, err)
}

func TestParseStream_EmitsEventsAndTerminal(t *testing.T) {
	a := &Adaptor{}
	body := strings.Join([]string{
		`data: {"id":"s1","choices":[{"index":0,"delta":{"role":"assistant"}}]}`,
		``,
		`data: {"id":"s1","choices":[{"index":0,"delta":{"content":"hi"}}]}`,
		``,
		`data: [DONE]`,
		``,
	}, "\n")

	ch, err := a.ParseStream(context.Background(), strings.NewReader(body), "m")
	require.NoError(t, err)

	var types []canon.StreamEventType
	for ev := range ch {
		types = append(types, ev.Type)
	}
	assert.Contains(t, types, canon.EventTextDelta)
	assert.Contains(t, types, canon.EventMessageStop)
}

func TestParseStream_ErrorOnBadChunk(t *testing.T) {
	a := &Adaptor{}
	ch, err := a.ParseStream(context.Background(), strings.NewReader(`data: {broken`+"\n"), "m")
	require.NoError(t, err)

	var sawError bool
	for ev := range ch {
		if ev.Type == canon.EventError {
			sawError = true
		}
	}
	assert.True(t, sawError, "a malformed chunk must surface as an error event")
}

func TestParseStream_ContextCancelStops(t *testing.T) {
	a := &Adaptor{}
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // already canceled: the producer must not block forever

	ch, err := a.ParseStream(ctx, strings.NewReader("data: {\"id\":\"s\"}\n"), "m")
	require.NoError(t, err)
	// Drain with a bound; a hang here is the failure.
	n := 0
	for range ch {
		n++
		if n > 100 {
			t.Fatal("stream did not stop on canceled context")
		}
	}
}

// A single SSE line larger than bufio's default 64KiB but under the 4MiB cap
// must not be truncated.
func TestParseStream_HugeSingleLine(t *testing.T) {
	a := &Adaptor{}
	huge := strings.Repeat("x", 200*1024)
	body := `data: {"id":"s","choices":[{"index":0,"delta":{"content":"` + huge + `"}}]}` + "\n" +
		`data: [DONE]` + "\n"

	ch, err := a.ParseStream(context.Background(), strings.NewReader(body), "m")
	require.NoError(t, err)
	var sawDone, sawError bool
	for ev := range ch {
		if ev.Type == canon.EventMessageStop {
			sawDone = true
		}
		if ev.Type == canon.EventError {
			sawError = true
		}
	}
	assert.True(t, sawDone)
	assert.False(t, sawError, "a 200KB line is within the scan cap and must parse")
}

func TestParseEmbeddingResponse(t *testing.T) {
	a := &Adaptor{}
	got, err := a.ParseEmbeddingResponse([]byte(`{
		"object":"list","model":"text-embedding-3-small",
		"data":[{"index":0,"embedding":[0.1,0.2],"object":"embedding"}],
		"usage":{"prompt_tokens":2,"total_tokens":2}
	}`), "fallback")
	require.NoError(t, err)
	require.NotEmpty(t, got.Embeddings)
	assert.Equal(t, []float64{0.1, 0.2}, got.Embeddings[0].Embedding)
}
