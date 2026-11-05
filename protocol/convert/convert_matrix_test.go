package convert

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/samber/lo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fishpond-studio/Weirgate/protocol/canon"
	"github.com/fishpond-studio/Weirgate/protocol/dto"
)

func TestToolChoiceMatrixAllDirections(t *testing.T) {
	t.Parallel()

	modes := []*canon.ToolChoice{
		{Mode: canon.ToolChoiceAuto},
		{Mode: canon.ToolChoiceNone},
		{Mode: canon.ToolChoiceRequired},
		{Mode: canon.ToolChoiceSpecific, Name: "lookup"},
	}

	for _, tc := range modes {
		req := &canon.ChatRequest{
			Model:      "m",
			Messages:   []canon.Message{{Role: canon.RoleUser, Content: []canon.ContentBlock{canon.TextBlock("hi")}}},
			Tools:      []canon.Tool{{Name: "lookup"}},
			ToolChoice: tc,
		}

		// Canon <-> OpenAI
		oaReq, err := CanonToOpenAIChatRequest(req)
		require.NoError(t, err)
		backOA, err := OpenAIChatRequestToCanon(oaReq)
		require.NoError(t, err)
		assert.Equal(t, tc, backOA.ToolChoice)

		// Canon <-> Claude
		clReq, err := CanonToClaudeRequest(req, 512)
		require.NoError(t, err)
		backCL, err := ClaudeRequestToCanon(clReq)
		require.NoError(t, err)
		assert.Equal(t, tc, backCL.ToolChoice)

		// Canon <-> Gemini
		gemReq, err := CanonToGeminiRequest(req)
		require.NoError(t, err)
		backGem, err := GeminiRequestToCanon(gemReq, "m")
		require.NoError(t, err)
		assert.Equal(t, tc, backGem.ToolChoice)
	}

	// Unsupported tool_choice values return client errors.
	_, err := parseOpenAIToolChoice(json.RawMessage(`"bogus"`))
	assert.ErrorIs(t, err, ErrUnsupportedParameter)
	_, err = parseOpenAIToolChoice(json.RawMessage(`{"type":"other"}`))
	assert.ErrorIs(t, err, ErrUnsupportedParameter)
	_, err = parseClaudeToolChoice(json.RawMessage(`{"type":"tool"}`))
	assert.ErrorIs(t, err, ErrInvalidJSON)
	_, err = parseClaudeToolChoice(json.RawMessage(`{"type":"bogus"}`))
	assert.ErrorIs(t, err, ErrUnsupportedParameter)
	_, err = marshalOpenAIToolChoice(&canon.ToolChoice{Mode: "bogus"})
	assert.ErrorIs(t, err, ErrUnsupportedParameter)
	_, err = marshalClaudeToolChoice(&canon.ToolChoice{Mode: "bogus"})
	assert.ErrorIs(t, err, ErrUnsupportedParameter)
	_, err = canonToolChoiceToGemini(&canon.ToolChoice{Mode: "bogus"})
	assert.ErrorIs(t, err, ErrUnsupportedParameter)
}

