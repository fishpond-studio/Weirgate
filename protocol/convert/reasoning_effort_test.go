package convert

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fishpond-studio/Weirgate/protocol/canon"
)

func TestReasoningEffort_ChatCompletionsRoundTrip(t *testing.T) {
	t.Parallel()

	req, err := ParseOpenAIChatRequest([]byte(`{
		"model": "gpt-5",
		"messages": [{"role":"user","content":"hi"}],
		"reasoning_effort": "high"
	}`))
	require.NoError(t, err)

	got, err := OpenAIChatRequestToCanon(req)
	require.NoError(t, err)
	assert.Equal(t, "high", got.ReasoningEffort)

	back, err := CanonToOpenAIChatRequest(got)
	require.NoError(t, err)
	assert.Equal(t, "high", back.ReasoningEffort)
}

func TestReasoningEffort_FromResponsesEntry(t *testing.T) {
	t.Parallel()

	req, err := ParseOpenAIResponsesRequest([]byte(`{
		"model": "gpt-5",
		"input": "hi",
		"reasoning": {"effort": "minimal", "summary": "auto"}
	}`))
	require.NoError(t, err)

	got, err := OpenAIResponsesRequestToCanon(req)
	require.NoError(t, err)
	assert.Equal(t, "minimal", got.ReasoningEffort)

	// The effort must reach an OpenAI-compatible upstream as reasoning_effort.
	back, err := CanonToOpenAIChatRequest(got)
	require.NoError(t, err)
	assert.Equal(t, "minimal", back.ReasoningEffort)
}

func TestReasoningEffort_OmittedWhenAbsent(t *testing.T) {
	t.Parallel()

	req, err := ParseOpenAIChatRequest([]byte(`{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}]}`))
	require.NoError(t, err)
	got, err := OpenAIChatRequestToCanon(req)
	require.NoError(t, err)
	assert.Empty(t, got.ReasoningEffort)

	back, err := CanonToOpenAIChatRequest(got)
	require.NoError(t, err)
	assert.Empty(t, back.ReasoningEffort)
}

// Clients built for o-series models send reasoning_effort unconditionally.
// Claude and Gemini express reasoning through their own budget fields, so the
// value is dropped rather than turning a routable request into a 400.
func TestReasoningEffort_ToleratedByClaudeAndGemini(t *testing.T) {
	t.Parallel()

	req := &canon.ChatRequest{
		Model:           "m",
		ReasoningEffort: "high",
		Messages: []canon.Message{{
			Role:    canon.RoleUser,
			Content: []canon.ContentBlock{canon.TextBlock("hi")},
		}},
	}

	cl, err := CanonToClaudeRequest(req, 4096)
	require.NoError(t, err)
	require.NotEmpty(t, cl.Messages)

	gem, err := CanonToGeminiRequest(req)
	require.NoError(t, err)
	require.NotNil(t, gem)
}
