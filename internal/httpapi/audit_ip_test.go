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
