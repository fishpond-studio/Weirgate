package relay

import (
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/fishpond-studio/Weirgate/internal/channel"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNewProxiedTransport_Schemes(t *testing.T) {
	t.Parallel()
	for _, scheme := range []string{"http", "https", "socks5", "socks5h"} {
		tr, err := NewProxiedTransport(scheme+"://127.0.0.1:1080", time.Second)
		require.NoError(t, err, scheme)
		assert.NotNil(t, tr)
	}
	_, err := NewProxiedTransport("ftp://127.0.0.1:21", time.Second)
	assert.Error(t, err)
}

func TestClientFor_ProxyUsedAndFailClosed(t *testing.T) {
	t.Parallel()
	var proxied int
	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxied++
		// A forward proxy receives the absolute URI; respond directly.
		_, _ = io.WriteString(w, `{"ok":true}`)
	}))
	t.Cleanup(proxySrv.Close)

	r := New(Config{Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	ch := &channel.Channel{ID: 1, ProxyURL: proxySrv.URL}
	client := r.clientFor(ch)
	require.NotNil(t, client)
	assert.Same(t, client, r.clientFor(ch), "clients are cached per proxy URL")

	resp, err := client.Get("http://upstream.example.com/v1/models")
	if resp != nil {
		_ = resp.Body.Close()
	}
	require.NoError(t, err)
	assert.Equal(t, 1, proxied, "request must go through the proxy")

	bad := &channel.Channel{ID: 2, ProxyURL: "ftp://127.0.0.1:21"}
	badClient := r.clientFor(bad)
	badResp, err := badClient.Get("http://upstream.example.com/")
	if badResp != nil {
		_ = badResp.Body.Close()
	}
	assert.Error(t, err, "invalid proxy must fail closed, not fall back to direct")

	direct := r.clientFor(&channel.Channel{ID: 3})
	assert.Same(t, r.httpClient, direct)
}

func TestClientFor_SOCKS5DialsProxy(t *testing.T) {
	t.Parallel()
	// A TCP listener that accepts and immediately closes proves the dial
	// reached the SOCKS port (handshake then fails — expected).
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			_ = conn.Close()
		}
	}()

	r := New(Config{Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	ch := &channel.Channel{ID: 1, ProxyURL: "socks5://" + ln.Addr().String()}
	client := r.clientFor(ch)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "http://upstream.example.com/", nil)
	socksResp, err := client.Do(req)
	if socksResp != nil {
		_ = socksResp.Body.Close()
	}
	assert.Error(t, err, "SOCKS handshake with a closing peer must fail")
}
