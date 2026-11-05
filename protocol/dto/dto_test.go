package dto

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNormalizeModelName(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		input string
		want  string
	}{
		{"exact lowercase", "gpt-4o", "gpt-4o"},
		{"trim and lower", "  GPT-4o-Mini  ", "gpt-4o-mini"},
		{"strip dashed date", "gpt-4o-2024-08-06", "gpt-4o"},
		{"strip compact date", "claude-sonnet-4-20250514", "claude-sonnet-4"},
		{"keep semantic suffix", "claude-sonnet-4-6", "claude-sonnet-4-6"},
		{"keep mini suffix", "gpt-4o-mini", "gpt-4o-mini"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, NormalizeModelName(tt.input))
		})
	}
}

func TestOpenAIStop_UnmarshalJSON(t *testing.T) {
	t.Parallel()

	var single ChatRequest
	require.NoError(t, json.Unmarshal([]byte(`{"model":"gpt-4o","stop":"\n\n"}`), &single))
	assert.Equal(t, OpenAIStop{"\n\n"}, single.Stop)

	var list ChatRequest
	require.NoError(t, json.Unmarshal([]byte(`{"model":"gpt-4o","stop":["a","b"]}`), &list))
	assert.Equal(t, OpenAIStop{"a", "b"}, list.Stop)

	var nullStop ChatRequest
	require.NoError(t, json.Unmarshal([]byte(`{"model":"gpt-4o","stop":null}`), &nullStop))
	assert.Nil(t, nullStop.Stop)

	var invalid ChatRequest
	require.Error(t, json.Unmarshal([]byte(`{"model":"gpt-4o","stop":123}`), &invalid))
}
