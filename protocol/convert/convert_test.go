package convert

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/samber/lo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/fishpond-studio/Weirgate/protocol/canon"
	"github.com/fishpond-studio/Weirgate/protocol/dto"
)

func TestValidateOpenAIChatRequest_Boundaries(t *testing.T) {
	t.Parallel()

	bigMsg := `"` + strings.Repeat("a", MaxMessageContentSize+10) + `"`

	tests := []struct {
		name    string
		raw     string
		wantErr error
	}{
		{"invalid json", `{`, ErrInvalidJSON},
		{"missing model", `{"messages":[{"role":"user","content":"hi"}]}`, ErrMissingModel},
		{"model too long", `{"model":"` + strings.Repeat("m", 256) + `","messages":[{"role":"user","content":"hi"}]}`, ErrModelTooLong},
		{"empty messages", `{"model":"gpt-4o","messages":[]}`, ErrMissingMessages},
		{"invalid role", `{"model":"gpt-4o","messages":[{"role":"invalid","content":"hi"}]}`, ErrInvalidRole},
		{"tool missing call id", `{"model":"gpt-4o","messages":[{"role":"tool","content":"ok"}]}`, ErrMissingToolCallID},
		{"message too large", `{"model":"gpt-4o","messages":[{"role":"user","content":` + bigMsg + `}]}`, ErrMessageTooLarge},
		{"n > 1", `{"model":"gpt-4o","n":2,"messages":[{"role":"user","content":"hi"}]}`, ErrUnsupportedN},
		{"max_tokens <= 0", `{"model":"gpt-4o","max_tokens":0,"messages":[{"role":"user","content":"hi"}]}`, ErrMaxTokensTooSmall},
		{"max_tokens > 65536", `{"model":"gpt-4o","max_tokens":70000,"messages":[{"role":"user","content":"hi"}]}`, ErrMaxTokensTooLarge},
		{"max_completion_tokens > 65536", `{"model":"gpt-4o","max_completion_tokens":70000,"messages":[{"role":"user","content":"hi"}]}`, ErrMaxTokensTooLarge},
		{"temperature > 2", `{"model":"gpt-4o","temperature":2.5,"messages":[{"role":"user","content":"hi"}]}`, ErrInvalidTemperature},
		{"top_p <= 0", `{"model":"gpt-4o","top_p":0,"messages":[{"role":"user","content":"hi"}]}`, ErrInvalidTopP},
		{"logprobs true", `{"model":"gpt-4o","logprobs":true,"messages":[{"role":"user","content":"hi"}]}`, ErrUnsupportedParameter},
		{"legacy functions", `{"model":"gpt-4o","functions":[{"name":"f"}],"messages":[{"role":"user","content":"hi"}]}`, ErrUnsupportedParameter},
		{"unknown stream_options field", `{"model":"gpt-4o","stream":true,"stream_options":{"foo":1},"messages":[{"role":"user","content":"hi"}]}`, ErrUnsupportedParameter},
		{"invalid response_format", `{"model":"gpt-4o","response_format":{"type":"xml"},"messages":[{"role":"user","content":"hi"}]}`, ErrInvalidResponseFormat},
		{"invalid tool type", `{"model":"gpt-4o","tools":[{"type":"code_interpreter"}],"messages":[{"role":"user","content":"hi"}]}`, ErrInvalidToolType},
		{"missing tool function name", `{"model":"gpt-4o","tools":[{"type":"function","function":{}}],"messages":[{"role":"user","content":"hi"}]}`, ErrMissingToolName},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			_, err := ParseOpenAIChatRequest([]byte(tt.raw))
			require.Error(t, err)
			assert.True(t, IsClientError(err))
			assert.ErrorIs(t, err, tt.wantErr)
		})
	}
}