func TestStopReasonMatrixAllDirections(t *testing.T) {
	t.Parallel()

	cases := []struct {
		canonStop canon.StopReason
		oaFinish  string
		clStop    string
		gemFinish string
	}{
		{canon.StopReasonStop, "stop", "end_turn", "STOP"},
		{canon.StopReasonLength, "length", "max_tokens", "MAX_TOKENS"},
		{canon.StopReasonToolUse, "tool_calls", "tool_use", "STOP"},
		{canon.StopReasonContentFilter, "content_filter", "refusal", "SAFETY"},
	}

	for _, c := range cases {
		resp := &canon.ChatResponse{
			Content:    []canon.ContentBlock{canon.TextBlock("ok")},
			StopReason: c.canonStop,
			Usage:      canon.Usage{InputTokens: 3, OutputTokens: 2},
		}

		oa, err := CanonToOpenAIChatResponse(resp, "")
		require.NoError(t, err)
		assert.Equal(t, c.oaFinish, oa.Choices[0].FinishReason)
		assert.True(t, strings.HasPrefix(oa.ID, "chatcmpl-"))
		cBackOA, err := OpenAIChatResponseToCanon(oa)
		require.NoError(t, err)
		assert.Equal(t, c.canonStop, cBackOA.StopReason)

		cl, err := CanonToClaudeResponse(resp, "")
		require.NoError(t, err)
		require.NotNil(t, cl.StopReason)
		assert.Equal(t, c.clStop, *cl.StopReason)
		assert.True(t, strings.HasPrefix(cl.ID, "msg_"))
		cBackCL, err := ClaudeResponseToCanon(cl)
		require.NoError(t, err)
		assert.Equal(t, c.canonStop, cBackCL.StopReason)

		gem, err := CanonToGeminiResponse(resp)
		require.NoError(t, err)
		assert.Equal(t, c.gemFinish, gem.Candidates[0].FinishReason)
	}

	assert.Equal(t, "OTHER", mapCanonStopToGemini(canon.StopReasonError))
	assert.Equal(t, canon.StopReasonError, mapGeminiFinishReason("OTHER", false))
	assert.Equal(t, canon.StopReasonContentFilter, mapGeminiFinishReason("RECITATION", false))
	assert.Equal(t, canon.StopReasonStop, mapGeminiFinishReason("UNKNOWN_REASON", false))
	assert.Equal(t, canon.StopReasonToolUse, mapOpenAIFinishReason("", true))
	assert.Equal(t, canon.StopReasonToolUse, mapClaudeStopReason("", true))
}

func TestMultimodalURLAndMultiSystemAndThinking(t *testing.T) {
	t.Parallel()

	req := &canon.ChatRequest{
		Model: "claude-sonnet-4-6",
		System: []canon.ContentBlock{
			canon.TextBlock("Rule 1"),
			canon.TextBlock("Rule 2"),
		},
		Messages: []canon.Message{
			{
				Role: canon.RoleUser,
				Content: []canon.ContentBlock{
					canon.TextBlock("Look"),
					{Type: canon.BlockImage, Image: &canon.ImageSource{URL: "https://example.com/pic.jpg"}},
				},
			},
			{
				Role: canon.RoleAssistant,
				Content: []canon.ContentBlock{
					{Type: canon.BlockThinking, Thinking: &canon.Thinking{Text: "hmm", Signature: "sig1"}},
					canon.TextBlock("Looks good"),
				},
			},
			{
				Role: canon.RoleUser,
				Content: []canon.ContentBlock{
					{
						Type: canon.BlockToolResult,
						ToolResult: &canon.ToolResult{
							ToolUseID: "t1",
							Content:   []canon.ContentBlock{canon.TextBlock(`{"ok":true}`)},
						},
					},
					canon.TextBlock("Follow-up"),
				},
			},
		},
		MaxTokens: lo.ToPtr(300),
	}

	// Canon <-> Claude (multi-block system + URL image + thinking)
	clReq, err := CanonToClaudeRequest(req, 1024)
	require.NoError(t, err)
	assert.True(t, strings.HasPrefix(string(clReq.System), "["))
	backCL, err := ClaudeRequestToCanon(clReq)
	require.NoError(t, err)
	require.Len(t, backCL.System, 2)
	assert.Equal(t, "https://example.com/pic.jpg", backCL.Messages[0].Content[1].Image.URL)

	// Canon -> OpenAI splits mixed user message (tool_result + regular text) cleanly.
	oaReq, err := CanonToOpenAIChatRequest(req)
	require.NoError(t, err)
	assert.Equal(t, "system", oaReq.Messages[0].Role)
	assert.Equal(t, "tool", oaReq.Messages[3].Role)
	assert.Equal(t, "user", oaReq.Messages[4].Role)

	// Canon <-> Gemini with thought parts & FileData URL image & JSON object tool result.
	reqNoThinkingTop := *req
	gemReq, err := CanonToGeminiRequest(&reqNoThinkingTop)
	require.NoError(t, err)
	backGem, err := GeminiRequestToCanon(gemReq, "gemini-2.5-pro")
	require.NoError(t, err)
	assert.Equal(t, canon.BlockThinking, backGem.Messages[1].Content[0].Type)
	assert.Equal(t, "https://example.com/pic.jpg", backGem.Messages[0].Content[1].Image.URL)

	// MaxTokens precedence in OpenAI: larger of max_tokens and max_completion_tokens wins.
	assert.Equal(t, 500, *effectiveOpenAIMaxTokens(lo.ToPtr(500), lo.ToPtr(200)))
	assert.Equal(t, 600, *effectiveOpenAIMaxTokens(lo.ToPtr(200), lo.ToPtr(600)))
	assert.Equal(t, 128, *effectiveOpenAIMaxTokens(lo.ToPtr(128), nil))
}

