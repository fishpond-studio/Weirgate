package relay

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"time"

	"github.com/fishpond-studio/Weirgate/internal/channel"
	"golang.org/x/net/proxy"
)

// NewProxiedTransport builds a transport routing through proxyURL. http/https
// proxies use CONNECT; socks5/socks5h dial through the SOCKS proxy (socks5h
// resolves DNS on the proxy side).
func NewProxiedTransport(proxyURL string, connectTimeout time.Duration) (*http.Transport, error) {
	u, err := url.Parse(proxyURL)
	if err != nil {
		return nil, fmt.Errorf("parse proxy url: %w", err)
	}
	tr := &http.Transport{
		ForceAttemptHTTP2:   true,
		MaxIdleConns:        256,
		MaxIdleConnsPerHost: 64,
		IdleConnTimeout:     90 * time.Second,
		TLSHandshakeTimeout: 10 * time.Second,
	}
	dialer := &net.Dialer{Timeout: connectTimeout, KeepAlive: 30 * time.Second}
	switch u.Scheme {
	case "http", "https":
		tr.Proxy = http.ProxyURL(u)
		tr.DialContext = dialer.DialContext
	case "socks5", "socks5h":
		d, err := proxy.FromURL(u, dialer)
		if err != nil {
			return nil, fmt.Errorf("socks proxy: %w", err)
		}
		if cd, ok := d.(proxy.ContextDialer); ok {
			tr.DialContext = cd.DialContext
		} else {
			tr.DialContext = func(_ context.Context, network, addr string) (net.Conn, error) {
				return d.Dial(network, addr)
			}
		}
	default:
		return nil, fmt.Errorf("unsupported proxy scheme %q", u.Scheme)
	}
	return tr, nil
}

// errorTransport fails closed: a configured but unusable proxy must never
// silently fall back to a direct connection.
type errorTransport struct{ err error }

func (t errorTransport) RoundTrip(*http.Request) (*http.Response, error) { return nil, t.err }

// noRedirect makes an upstream client surface a redirect as an ordinary
// response instead of following it. net/http copies the initial request's
// headers onto redirect requests, and channel credentials travel in custom
// headers (x-api-key / x-goog-api-key) that it does not strip cross-host, so
// following a redirect could hand the API key to an attacker host.
func noRedirect(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

// clientFor returns the HTTP client for a channel, reusing one client per
// distinct proxy URL. Channels without a proxy share the default client.
func (r *Relay) clientFor(ch *channel.Channel) *http.Client {
	if ch.ProxyURL == "" {
		return r.httpClient
	}
	r.proxyMu.Lock()
	defer r.proxyMu.Unlock()
	if c, ok := r.proxyClients[ch.ProxyURL]; ok {
		return c
	}
	if r.proxyClients == nil {
		r.proxyClients = map[string]*http.Client{}
	}
	var c *http.Client
	tr, err := NewProxiedTransport(ch.ProxyURL, r.options().connectTimeout)
	if err != nil {
		r.logger.Error("invalid channel proxy", "channel_id", ch.ID, "error", err)
		c = &http.Client{Transport: errorTransport{err: err}}
	} else {
		c = &http.Client{Transport: tr, CheckRedirect: noRedirect}
	}
	r.proxyClients[ch.ProxyURL] = c
	return c
}