func TestValidateClaudeRequest_Boundaries(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		raw     string
		wantErr error
	}{
		{"missing max_tokens", `{"model":"claude-sonnet-4-6","messages":[{"role":"user","content":"hi"}]}`, ErrMissingMaxTokens},
		{"max_tokens too large", `{"model":"claude-sonnet-4-6","max_tokens":99999,"messages":[{"role":"user","content":"hi"}]}`, ErrMaxTokensTooLarge},
		{"betas unsupported", `{"model":"claude-sonnet-4-6","max_tokens":100,"betas":["x"],"messages":[{"role":"user","content":"hi"}]}`, ErrUnsupportedParameter},
		{"invalid role system", `{"model":"claude-sonnet-4-6","max_tokens":100,"messages":[{"role":"system","content":"hi"}]}`, ErrInvalidRole},
		{"empty messages", `{"model":"claude-sonnet-4-6","max_tokens":100,"messages":[]}`, ErrMissingMessages},
		{"missing tool name", `{"model":"claude-sonnet-4-6","max_tokens":100,"tools":[{"input_schema":{}}],"messages":[{"role":"user","content":"hi"}]}`, ErrMissingToolName},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			_, err := ParseClaudeRequest([]byte(tt.raw))
			require.Error(t, err)
			assert.True(t, IsClientError(err))
			assert.ErrorIs(t, err, tt.wantErr)
		})
	}
}

func TestClaudePrependUserWhenFirstIsAssistant(t *testing.T) {
	t.Parallel()

	req, err := ParseClaudeRequest([]byte(`{
		"model": "claude-sonnet-4-6",
		"max_tokens": 128,
		"messages": [{"role": "assistant", "content": "Prefill"}]
	}`))
	require.NoError(t, err)
	assert.False(t, CanPassthroughClaude(req))

	c, err := ClaudeRequestToCanon(req)
	require.NoError(t, err)
	require.Len(t, c.Messages, 2)
	assert.Equal(t, canon.RoleUser, c.Messages[0].Role)
	assert.Equal(t, canon.RoleAssistant, c.Messages[1].Role)

	// Also verify CanonToGeminiRequest guarantees contents[0].role == "user"
	// even when the canonical request starts with an assistant prefill turn
	// (e.g. from OpenAI entry or direct canon construction).
	oaPrefill, err := ParseOpenAIChatRequest([]byte(`{
		"model": "gemini-2.5-pro",
		"messages": [
			{"role": "system", "content": "Return JSON"},
			{"role": "assistant", "content": "{"}
		]
	}`))
	require.NoError(t, err)
	canonPrefill, err := OpenAIChatRequestToCanon(oaPrefill)
	require.NoError(t, err)
	require.Len(t, canonPrefill.Messages, 1)
	assert.Equal(t, canon.RoleAssistant, canonPrefill.Messages[0].Role)

	gemReq, err := CanonToGeminiRequest(canonPrefill)
	require.NoError(t, err)
	require.Len(t, gemReq.Contents, 2)
	assert.Equal(t, "user", gemReq.Contents[0].Role)
	assert.Equal(t, "model", gemReq.Contents[1].Role)
	require.NotNil(t, gemReq.Contents[1].Parts[0].Text)
	assert.Equal(t, "{", *gemReq.Contents[1].Parts[0].Text)
}

