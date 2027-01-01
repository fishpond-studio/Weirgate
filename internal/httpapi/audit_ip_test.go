package httpapi

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/fishpond-studio/Weirgate/internal/auth"
)

// auditEntry must record the IP resolved by the ClientIP middleware so the
// audit trail agrees with rate limiting and usage under a trusted proxy.
func TestAuditEntry_UsesContextClientIP(t *testing.T) {
	u := &auth.User{ID: 7}

	h := ClientIP(true)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		entry := auditEntry(r, u, "channel.update")
		assert.Equal(t, "198.51.100.7", entry.IP)
		assert.Equal(t, u.ID, entry.ActorUserID)
		assert.Equal(t, "channel.update", entry.Action)
	}))

	req := httptest.NewRequest(http.MethodPut, "/api/channels/1", nil)
	req.RemoteAddr = "10.0.0.9:1234"
	req.Header.Set("X-Forwarded-For", "1.2.3.4, 198.51.100.7")
	h.ServeHTTP(httptest.NewRecorder(), req)
}

// Without the middleware mounted, auditEntry falls back to the direct peer
// address rather than recording an empty IP.
func TestAuditEntry_FallsBackToRemoteAddr(t *testing.T) {
	req := httptest.NewRequest(http.MethodPut, "/api/channels/1", nil)
	req.RemoteAddr = "203.0.113.9:5555"

	entry := auditEntry(req, &auth.User{ID: 1}, "channel.delete")
	assert.Equal(t, "203.0.113.9", entry.IP)
}

// A malformed X-Forwarded-For must never reach audit_logs.ip: the column is
// INET, so a value like "1.2.3.4," would fail the insert and turn an admin
// action into a 500. The resolver drops it and falls back to RemoteAddr.
func TestClientIP_MalformedForwardedForFallsBack(t *testing.T) {
	cases := []struct {
		name string
		xff  string
	}{
		{"trailing comma", "1.2.3.4, "},
		{"single trailing comma", "1.2.3.4,"},
		{"hostname", "proxy.internal"},
		{"junk", "not-an-ip"},
		{"empty entries", " , "},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/", nil)
			req.RemoteAddr = "10.0.0.9:1234"
			req.Header.Set("X-Forwarded-For", tc.xff)

			assert.Equal(t, "10.0.0.9", clientIP(req, true),
				"invalid XFF must fall back to the peer, never the bad value")
		})
	}
}

// A valid rightmost entry is still preferred over RemoteAddr.
func TestClientIP_ValidRightmostWins(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.RemoteAddr = "10.0.0.9:1234"
	req.Header.Set("X-Forwarded-For", "6.6.6.6, 1.2.3.4, 198.51.100.7")

	assert.Equal(t, "198.51.100.7", clientIP(req, true))
}

// IPv6 literals are valid INET values and must pass through unchanged.
func TestClientIP_IPv6Literal(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.RemoteAddr = "10.0.0.9:1234"
	req.Header.Set("X-Forwarded-For", "2001:db8::1")

	assert.Equal(t, "2001:db8::1", clientIP(req, true))
}

// A zone suffix is not accepted by Postgres INET; fall back rather than send it.
func TestClientIP_IPv6ZoneRejected(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.RemoteAddr = "10.0.0.9:1234"
	req.Header.Set("X-Forwarded-For", "fe80::1%en0")

	assert.Equal(t, "10.0.0.9", clientIP(req, true))
}

// Hostnames and IPv6 zones returned by net.SplitHostPort must also be rejected
// so clientIP enforces the same INET-safe rule on every path.
func TestClientIP_MalformedRemoteAddrWithPortRejected(t *testing.T) {
	cases := []struct {
		name string
		addr string
		want string
	}{
		{"ipv4 with port", "10.0.0.9:1234", "10.0.0.9"},
		{"ipv6 with port", "[2001:db8::1]:443", "2001:db8::1"},
		{"hostname with port", "proxy.internal:1234", ""},
		{"ipv6 zone with port", "[fe80::1%en0]:1234", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/", nil)
			req.RemoteAddr = tc.addr
			assert.Equal(t, tc.want, clientIP(req, false))
		})
	}
}