func TestStreamImplicitBlocksThinkingPingAndErrors(t *testing.T) {
	t.Parallel()

	// ClaudeStreamRenderer handles events arriving without explicit MessageStart / ContentBlockStart.
	clRenderer := NewClaudeStreamRenderer("claude-sonnet-4-6")
	b1, _, err := clRenderer.Render(canon.StreamEvent{
		Type:      canon.EventThinkingDelta,
		Index:     0,
		Thinking:  "deep thought",
		Signature: "sig_xyz",
	})
	require.NoError(t, err)
	assert.Contains(t, string(b1), "event: message_start")
	assert.Contains(t, string(b1), `"type":"thinking_delta"`)
	assert.Contains(t, string(b1), `"type":"signature_delta"`)

	b2, _, err := clRenderer.Render(canon.StreamEvent{
		Type:  canon.EventTextDelta,
		Index: 1,
		Text:  "answer",
	})
	require.NoError(t, err)
	assert.Contains(t, string(b2), `"type":"text_delta"`)

	b3, _, err := clRenderer.Render(canon.StreamEvent{
		Type:  canon.EventToolCallDelta,
		Index: 2,
		ToolCall: &canon.ToolCallDelta{
			Name:              "calc",
			ArgumentsFragment: `{"x":1}`,
		},
	})
	require.NoError(t, err)
	assert.Contains(t, string(b3), `"type":"input_json_delta"`)

	pingBytes, _, err := clRenderer.Render(canon.StreamEvent{Type: canon.EventPing})
	require.NoError(t, err)
	assert.Contains(t, string(pingBytes), "event: ping")

	stopBytes, term, err := clRenderer.Render(canon.StreamEvent{Type: canon.EventMessageStop})
	require.NoError(t, err)
	assert.True(t, term)
	assert.Contains(t, string(stopBytes), "event: content_block_stop")
	assert.Contains(t, string(stopBytes), "event: message_stop")

	// ClaudeStreamState handles thinking, signature, ping, and error events.
	clState := NewClaudeStreamState()
	assert.Nil(t, clState.FinalUsage())

	th := "reasoning"
	sig := "sig"
	evts, err := clState.EventToCanon(&dto.ClaudeStreamEvent{
		Type:         "content_block_start",
		Index:        lo.ToPtr(0),
		ContentBlock: &dto.ClaudeContentBlock{Type: "thinking", Thinking: &th},
	})
	require.NoError(t, err)
	require.Len(t, evts, 1)

	evts, err = clState.EventToCanon(&dto.ClaudeStreamEvent{
		Type:  "content_block_delta",
		Index: lo.ToPtr(0),
		Delta: &dto.ClaudeStreamDelta{Type: "thinking_delta", Thinking: &th},
	})
	require.NoError(t, err)
	assert.Equal(t, canon.EventThinkingDelta, evts[0].Type)

	evts, err = clState.EventToCanon(&dto.ClaudeStreamEvent{
		Type:  "content_block_delta",
		Index: lo.ToPtr(0),
		Delta: &dto.ClaudeStreamDelta{Type: "signature_delta", Signature: &sig},
	})
	require.NoError(t, err)
	assert.Equal(t, "sig", evts[0].Signature)

	evts, err = clState.EventToCanon(&dto.ClaudeStreamEvent{Type: "ping"})
	require.NoError(t, err)
	assert.Equal(t, canon.EventPing, evts[0].Type)

	evts, err = clState.EventToCanon(&dto.ClaudeStreamEvent{
		Type:  "error",
		Error: &dto.ClaudeErrorDetail{Message: "overloaded"},
	})
	require.NoError(t, err)
	assert.Equal(t, canon.EventError, evts[0].Type)

	// OpenAIStreamState handles reasoning_content, error chunk, and empty DoneToCanon.
	oaState := NewOpenAIStreamState()
	emptyDone := oaState.DoneToCanon()
	assert.Equal(t, canon.EventMessageStart, emptyDone[0].Type)
	assert.Equal(t, canon.EventMessageStop, emptyDone[len(emptyDone)-1].Type)

	oaState2 := NewOpenAIStreamState()
	rc := "thinking..."
	evts, err = oaState2.ChunkToCanon(&dto.ChatStreamChunk{
		Choices: []dto.OpenAIStreamChoice{{
			Delta: dto.OpenAIStreamDelta{ReasoningContent: &rc},
		}},
	})
	require.NoError(t, err)
	assert.Equal(t, canon.EventThinkingDelta, evts[len(evts)-1].Type)

	evts, err = oaState2.ChunkToCanon(&dto.ChatStreamChunk{
		Error: &dto.OpenAIErrorDetail{Message: "rate limit"},
	})
	require.NoError(t, err)
	assert.Equal(t, canon.EventError, evts[0].Type)

	// OpenAIStreamRenderer handles ToolCallDelta without prior ContentBlockStart.
	oaRenderer := NewOpenAIStreamRenderer("gpt-4o")
	tcChunk, _, err := oaRenderer.Render(canon.StreamEvent{
		Type:  canon.EventToolCallDelta,
		Index: 0,
		ToolCall: &canon.ToolCallDelta{
			ID:                "call_direct",
			Name:              "search",
			ArgumentsFragment: `{"q":"go"}`,
		},
	})
	require.NoError(t, err)
	assert.Contains(t, string(tcChunk), `"call_direct"`)

	// GeminiStreamState handles thought parts, error chunk, FinalUsage, and empty FinishToCanon.
	gemState := NewGeminiStreamState("gemini-2.5-pro")
	assert.Nil(t, gemState.FinalUsage())
	emptyGem := gemState.FinishToCanon()
	assert.Equal(t, canon.EventMessageStop, emptyGem[len(emptyGem)-1].Type)

	gemState2 := NewGeminiStreamState("gemini-2.5-pro")
	thoughtStr := "plan"
	evts, err = gemState2.ChunkToCanon(&dto.GeminiResponse{
		Candidates: []dto.GeminiCandidate{{
			Content: dto.GeminiContent{Parts: []dto.GeminiPart{{Text: &thoughtStr, Thought: true}}},
		}},
		UsageMetadata: &dto.GeminiUsageMetadata{PromptTokenCount: 4, CandidatesTokenCount: 2},
	})
	require.NoError(t, err)
	require.NotNil(t, gemState2.FinalUsage())
	assert.Equal(t, 4, gemState2.FinalUsage().InputTokens)
	assert.Equal(t, canon.EventThinkingDelta, evts[len(evts)-1].Type)

	evts, err = gemState2.ChunkToCanon(&dto.GeminiResponse{
		Error: &dto.GeminiErrorDetail{Code: 500, Message: "internal"},
	})
	require.NoError(t, err)
	assert.Equal(t, canon.EventError, evts[0].Type)
}