func TestUnsupportedCrossProtocolParametersReturn400(t *testing.T) {
	t.Parallel()

	base := func() *canon.ChatRequest {
		return &canon.ChatRequest{
			Model:    "m",
			Messages: []canon.Message{{Role: canon.RoleUser, Content: []canon.ContentBlock{canon.TextBlock("hi")}}},
		}
	}

	// OpenAI rejects top_k and thinking.
	withTopK := base()
	withTopK.TopK = lo.ToPtr(40)
	_, err := CanonToOpenAIChatRequest(withTopK)
	assert.ErrorIs(t, err, ErrUnsupportedParameter)

	withThinking := base()
	withThinking.Thinking = json.RawMessage(`{"type":"enabled","budget_tokens":1024}`)
	_, err = CanonToOpenAIChatRequest(withThinking)
	assert.ErrorIs(t, err, ErrUnsupportedParameter)
	_, err = CanonToGeminiRequest(withThinking)
	assert.ErrorIs(t, err, ErrUnsupportedParameter)

	// Claude and Gemini reject seed, penalties, and json_object response_format.
	for _, fn := range []func(*canon.ChatRequest) error{
		func(r *canon.ChatRequest) error { _, err := CanonToClaudeRequest(r, 4096); return err },
		func(r *canon.ChatRequest) error { _, err := CanonToGeminiRequest(r); return err },
	} {
		r1 := base()
		r1.Seed = lo.ToPtr(int64(42))
		assert.ErrorIs(t, fn(r1), ErrUnsupportedParameter)

		r2 := base()
		r2.PresencePenalty = lo.ToPtr(0.5)
		assert.ErrorIs(t, fn(r2), ErrUnsupportedParameter)

		r3 := base()
		r3.FrequencyPenalty = lo.ToPtr(0.5)
		assert.ErrorIs(t, fn(r3), ErrUnsupportedParameter)

		r4 := base()
		r4.ResponseFormat = &canon.ResponseFormat{Type: "json_object"}
		assert.ErrorIs(t, fn(r4), ErrUnsupportedParameter)

		// Default text response_format is lossless and allowed.
		r5 := base()
		r5.ResponseFormat = &canon.ResponseFormat{Type: "text"}
		assert.NoError(t, fn(r5))
	}
}

func TestResponseCrossProtocolRoundTrips(t *testing.T) {
	t.Parallel()

	// OpenAI -> canon -> Claude & Gemini
	oaResp := &dto.ChatResponse{
		ID:    "chatcmpl-1",
		Model: "gpt-4o-2024-08-06",
		Choices: []dto.OpenAIChoice{{
			Index: 0,
			Message: dto.OpenAIMessage{
				Role:    "assistant",
				Content: json.RawMessage(`"Let me check"`),
				ToolCalls: []dto.OpenAIToolCall{{
					ID:   "call_abc",
					Type: "function",
					Function: dto.OpenAIFunctionCall{
						Name:      "get_weather",
						Arguments: `{"city":"Tokyo"}`,
					},
				}},
			},
			FinishReason: "tool_calls",
		}},
		Usage: &dto.OpenAIUsage{PromptTokens: 15, CompletionTokens: 7, TotalTokens: 22},
	}

	cResp, err := OpenAIChatResponseToCanon(oaResp)
	require.NoError(t, err)
	assert.Equal(t, canon.StopReasonToolUse, cResp.StopReason)
	assert.Equal(t, 15, cResp.Usage.InputTokens)
	assert.Equal(t, 7, cResp.Usage.OutputTokens)

	clResp, err := CanonToClaudeResponse(cResp, "claude-alias")
	require.NoError(t, err)
	assert.Equal(t, "claude-alias", clResp.Model)
	require.NotNil(t, clResp.StopReason)
	assert.Equal(t, "tool_use", *clResp.StopReason)
	require.Len(t, clResp.Content, 2)
	assert.Equal(t, "tool_use", clResp.Content[1].Type)

	// Claude -> canon -> OpenAI (including thinking + refusal/max_tokens)
	stopMax := "max_tokens"
	thinkingText := "step by step"
	answerText := "42"
	clIn := &dto.ClaudeResponse{
		ID:         "msg_9",
		Model:      "claude-sonnet-4-6",
		StopReason: &stopMax,
		Content: []dto.ClaudeContentBlock{
			{Type: "thinking", Thinking: &thinkingText, Signature: "sig_1"},
			{Type: "text", Text: &answerText},
		},
		Usage: dto.ClaudeUsage{InputTokens: 20, OutputTokens: 10},
	}
	cFromClaude, err := ClaudeResponseToCanon(clIn)
	require.NoError(t, err)
	assert.Equal(t, canon.StopReasonLength, cFromClaude.StopReason)

	oaOut, err := CanonToOpenAIChatResponse(cFromClaude, "gpt-4o")
	require.NoError(t, err)
	assert.Equal(t, "length", oaOut.Choices[0].FinishReason)
	assert.JSONEq(t, `"42"`, string(oaOut.Choices[0].Message.Content))
	assert.Equal(t, 30, oaOut.Usage.TotalTokens)

	gemOut, err := CanonToGeminiResponse(cFromClaude)
	require.NoError(t, err)
	assert.Equal(t, "MAX_TOKENS", gemOut.Candidates[0].FinishReason)
}

