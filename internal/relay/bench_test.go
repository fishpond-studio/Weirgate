package relay

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/fishpond-studio/Weirgate/internal/channel"
	"github.com/fishpond-studio/Weirgate/internal/config"
)

// These benchmarks give a repeatable baseline for the hot paths so a
// regression shows up as a number instead of "feels slower". They are not a
// load test: no real network or upstream is involved.

func BenchmarkResolveModel(b *testing.B) {
	cache := buildTestCache(
		&channel.Channel{ID: 1, Name: "oa", Type: channel.ProtocolOpenAI, BaseURL: "http://x/v1",
			Models: []string{"gpt-4o", "gpt-4o-mini", "claude-sonnet-4-6"}, Status: 1},
		&channel.Channel{ID: 2, Name: "oa2", Type: channel.ProtocolOpenAI, BaseURL: "http://y/v1",
			Models: []string{"gpt-4o", "text-embedding-3-small"}, Status: 1},
	)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, ok := ResolveModel(cache, "gpt-4o"); !ok {
			b.Fatal("expected a resolve")
		}
	}
}

func BenchmarkModelAllowed(b *testing.B) {
	allow := []string{"gpt-4o", "gpt-4o-mini", "claude-sonnet-4-6", "text-embedding-3-small"}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if !modelAllowed(allow, "claude-sonnet-4-6") {
			b.Fatal("expected allowed")
		}
	}
}

func BenchmarkSelectorSelect(b *testing.B) {
	cache := buildTestCache(
		&channel.Channel{ID: 1, Type: channel.ProtocolOpenAI, BaseURL: "http://x/v1",
			Models: []string{"m"}, Priority: 10, Weight: 3, Status: 1},
		&channel.Channel{ID: 2, Type: channel.ProtocolOpenAI, BaseURL: "http://y/v1",
			Models: []string{"m"}, Priority: 5, Weight: 7, Status: 1},
	)
	sel := channel.NewSelector(nil)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := sel.Select(cache, "m", 0); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkEstimateStreamTokens(b *testing.B) {
	for i := 0; i < b.N; i++ {
		_ = resolveStreamUsage(nil, 500)
	}
}

func BenchmarkWriteSSEKeepalive(b *testing.B) {
	w := newKeepaliveRecorder()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = writeSSEKeepalive(w)
	}
}

// BenchmarkDispatchNoChannel measures the fixed cost of a request that fails
// early (unknown model) — the cheapest possible dispatch path, useful as the
// floor for the per-request overhead.
func BenchmarkDispatchNoChannel(b *testing.B) {
	cache := buildTestCache(
		&channel.Channel{ID: 1, Type: channel.ProtocolOpenAI, BaseURL: "http://x/v1",
			Models: []string{"known"}, Status: 1},
	)
	settings := config.DefaultSettings()
	rly := New(Config{
		Cache:    func() *channel.Cache { return cache },
		Settings: func() *config.Settings { return &settings },
	})
	body := `{"model":"unknown","messages":[{"role":"user","content":"hi"}]}`
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
		rly.ServeOpenAIChat(w, req, CallerMeta{RequestID: "bench"})
	}
}
