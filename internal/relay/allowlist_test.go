package relay

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestModelAllowed(t *testing.T) {
	cases := []struct {
		name      string
		allowlist []string
		model     string
		want      bool
	}{
		{"empty allowlist allows everything", nil, "gpt-4o", true},
		{"listed model allowed", []string{"gpt-4o", "claude-sonnet"}, "gpt-4o", true},
		{"unlisted model rejected", []string{"gpt-4o"}, "gpt-4o-mini", false},
		{"exact match only, no prefix", []string{"gpt-4o"}, "gpt-4o-mini", false},
		{"case sensitive", []string{"gpt-4o"}, "GPT-4O", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, modelAllowed(tc.allowlist, tc.model))
		})
	}
}
