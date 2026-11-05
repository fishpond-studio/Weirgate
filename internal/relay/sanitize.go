// Package relay orchestrates AI request parsing, channel selection, protocol
// conversion, streaming forwarding, retry degradation, and usage recording.
package relay

import "regexp"

const maxUpstreamErrorBytes = 512

var (
	keyPattern      = regexp.MustCompile(`(sk-|key-)[A-Za-z0-9_-]{16,}`)
	bearerPattern   = regexp.MustCompile(`(?i)(Bearer\s+)[A-Za-z0-9_.-]{16,}`)
	urlQueryPattern = regexp.MustCompile(`\?[^\s"']+`)
	cookiePattern   = regexp.MustCompile(`(weirgate_session=)[^;\s"']+`)
)

// Sanitize scrubs credentials, bearer tokens, session cookies, and URL query
// parameters from strings before they reach logs or usage records.
func Sanitize(s string) string {
	if s == "" {
		return ""
	}
	s = keyPattern.ReplaceAllString(s, "[REDACTED]")
	s = bearerPattern.ReplaceAllString(s, "${1}[REDACTED]")
	s = urlQueryPattern.ReplaceAllString(s, "?[REDACTED]")
	s = cookiePattern.ReplaceAllString(s, "${1}[REDACTED]")
	return s
}

// SanitizeUpstreamError scrubs sensitive tokens and truncates to 512 bytes.
func SanitizeUpstreamError(s string) string {
	s = Sanitize(s)
	if len(s) > maxUpstreamErrorBytes {
		return s[:maxUpstreamErrorBytes-3] + "..."
	}
	return s
}