func TestEmbeddingsConversionsAndBase64(t *testing.T) {
	t.Parallel()

	raw := []byte(`{"model":"text-embedding-3-small","input":["hello","world"],"encoding_format":"base64"}`)
	oaReq, err := ParseOpenAIEmbeddingRequest(raw)
	require.NoError(t, err)

	cReq, err := OpenAIEmbeddingRequestToCanon(oaReq)
	require.NoError(t, err)
	assert.Equal(t, []string{"hello", "world"}, cReq.Inputs)
	assert.Equal(t, "base64", cReq.EncodingFormat)

	gemBatch, err := CanonToGeminiEmbeddingRequest(cReq, "text-embedding-004")
	require.NoError(t, err)
	require.Len(t, gemBatch.Requests, 2)
	assert.Equal(t, "models/text-embedding-004", gemBatch.Requests[0].Model)

	gemResp := &dto.GeminiEmbedBatchResponse{
		Embeddings: []dto.GeminiContentEmbedding{
			{Values: []float64{0.25, -0.5}},
			{Values: []float64{1.0, 0.0}},
		},
	}
	cResp, err := GeminiEmbeddingResponseToCanon(gemResp, "text-embedding-004")
	require.NoError(t, err)

	// Render as base64 for OpenAI client and round-trip back to canon floats!
	oaEmbResp, err := CanonToOpenAIEmbeddingResponse(cResp, "text-embedding-3-small", "base64")
	require.NoError(t, err)
	require.Len(t, oaEmbResp.Data, 2)
	_, isString := oaEmbResp.Data[0].Embedding.(string)
	assert.True(t, isString)

	roundTripped, err := OpenAIEmbeddingResponseToCanon(oaEmbResp)
	require.NoError(t, err)
	assert.InDelta(t, 0.25, roundTripped.Embeddings[0].Embedding[0], 1e-6)
	assert.InDelta(t, -0.5, roundTripped.Embeddings[0].Embedding[1], 1e-6)

	// Also render as float array.
	oaFloatResp, err := CanonToOpenAIEmbeddingResponse(cResp, "text-embedding-3-small", "float")
	require.NoError(t, err)
	floats, ok := oaFloatResp.Data[0].Embedding.([]float64)
	require.True(t, ok)
	assert.Equal(t, []float64{0.25, -0.5}, floats)

	oaUpstreamReq, err := CanonToOpenAIEmbeddingRequest(cReq)
	require.NoError(t, err)
	assert.JSONEq(t, `["hello","world"]`, string(oaUpstreamReq.Input))
}

func TestPassthroughRewritersPreserveUnknownFields(t *testing.T) {
	t.Parallel()

	raw := []byte(`{
		"model": "gpt-4o-alias",
		"messages": [{"role": "user", "content": "hi"}],
		"tools": [{"function": {"name": "ping"}}],
		"vendor_custom_ext": {"trace": "abc-123"},
		"stream": true
	}`)
	rewritten, err := RewriteOpenAIPassthrough(raw, "gpt-4o-2024-08-06", true, 0)
	require.NoError(t, err)

	assert.Equal(t, "gpt-4o-2024-08-06", gjson.GetBytes(rewritten, "model").String())
	assert.Equal(t, "function", gjson.GetBytes(rewritten, "tools.0.type").String())
	assert.True(t, gjson.GetBytes(rewritten, "stream_options.include_usage").Bool())
	assert.Equal(t, "abc-123", gjson.GetBytes(rewritten, "vendor_custom_ext.trace").String())

	clRaw := []byte(`{"model":"claude-alias","max_tokens":100,"messages":[{"role":"user","content":"hi"}],"extra_flag":true}`)
	clReq, err := ParseClaudeRequest(clRaw)
	require.NoError(t, err)
	assert.True(t, CanPassthroughClaude(clReq))

	clRewritten, err := RewriteClaudePassthrough(clRaw, "claude-sonnet-4-6", 0)
	require.NoError(t, err)
	assert.Equal(t, "claude-sonnet-4-6", gjson.GetBytes(clRewritten, "model").String())
	assert.True(t, gjson.GetBytes(clRewritten, "extra_flag").Bool())
}

