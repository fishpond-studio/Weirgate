package relay

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestExtractPassthroughChatUsage_OpenAICacheTokens(t *testing.T) {
	t.Parallel()
	body := []byte(`{"usage":{"prompt_tokens":12,"completion_tokens":8,"prompt_tokens_details":{"cached_tokens":5}}}`)
	got := extractPassthroughChatUsage(EntryOpenAI, body)
	assert.Equal(t, 12, got.InputTokens)
	assert.Equal(t, 8, got.OutputTokens)
	assert.Equal(t, 5, got.CacheReadInputTokens)
	assert.Equal(t, 0, got.CacheCreationInputTokens)
}