func TestEmbeddingValidationAndHelpers(t *testing.T) {
	t.Parallel()

	// Single string input round-trip
	req, err := ParseOpenAIEmbeddingRequest([]byte(`{"model":"text-embedding-3-small","input":"single"}`))
	require.NoError(t, err)
	cReq, err := OpenAIEmbeddingRequestToCanon(req)
	require.NoError(t, err)
	assert.Equal(t, []string{"single"}, cReq.Inputs)
	oaOut, err := CanonToOpenAIEmbeddingRequest(cReq)
	require.NoError(t, err)
	assert.JSONEq(t, `"single"`, string(oaOut.Input))

	// Decode []any in OpenAIEmbeddingResponseToCanon via JSON unmarshal
	var decoded dto.EmbeddingResponse
	require.NoError(t, json.Unmarshal([]byte(`{
		"object":"list",
		"model":"text-embedding-3-small",
		"data":[{"object":"embedding","index":0,"embedding":[0.1,0.2]}],
		"usage":{"prompt_tokens":3,"total_tokens":3}
	}`), &decoded))
	cEmb, err := OpenAIEmbeddingResponseToCanon(&decoded)
	require.NoError(t, err)
	assert.Equal(t, []float64{0.1, 0.2}, cEmb.Embeddings[0].Embedding)

	// Invalid embedding requests
	badInputs := []struct {
		raw     string
		wantErr error
	}{
		{`{`, ErrInvalidJSON},
		{`{"input":"hi"}`, ErrMissingModel},
		{`{"model":"m"}`, ErrMissingInput},
		{`{"model":"m","input":""}`, ErrMissingInput},
		{`{"model":"m","input":[]}`, ErrMissingInput},
		{`{"model":"m","input":[""]}`, ErrMissingInput},
		{`{"model":"m","input":123}`, ErrInvalidJSON},
		{`{"model":"m","input":"hi","encoding_format":"hex"}`, ErrInvalidEncodingFormat},
	}
	for _, bi := range badInputs {
		_, err := ParseOpenAIEmbeddingRequest([]byte(bi.raw))
		require.Error(t, err)
		assert.ErrorIs(t, err, bi.wantErr)
		assert.NotEmpty(t, err.Error())
	}

	// Image URI and JSON helper edge cases
	_, err = parseImageURI("data:image/png,notbase64")
	assert.Error(t, err)
	_, err = parseImageURI("data:nocomma")
	assert.Error(t, err)
	_, err = parseImageURI("data:image/png;base64,%%%")
	assert.Error(t, err)

	assert.Equal(t, "https://example.com/a.png", formatImageDataURI(&canon.ImageSource{URL: "https://example.com/a.png"}))
	assert.Equal(t, "", formatImageDataURI(nil))
	assert.Equal(t, `{"value":"\"raw\""}`, string(ensureJSONObject(json.RawMessage(`"raw"`))))

	ce := &ClientError{Sentinel: ErrMissingModel}
	assert.Equal(t, ErrMissingModel.Error(), ce.Error())
}