func TestStreamCrossProtocol_OpenAIToClaudeAndBack(t *testing.T) {
	t.Parallel()

	// Simulate OpenAI upstream chunks -> canon -> Claude SSE renderer
	parser := NewOpenAIStreamState()
	renderer := NewClaudeStreamRenderer("claude-sonnet-4-6")

	hello := "Hello"
	stop := "tool_calls"
	chunks := []*dto.ChatStreamChunk{
		{
			ID:    "chatcmpl-s1",
			Model: "gpt-4o",
			Choices: []dto.OpenAIStreamChoice{{
				Delta: dto.OpenAIStreamDelta{Role: "assistant", Content: &hello},
			}},
		},
		{
			ID: "chatcmpl-s1",
			Choices: []dto.OpenAIStreamChoice{{
				Delta: dto.OpenAIStreamDelta{
					ToolCalls: []dto.OpenAIToolCall{{
						Index: lo.ToPtr(0),
						ID:    "call_1",
						Type:  "function",
						Function: dto.OpenAIFunctionCall{
							Name:      "get_weather",
							Arguments: `{"city":`,
						},
					}},
				},
			}},
		},
		{
			ID: "chatcmpl-s1",
			Choices: []dto.OpenAIStreamChoice{{
				Delta: dto.OpenAIStreamDelta{
					ToolCalls: []dto.OpenAIToolCall{{
						Index: lo.ToPtr(0),
						Function: dto.OpenAIFunctionCall{
							Arguments: `"Tokyo"}`,
						},
					}},
				},
				FinishReason: &stop,
			}},
			Usage: &dto.OpenAIUsage{PromptTokens: 11, CompletionTokens: 6, TotalTokens: 17},
		},
	}

	var canonEvents []canon.StreamEvent
	for _, ch := range chunks {
		evts, err := parser.ChunkToCanon(ch)
		require.NoError(t, err)
		canonEvents = append(canonEvents, evts...)
	}
	canonEvents = append(canonEvents, parser.DoneToCanon()...)
	require.NotNil(t, parser.FinalUsage())
	assert.Equal(t, 11, parser.FinalUsage().InputTokens)
	assert.Equal(t, 6, parser.FinalUsage().OutputTokens)

	var claudeOut bytes.Buffer
	gotTerminal := false
	for _, ev := range canonEvents {
		b, term, err := renderer.Render(ev)
		require.NoError(t, err)
		claudeOut.Write(b)
		if term {
			gotTerminal = true
		}
	}
	assert.True(t, gotTerminal)
	rendered := claudeOut.String()
	assert.Contains(t, rendered, "event: message_start\n")
	assert.Contains(t, rendered, "event: content_block_start\n")
	assert.Contains(t, rendered, `"type":"text_delta","text":"Hello"`)
	assert.Contains(t, rendered, `"type":"input_json_delta","partial_json":"{\"city\":"`)
	assert.Contains(t, rendered, `"stop_reason":"tool_use"`)
	assert.Contains(t, rendered, "event: message_stop\n")

	// Now parse those exact Claude SSE frames back through ClaudeStreamState -> OpenAIStreamRenderer!
	clState := NewClaudeStreamState()
	oaRenderer := NewOpenAIStreamRenderer("gpt-4o")
	var oaOut bytes.Buffer
	oaTerminal := false

	for _, frame := range strings.Split(strings.TrimSpace(rendered), "\n\n") {
		lines := strings.Split(frame, "\n")
		require.Len(t, lines, 2)
		eventType := strings.TrimPrefix(lines[0], "event: ")
		data := strings.TrimPrefix(lines[1], "data: ")
		var ce dto.ClaudeStreamEvent
		require.NoError(t, json.Unmarshal([]byte(data), &ce))
		ce.Type = eventType

		evts, err := clState.EventToCanon(&ce)
		require.NoError(t, err)
		for _, ev := range evts {
			b, term, err := oaRenderer.Render(ev)
			require.NoError(t, err)
			oaOut.Write(b)
			if term {
				oaTerminal = true
			}
		}
	}
	assert.True(t, oaTerminal)
	assert.Contains(t, oaOut.String(), `"content":"Hello"`)
	assert.Contains(t, oaOut.String(), `"finish_reason":"tool_calls"`)
	assert.True(t, strings.HasSuffix(oaOut.String(), "data: [DONE]\n\n"))
}

