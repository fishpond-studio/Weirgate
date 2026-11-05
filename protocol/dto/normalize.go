package dto

import (
	"regexp"
	"strings"
)

// dateSuffixRe matches trailing calendar version suffixes such as "-2024-08-06"
// or "-20250514" while preserving semantic suffixes like "-mini" or "-4-6".
var dateSuffixRe = regexp.MustCompile(`-(?:20\d{2}-\d{2}-\d{2}|20\d{2}(?:0[1-9]|1[0-2])(?:0[1-9]|[12]\d|3[01]))$`)

// NormalizeModelName canonicalizes a model identifier for fallback lookup.
//
// It trims whitespace, lowercases the identifier, and strips a trailing date
// suffix. The normalized string is used ONLY for matching abilities when an
// exact match is absent; it never replaces the model name sent upstream.
func NormalizeModelName(s string) string {
	s = strings.TrimSpace(s)
	s = strings.ToLower(s)
	if m := dateSuffixRe.FindString(s); m != "" {
		s = strings.TrimSuffix(s, m)
	}
	return s
}