func TestEdgeAndErrorGuards(t *testing.T) {
	t.Parallel()

	// Nil-input guards across all converters
	err := ValidateOpenAIChatRequest(nil)
	assert.Error(t, err)
	err = ValidateClaudeRequest(nil)
	assert.Error(t, err)
	_, err = CanonToOpenAIChatRequest(nil)
	assert.Error(t, err)
	_, err = CanonToClaudeRequest(nil, 0)
	assert.Error(t, err)
	_, err = CanonToGeminiRequest(nil)
	assert.Error(t, err)
	_, err = GeminiRequestToCanon(nil, "m")
	assert.Error(t, err)
	_, err = OpenAIChatResponseToCanon(nil)
	assert.Error(t, err)
	_, err = ClaudeResponseToCanon(nil)
	assert.Error(t, err)
	_, err = GeminiResponseToCanon(nil, "m")
	assert.Error(t, err)
	_, err = CanonToOpenAIChatResponse(nil, "m")
	assert.Error(t, err)
	_, err = CanonToClaudeResponse(nil, "m")
	assert.Error(t, err)
	_, err = CanonToGeminiResponse(nil)
	assert.Error(t, err)
	_, err = OpenAIEmbeddingRequestToCanon(nil)
	assert.Error(t, err)
	_, err = OpenAIEmbeddingResponseToCanon(nil)
	assert.Error(t, err)
	_, err = CanonToOpenAIEmbeddingRequest(nil)
	assert.Error(t, err)
	_, err = CanonToOpenAIEmbeddingResponse(nil, "m", "float")
	assert.Error(t, err)
	_, err = CanonToGeminiEmbeddingRequest(nil, "m")
	assert.Error(t, err)
	_, err = GeminiEmbeddingResponseToCanon(nil, "m")
	assert.Error(t, err)

	// CanonToOpenAIChatRequest with RoleTool, Stop, ResponseFormat, empty user message, empty assistant message
	oaReq, err := CanonToOpenAIChatRequest(&canon.ChatRequest{
		Model:          "gpt-4o",
		Stop:           []string{"END"},
		ResponseFormat: &canon.ResponseFormat{Type: "json_object"},
		Messages: []canon.Message{
			{Role: canon.RoleUser},
			{Role: canon.RoleAssistant},
			{
				Role: canon.RoleTool,
				Content: []canon.ContentBlock{{
					Type: canon.BlockToolResult,
					ToolResult: &canon.ToolResult{
						ToolUseID: "call_1",
						Content:   []canon.ContentBlock{canon.TextBlock("done")},
					},
				}},
			},
		},
	})
	require.NoError(t, err)
	assert.Equal(t, dto.OpenAIStop{"END"}, oaReq.Stop)
	assert.Equal(t, "json_object", oaReq.ResponseFormat.Type)
	require.Len(t, oaReq.Messages, 3)

	// logprobs: false is allowed; logprobs: 2 (non-bool) is rejected.
	_, err = ParseOpenAIChatRequest([]byte(`{"model":"gpt-4o","logprobs":false,"messages":[{"role":"user","content":"hi"}]}`))
	assert.NoError(t, err)
	_, err = ParseOpenAIChatRequest([]byte(`{"model":"gpt-4o","logprobs":2,"messages":[{"role":"user","content":"hi"}]}`))
	assert.ErrorIs(t, err, ErrUnsupportedParameter)
	_, err = ParseOpenAIChatRequest([]byte(`{"model":"gpt-4o","stream_options":123,"messages":[{"role":"user","content":"hi"}]}`))
	assert.ErrorIs(t, err, ErrInvalidJSON)

	// ParseClaudeRequest additional branches
	_, err = ParseClaudeRequest([]byte(`{`))
	assert.ErrorIs(t, err, ErrInvalidJSON)
	_, err = ParseClaudeRequest([]byte(`{"max_tokens":10,"messages":[{"role":"user","content":"hi"}]}`))
	assert.ErrorIs(t, err, ErrMissingModel)
	_, err = ParseClaudeRequest([]byte(`{"model":"m","max_tokens":10,"temperature":-1,"messages":[{"role":"user","content":"hi"}]}`))
	assert.ErrorIs(t, err, ErrInvalidTemperature)
	_, err = ParseClaudeRequest([]byte(`{"model":"m","max_tokens":10,"top_p":2,"messages":[{"role":"user","content":"hi"}]}`))
	assert.ErrorIs(t, err, ErrInvalidTopP)

	// CanPassthroughClaude false on nil and on consecutive same-role messages
	assert.False(t, CanPassthroughClaude(nil))
	clSameRole, err := ParseClaudeRequest([]byte(`{"model":"m","max_tokens":10,"messages":[{"role":"user","content":"a"},{"role":"user","content":"b"}]}`))
	require.NoError(t, err)
	assert.False(t, CanPassthroughClaude(clSameRole))

	// Invalid content blocks in OpenAI & Claude
	_, err = parseOpenAIContent(json.RawMessage(`123`))
	assert.Error(t, err)
	_, err = parseOpenAIContent(json.RawMessage(`[{"type":"audio"}]`))
	assert.ErrorIs(t, err, ErrUnsupportedParameter)
	_, err = parseOpenAIContent(json.RawMessage(`[{"type":"image_url","image_url":{}}]`))
	assert.Error(t, err)

	_, err = parseClaudeContent(json.RawMessage(`123`))
	assert.Error(t, err)
	_, err = claudeBlockToCanon(dto.ClaudeContentBlock{Type: "image"})
	assert.Error(t, err)
	_, err = claudeBlockToCanon(dto.ClaudeContentBlock{Type: "image", Source: &dto.ClaudeImageSource{Type: "file"}})
	assert.ErrorIs(t, err, ErrUnsupportedParameter)
	_, err = claudeBlockToCanon(dto.ClaudeContentBlock{Type: "unknown_block"})
	assert.ErrorIs(t, err, ErrUnsupportedParameter)

	// GeminiResponse with Error and empty Candidates; OpenAIChatResponse with empty Choices
	_, err = GeminiResponseToCanon(&dto.GeminiResponse{Error: &dto.GeminiErrorDetail{Code: 400, Message: "bad"}}, "m")
	assert.Error(t, err)
	emptyGemResp, err := GeminiResponseToCanon(&dto.GeminiResponse{}, "fallback-m")
	require.NoError(t, err)
	assert.Equal(t, "fallback-m", emptyGemResp.Model)

	emptyOAResp, err := OpenAIChatResponseToCanon(&dto.ChatResponse{ID: "x", Model: "m"})
	require.NoError(t, err)
	assert.Empty(t, emptyOAResp.Content)

	// OpenAIEmbeddingResponseToCanon with []float64 and invalid []any
	embOK, err := OpenAIEmbeddingResponseToCanon(&dto.EmbeddingResponse{
		Model: "m",
		Data:  []dto.EmbeddingData{{Index: 0, Embedding: []float64{1.5, 2.5}}},
	})
	require.NoError(t, err)
	assert.Equal(t, []float64{1.5, 2.5}, embOK.Embeddings[0].Embedding)

	_, err = OpenAIEmbeddingResponseToCanon(&dto.EmbeddingResponse{
		Model: "m",
		Data:  []dto.EmbeddingData{{Index: 0, Embedding: []any{"bad"}}},
	})
	assert.Error(t, err)

	// CanonToOpenAIEmbeddingResponse with pre-existing Base64 and empty Embedding
	b64Resp, err := CanonToOpenAIEmbeddingResponse(&canon.EmbeddingResponse{
		Embeddings: []canon.EmbeddingVector{{Index: 0, Base64: "AAAA"}},
	}, "", "base64")
	require.NoError(t, err)
	assert.Equal(t, "AAAA", b64Resp.Data[0].Embedding)

	emptyVecResp, err := CanonToOpenAIEmbeddingResponse(&canon.EmbeddingResponse{
		Embeddings: []canon.EmbeddingVector{{Index: 0}},
	}, "m", "float")
	require.NoError(t, err)
	assert.Equal(t, []float64{}, emptyVecResp.Data[0].Embedding)

	// ClaudeStreamRenderer explicit BlockThinking + BlockText start, duplicate MessageStart, MessageDelta
	cr := NewClaudeStreamRenderer("m")
	_, _, err = cr.Render(canon.StreamEvent{Type: canon.EventMessageStart, MessageID: "msg_1", Usage: &canon.Usage{InputTokens: 5}})
	require.NoError(t, err)
	dup, _, err := cr.Render(canon.StreamEvent{Type: canon.EventMessageStart, MessageID: "msg_2"})
	require.NoError(t, err)
	assert.Nil(t, dup)
	_, _, err = cr.Render(canon.StreamEvent{Type: canon.EventContentBlockStart, Index: 0, BlockType: canon.BlockThinking})
	require.NoError(t, err)
	_, _, err = cr.Render(canon.StreamEvent{Type: canon.EventContentBlockStop, Index: 0})
	require.NoError(t, err)
	_, _, err = cr.Render(canon.StreamEvent{Type: canon.EventContentBlockStop, Index: 99})
	require.NoError(t, err)
	md, _, err := cr.Render(canon.StreamEvent{Type: canon.EventMessageDelta, StopReason: canon.StopReasonStop, Usage: &canon.Usage{OutputTokens: 3}})
	require.NoError(t, err)
	assert.Contains(t, string(md), `"output_tokens":3`)

	// OpenAIStreamRenderer empty text delta, duplicate slot lookup, nil error
	oar := NewOpenAIStreamRenderer("")
	_, _, err = oar.Render(canon.StreamEvent{Type: canon.EventMessageStart, Model: "gpt-4o", Usage: &canon.Usage{InputTokens: 2, OutputTokens: 1}})
	require.NoError(t, err)
	emptyChunk, _, err := oar.Render(canon.StreamEvent{Type: canon.EventTextDelta, Text: ""})
	require.NoError(t, err)
	assert.Nil(t, emptyChunk)
	_, _, err = oar.Render(canon.StreamEvent{Type: canon.EventContentBlockStart, Index: 1, BlockType: canon.BlockToolUse, ToolCall: &canon.ToolCallDelta{Name: "fn"}})
	require.NoError(t, err)
	_, _, err = oar.Render(canon.StreamEvent{Type: canon.EventToolCallDelta, Index: 1, ToolCall: &canon.ToolCallDelta{ArgumentsFragment: "{}"}})
	require.NoError(t, err)
	_, _, err = oar.Render(canon.StreamEvent{Type: canon.EventError})
	assert.Error(t, err)

	// Empty media_type fallback, empty ToolUse ID fallback, empty Claude content blocks
	clEmpty, err := CanonToClaudeRequest(&canon.ChatRequest{
		Model: "m",
		Messages: []canon.Message{
			{
				Role: canon.RoleUser,
				Content: []canon.ContentBlock{
					{Type: canon.BlockImage, Image: &canon.ImageSource{Data: []byte("hi")}},
				},
			},
			{
				Role: canon.RoleAssistant,
				Content: []canon.ContentBlock{
					{Type: canon.BlockToolUse, ToolUse: &canon.ToolUse{Name: "fn"}},
				},
			},
			{Role: canon.RoleUser},
		},
	}, 0)
	require.NoError(t, err)
	assert.Len(t, clEmpty.Messages, 3)

	clEmptyResp, err := CanonToClaudeResponse(&canon.ChatResponse{}, "m")
	require.NoError(t, err)
	assert.Empty(t, clEmptyResp.Content)

	gemEmpty, err := CanonToGeminiRequest(&canon.ChatRequest{
		Model: "m",
		Messages: []canon.Message{
			{
				Role: canon.RoleUser,
				Content: []canon.ContentBlock{
					{Type: canon.BlockImage, Image: &canon.ImageSource{Data: []byte("hi")}},
				},
			},
			{Role: canon.RoleAssistant},
		},
	})
	require.NoError(t, err)
	backGemImg, err := GeminiRequestToCanon(gemEmpty, "m")
	require.NoError(t, err)
	assert.Equal(t, []byte("hi"), backGemImg.Messages[0].Content[0].Image.Data)

	_, err = GeminiRequestToCanon(&dto.GeminiRequest{
		Contents: []dto.GeminiContent{{
			Role:  "user",
			Parts: []dto.GeminiPart{{InlineData: &dto.GeminiInlineData{MimeType: "image/png", Data: "%%%"}}},
		}},
	}, "m")
	assert.Error(t, err)

	// ClaudeStreamRenderer explicit BlockText start + MessageDelta without prior start
	cr2 := NewClaudeStreamRenderer("m")
	_, _, err = cr2.Render(canon.StreamEvent{Type: canon.EventMessageDelta, StopReason: canon.StopReasonStop})
	require.NoError(t, err)
	cr3 := NewClaudeStreamRenderer("m")
	_, _, err = cr3.Render(canon.StreamEvent{Type: canon.EventContentBlockStart, Index: 0, BlockType: canon.BlockText})
	require.NoError(t, err)
	_, _, err = cr3.Render(canon.StreamEvent{Type: canon.EventTextDelta, Index: 0, Text: "ok"})
	require.NoError(t, err)
	_, _, err = cr3.Render(canon.StreamEvent{Type: canon.EventContentBlockStop, Index: 0})
	require.NoError(t, err)

	// Embedding size limits and fixed-array fallback
	many := make([]string, MaxEmbeddingInputs+1)
	for i := range many {
		many[i] = "a"
	}
	manyRaw, _ := json.Marshal(many)
	_, err = parseEmbeddingInputs(manyRaw)
	assert.ErrorIs(t, err, ErrTooManyInputs)

	hugeStr, _ := json.Marshal(strings.Repeat("x", MaxEmbeddingItemBytes+1))
	_, err = parseEmbeddingInputs(hugeStr)
	assert.ErrorIs(t, err, ErrInputTooLarge)

	arrEmb, err := OpenAIEmbeddingResponseToCanon(&dto.EmbeddingResponse{
		Model: "m",
		Data:  []dto.EmbeddingData{{Index: 0, Embedding: [2]float64{3.0, 4.0}}},
	})
	require.NoError(t, err)
	assert.Equal(t, []float64{3.0, 4.0}, arrEmb.Embeddings[0].Embedding)
}