func TestStreamCrossProtocol_GeminiToOpenAIAndClaude(t *testing.T) {
	t.Parallel()

	gemState := NewGeminiStreamState("gemini-2.5-pro")
	part1 := "Kon"
	part2 := "nichiwa"

	ev1, err := gemState.ChunkToCanon(&dto.GeminiResponse{
		ResponseID: "gem_stream_1",
		Candidates: []dto.GeminiCandidate{{
			Content: dto.GeminiContent{
				Role:  "model",
				Parts: []dto.GeminiPart{{Text: &part1}},
			},
		}},
	})
	require.NoError(t, err)

	ev2, err := gemState.ChunkToCanon(&dto.GeminiResponse{
		Candidates: []dto.GeminiCandidate{{
			Content: dto.GeminiContent{
				Role: "model",
				Parts: []dto.GeminiPart{
					{Text: &part2},
					{FunctionCall: &dto.GeminiFunctionCall{
						Name: "get_weather",
						Args: json.RawMessage(`{"city":"Osaka"}`),
					}},
				},
			},
			FinishReason: "STOP",
		}},
		UsageMetadata: &dto.GeminiUsageMetadata{PromptTokenCount: 9, CandidatesTokenCount: 5},
	})
	require.NoError(t, err)

	all := append([]canon.StreamEvent{}, ev1...)
	all = append(all, ev2...)
	all = append(all, gemState.FinishToCanon()...)

	oaRenderer := NewOpenAIStreamRenderer("gemini-alias")
	var oaBuf bytes.Buffer
	for _, ev := range all {
		b, _, err := oaRenderer.Render(ev)
		require.NoError(t, err)
		oaBuf.Write(b)
	}
	assert.Contains(t, oaBuf.String(), `"finish_reason":"tool_calls"`)
	assert.True(t, strings.HasSuffix(oaBuf.String(), "data: [DONE]\n\n"))

	// Stream error propagation on both renderers.
	boom := errors.New("upstream boom")
	_, term, err := oaRenderer.Render(canon.StreamEvent{Type: canon.EventError, Err: boom})
	assert.False(t, term)
	assert.ErrorIs(t, err, boom)

	clRenderer := NewClaudeStreamRenderer("claude-sonnet-4-6")
	errBytes, term, err := clRenderer.Render(canon.StreamEvent{Type: canon.EventError, Err: boom})
	assert.False(t, term)
	assert.ErrorIs(t, err, boom)
	assert.Contains(t, string(errBytes), "event: error")
}

func TestPassthroughWritesResolvedOutputBudget(t *testing.T) {
	t.Parallel()

	// No max_tokens in the client request: the resolved budget is written.
	oaRaw := []byte(`{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}]}`)
	out, err := RewriteOpenAIPassthrough(oaRaw, "gpt-4o-2024-08-06", false, 64)
	require.NoError(t, err)
	assert.Equal(t, int64(64), gjson.GetBytes(out, "max_tokens").Int())

	// A client-specified max_tokens wins over the resolved default.
	explicit := []byte(`{"model":"gpt-4o","max_tokens":7,"messages":[{"role":"user","content":"hi"}]}`)
	out, err = RewriteOpenAIPassthrough(explicit, "m", false, 64)
	require.NoError(t, err)
	assert.Equal(t, int64(7), gjson.GetBytes(out, "max_tokens").Int())

	// Budget 0 leaves the body without max_tokens.
	out, err = RewriteOpenAIPassthrough(oaRaw, "m", false, 0)
	require.NoError(t, err)
	assert.False(t, gjson.GetBytes(out, "max_tokens").Exists())

	// Claude passthrough behaves the same way.
	clRaw := []byte(`{"model":"claude-alias","messages":[{"role":"user","content":"hi"}]}`)
	out, err = RewriteClaudePassthrough(clRaw, "claude-sonnet-4-6", 64)
	require.NoError(t, err)
	assert.Equal(t, int64(64), gjson.GetBytes(out, "max_tokens").Int())

	clExplicit := []byte(`{"model":"c","max_tokens":9,"messages":[{"role":"user","content":"hi"}]}`)
	out, err = RewriteClaudePassthrough(clExplicit, "c2", 64)
	require.NoError(t, err)
	assert.Equal(t, int64(9), gjson.GetBytes(out, "max_tokens").Int())

	out, err = RewriteClaudePassthrough(clRaw, "c", 0)
	require.NoError(t, err)
	assert.False(t, gjson.GetBytes(out, "max_tokens").Exists())
}

