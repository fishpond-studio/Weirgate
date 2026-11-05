// Package adaptor defines small capability-focused upstream adaptor interfaces
// and a protocol-indexed registry.
package adaptor

import (
	"context"
	"io"
	"net/http"

	"github.com/fishpond-studio/Weirgate/internal/relay/adaptor/claude"
	"github.com/fishpond-studio/Weirgate/internal/relay/adaptor/gemini"
	"github.com/fishpond-studio/Weirgate/internal/relay/adaptor/openai"
	"github.com/fishpond-studio/Weirgate/protocol/canon"
)

// Adaptor identifies an upstream protocol implementation.
type Adaptor interface {
	Name() string
}

// ChatAdaptor handles chat completion requests and responses for an upstream protocol.
type ChatAdaptor interface {
	Adaptor

	// BuildURL returns the full upstream endpoint URL.
	BuildURL(baseURL, upstreamModel string, stream bool) string

	// SetHeaders configures authentication and content headers on the upstream request.
	SetHeaders(h http.Header, apiKey string, stream bool)

	// TransformRequest converts a canonical ChatRequest into upstream request JSON.
	TransformRequest(req *canon.ChatRequest, defaultMaxTokens int) ([]byte, error)

	// ParseResponse converts a non-streaming upstream body into canonical form.
	ParseResponse(body []byte, fallbackModel string) (*canon.ChatResponse, error)

	// ParseStream parses an upstream SSE stream into canonical events until EOF
	// or ctx cancellation.
	ParseStream(ctx context.Context, r io.Reader, fallbackModel string) (<-chan canon.StreamEvent, error)

	// ExpectsTerminal reports whether the protocol requires an explicit terminal
	// SSE marker (true for OpenAI [DONE] and Claude message_stop, false for Gemini).
	ExpectsTerminal() bool
}

// EmbeddingAdaptor handles embedding requests and responses for an upstream protocol.
type EmbeddingAdaptor interface {
	Adaptor

	// BuildEmbeddingURL returns the full upstream embeddings endpoint URL.
	BuildEmbeddingURL(baseURL, upstreamModel string) string

	// SetEmbeddingHeaders configures authentication and content headers.
	SetEmbeddingHeaders(h http.Header, apiKey string)

	// TransformEmbeddingRequest converts a canonical EmbeddingRequest into upstream JSON.
	TransformEmbeddingRequest(req *canon.EmbeddingRequest, upstreamModel string) ([]byte, error)

	// ParseEmbeddingResponse converts an upstream embedding body into canonical form.
	ParseEmbeddingResponse(body []byte, fallbackModel string) (*canon.EmbeddingResponse, error)
}

// Registry indexes capability adaptors by channel protocol name ("openai", "claude", "gemini").
type Registry struct {
	chat      map[string]ChatAdaptor
	embedding map[string]EmbeddingAdaptor
}

// NewRegistry constructs a Registry pre-populated with OpenAI, Claude, and Gemini adaptors.
func NewRegistry() *Registry {
	r := &Registry{
		chat:      make(map[string]ChatAdaptor, 3),
		embedding: make(map[string]EmbeddingAdaptor, 2),
	}

	oa := &openai.Adaptor{}
	r.chat["openai"] = oa
	r.embedding["openai"] = oa

	ca := &claude.Adaptor{}
	r.chat["claude"] = ca
	// Claude has no embeddings endpoint; intentionally omitted from r.embedding.

	ga := &gemini.Adaptor{}
	r.chat["gemini"] = ga
	r.embedding["gemini"] = ga

	return r
}

// Chat looks up the ChatAdaptor for protocol.
func (r *Registry) Chat(protocol string) (ChatAdaptor, bool) {
	if r == nil {
		return nil, false
	}
	a, ok := r.chat[protocol]
	return a, ok
}

// Embedding looks up the EmbeddingAdaptor for protocol.
func (r *Registry) Embedding(protocol string) (EmbeddingAdaptor, bool) {
	if r == nil {
		return nil, false
	}
	a, ok := r.embedding[protocol]
	return a, ok
}