// [Round 4 #3/#4] Passthrough budget injection must respect max_completion_tokens
// and treat a null max_tokens as "not specified".
func TestRound4_PassthroughOutputBudgetPrecedence(t *testing.T) {
	t.Parallel()

	// An explicit max_completion_tokens is the effective budget: no max_tokens is
	// added, because o-series models reject it.
	raw := []byte(`{"model":"o3","max_completion_tokens":64,"messages":[{"role":"user","content":"hi"}]}`)
	out, err := RewriteOpenAIPassthrough(raw, "o3", false, 128)
	require.NoError(t, err)
	assert.False(t, gjson.GetBytes(out, "max_tokens").Exists(),
		"max_tokens must not be injected when max_completion_tokens is already set")
	assert.Equal(t, int64(64), gjson.GetBytes(out, "max_completion_tokens").Int())

	// A null max_tokens means "not specified": the budget is filled in.
	rawNull := []byte(`{"model":"gpt-4o","max_tokens":null,"messages":[{"role":"user","content":"hi"}]}`)
	out, err = RewriteOpenAIPassthrough(rawNull, "gpt-4o", false, 64)
	require.NoError(t, err)
	assert.Equal(t, int64(64), gjson.GetBytes(out, "max_tokens").Int())

	// A real max_tokens still wins.
	rawReal := []byte(`{"model":"gpt-4o","max_tokens":7,"messages":[{"role":"user","content":"hi"}]}`)
	out, err = RewriteOpenAIPassthrough(rawReal, "gpt-4o", false, 64)
	require.NoError(t, err)
	assert.Equal(t, int64(7), gjson.GetBytes(out, "max_tokens").Int())
}

// [Round 5] When the client's request mentioned max_completion_tokens, the
// resolved budget follows that field even when its value was null: o-series
// models reject max_tokens. A request without any budget field still gets
// max_tokens.
func TestRound5_PassthroughFollowsCompletionTokensDialect(t *testing.T) {
	t.Parallel()

	rawNull := []byte(`{"model":"o3","max_completion_tokens":null,"messages":[{"role":"user","content":"hi"}]}`)
	out, err := RewriteOpenAIPassthrough(rawNull, "o3", false, 64)
	require.NoError(t, err)
	assert.False(t, gjson.GetBytes(out, "max_tokens").Exists(),
		"a request that mentioned max_completion_tokens must not receive max_tokens")
	assert.Equal(t, int64(64), gjson.GetBytes(out, "max_completion_tokens").Int())

	rawZero := []byte(`{"model":"o3","max_completion_tokens":0,"messages":[{"role":"user","content":"hi"}]}`)
	out, err = RewriteOpenAIPassthrough(rawZero, "o3", false, 64)
	require.NoError(t, err)
	assert.False(t, gjson.GetBytes(out, "max_tokens").Exists())
	assert.Equal(t, int64(64), gjson.GetBytes(out, "max_completion_tokens").Int())

	rawPlain := []byte(`{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}]}`)
	out, err = RewriteOpenAIPassthrough(rawPlain, "gpt-4o", false, 64)
	require.NoError(t, err)
	assert.Equal(t, int64(64), gjson.GetBytes(out, "max_tokens").Int())
}
