package convert

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fishpond-studio/Weirgate/protocol/canon"
	"github.com/fishpond-studio/Weirgate/protocol/dto"
)

func TestParseOpenAIResponsesRequest_StringInput(t *testing.T) {
	t.Parallel()

	// stream_options only controls OpenAI's obfuscation padding, so a stock SDK
	// request carrying it must not be rejected.
	raw := []byte(`{"model":"gpt-4o","input":"hello","instructions":"be brief","max_output_tokens":64,"stream_options":{"include_obfuscation":false}}`)
	req, err := ParseOpenAIResponsesRequest(raw)
	require.NoError(t, err)

	got, err := OpenAIResponsesRequestToCanon(req)
	require.NoError(t, err)
	assert.Equal(t, "gpt-4o", got.Model)
	assert.False(t, got.Stream)
	require.Len(t, got.System, 1)
	assert.Equal(t, "be brief", got.System[0].Text)
	require.Len(t, got.Messages, 1)
	assert.Equal(t, canon.RoleUser, got.Messages[0].Role)
	require.Len(t, got.Messages[0].Content, 1)
	assert.Equal(t, "hello", got.Messages[0].Content[0].Text)
	require.NotNil(t, got.MaxTokens)
	assert.Equal(t, 64, *got.MaxTokens)
}

func TestOpenAIResponsesRequestToCanon_ToolRoundTrip(t *testing.T) {
	t.Parallel()

	raw := []byte(`{
		"model": "gpt-4o",
		"input": [
			{"role":"user","content":[{"type":"input_text","text":"weather in SF?"}]},
			{"type":"function_call","call_id":"call_1","name":"get_weather","arguments":"{\"city\":\"SF\"}"},
			{"type":"function_call_output","call_id":"call_1","output":"sunny"}
		],
		"tools": [{"type":"function","name":"get_weather","description":"look up weather","parameters":{"type":"object","properties":{"city":{"type":"string"}}}}],
		"tool_choice": {"type":"function","name":"get_weather"}
	}`)
	req, err := ParseOpenAIResponsesRequest(raw)
	require.NoError(t, err)

	got, err := OpenAIResponsesRequestToCanon(req)
	require.NoError(t, err)

	require.Len(t, got.Tools, 1)
	assert.Equal(t, "get_weather", got.Tools[0].Name)
	assert.Equal(t, "look up weather", got.Tools[0].Description)
	assert.JSONEq(t, `{"type":"object","properties":{"city":{"type":"string"}}}`, string(got.Tools[0].InputSchema))

	require.NotNil(t, got.ToolChoice)
	assert.Equal(t, canon.ToolChoiceSpecific, got.ToolChoice.Mode)
	assert.Equal(t, "get_weather", got.ToolChoice.Name)

	require.Len(t, got.Messages, 3)
	assert.Equal(t, canon.RoleUser, got.Messages[0].Role)

	// function_call attaches to an assistant turn, mirroring chat completions.
	assert.Equal(t, canon.RoleAssistant, got.Messages[1].Role)
	require.Len(t, got.Messages[1].Content, 1)
	toolUse := got.Messages[1].Content[0].ToolUse
	require.NotNil(t, toolUse)
	assert.Equal(t, "call_1", toolUse.ID)
	assert.Equal(t, "get_weather", toolUse.Name)
	assert.JSONEq(t, `{"city":"SF"}`, string(toolUse.Input))

	assert.Equal(t, canon.RoleTool, got.Messages[2].Role)
	toolResult := got.Messages[2].Content[0].ToolResult
	require.NotNil(t, toolResult)
	assert.Equal(t, "call_1", toolResult.ToolUseID)
	require.Len(t, toolResult.Content, 1)
	assert.Equal(t, "sunny", toolResult.Content[0].Text)
}

func TestOpenAIResponsesRequestToCanon_JSONSchemaFormat(t *testing.T) {
	t.Parallel()

	raw := []byte(`{
		"model": "gpt-4o",
		"input": "list two colors",
		"text": {"format": {"type":"json_schema","name":"colors","strict":true,"schema":{"type":"object","properties":{"items":{"type":"array"}},"required":["items"]}}}
	}`)
	req, err := ParseOpenAIResponsesRequest(raw)
	require.NoError(t, err)

	got, err := OpenAIResponsesRequestToCanon(req)
	require.NoError(t, err)
	require.NotNil(t, got.ResponseFormat)
	assert.Equal(t, "json_schema", got.ResponseFormat.Type)

	// The schema must be rewrapped into the chat-completions json_schema object
	// so every upstream converter keeps working unchanged.
	var wrapped struct {
		Name   string          `json:"name"`
		Schema json.RawMessage `json:"schema"`
		Strict bool            `json:"strict"`
	}
	require.NoError(t, json.Unmarshal(got.ResponseFormat.JSONSchema, &wrapped))
	assert.Equal(t, "colors", wrapped.Name)
	assert.True(t, wrapped.Strict)
	assert.JSONEq(t, `{"type":"object","properties":{"items":{"type":"array"}},"required":["items"]}`, string(wrapped.Schema))

	// Rendering back to an OpenAI chat request must produce a valid response_format.
	chat, err := CanonToOpenAIChatRequest(got)
	require.NoError(t, err)
	require.NotNil(t, chat.ResponseFormat)
	assert.Equal(t, "json_schema", chat.ResponseFormat.Type)
}

func TestOpenAIResponsesRequestToCanon_ImageInput(t *testing.T) {
	t.Parallel()

	raw := []byte(`{"model":"gpt-4o","input":[{"role":"user","content":[
		{"type":"input_text","text":"what is this?"},
		{"type":"input_image","image_url":"https://example.com/a.png"}
	]}]}`)
	req, err := ParseOpenAIResponsesRequest(raw)
	require.NoError(t, err)

	got, err := OpenAIResponsesRequestToCanon(req)
	require.NoError(t, err)
	require.Len(t, got.Messages, 1)
	require.Len(t, got.Messages[0].Content, 2)
	assert.Equal(t, canon.BlockText, got.Messages[0].Content[0].Type)
	require.Equal(t, canon.BlockImage, got.Messages[0].Content[1].Type)
	assert.Equal(t, "https://example.com/a.png", got.Messages[0].Content[1].Image.URL)
}

func TestValidateOpenAIResponsesRequest_Rejections(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		body string
		want string
	}{
		{"missing model", `{"input":"hi"}`, "model is required"},
		{"empty input", `{"model":"gpt-4o"}`, "input must not be empty"},
		{
			"previous_response_id",
			`{"model":"gpt-4o","input":"hi","previous_response_id":"resp_1"}`,
			"previous_response_id is not supported",
		},
		{"background", `{"model":"gpt-4o","input":"hi","background":true}`, "background is not supported"},
		{"prompt ref", `{"model":"gpt-4o","input":"hi","prompt":{"id":"pmpt_1"}}`, "prompt is not supported"},
		{"max_tool_calls", `{"model":"gpt-4o","input":"hi","max_tool_calls":4}`, "max_tool_calls is not supported"},
		{
			"hosted tool",
			`{"model":"gpt-4o","input":"hi","tools":[{"type":"web_search"}]}`,
			"hosted tool and cannot be relayed",
		},
		{
			"custom tool",
			`{"model":"gpt-4o","input":"hi","tools":[{"type":"custom","name":"x"}]}`,
			`tools[0].type "custom" is not supported`,
		},
		{
			"function tool without name",
			`{"model":"gpt-4o","input":"hi","tools":[{"type":"function"}]}`,
			"tools[0].name is required",
		},
		{
			"item_reference input",
			`{"model":"gpt-4o","input":[{"type":"item_reference","id":"msg_1"}]}`,
			"item_reference is not supported",
		},
		{
			"input_file part",
			`{"model":"gpt-4o","input":[{"role":"user","content":[{"type":"input_file","file_id":"f_1"}]}]}`,
			"input_file is not supported",
		},
		{
			"allowed_tools choice",
			`{"model":"gpt-4o","input":"hi","tool_choice":{"type":"allowed_tools","tools":[]}}`,
			"allowed_tools is not supported",
		},
		{"bad temperature", `{"model":"gpt-4o","input":"hi","temperature":3}`, "temperature must be between 0 and 2"},
		{"bad top_p", `{"model":"gpt-4o","input":"hi","top_p":0}`, "top_p must be in (0, 1]"},
		{"bad max_output_tokens", `{"model":"gpt-4o","input":"hi","max_output_tokens":0}`, "max_output_tokens must be at least 1"},
		{"bad truncation", `{"model":"gpt-4o","input":"hi","truncation":"sometimes"}`, `unsupported truncation "sometimes"`},
		{"bad text format", `{"model":"gpt-4o","input":"hi","text":{"format":{"type":"xml"}}}`, `unsupported text.format.type "xml"`},
		{
			"json_schema without name",
			`{"model":"gpt-4o","input":"hi","text":{"format":{"type":"json_schema","schema":{"type":"object"}}}}`,
			"text.format.name is required for json_schema",
		},
		{
			"json_schema without schema",
			`{"model":"gpt-4o","input":"hi","text":{"format":{"type":"json_schema","name":"colors"}}}`,
			"text.format.schema is required for json_schema",
		},
		{"bad role", `{"model":"gpt-4o","input":[{"role":"banana","content":"hi"}]}`, `unsupported role "banana"`},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			// Request-level rejections surface from Parse; input-level ones from
			// the canonical conversion, which is exactly the order relay uses.
			req, err := ParseOpenAIResponsesRequest([]byte(tc.body))
			if err == nil {
				_, err = OpenAIResponsesRequestToCanon(req)
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want)
			assert.True(t, IsClientError(err), "must surface as a 400 client error")
		})
	}
}

func TestOpenAIResponsesRequestToCanon_MalformedInput(t *testing.T) {
	t.Parallel()

	_, err := ParseOpenAIResponsesRequest([]byte(`{"model":"gpt-4o","input":`))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "malformed JSON")
}

func TestCanonToOpenAIResponsesResponse_Text(t *testing.T) {
	t.Parallel()

	resp := &canon.ChatResponse{
		ID:    "resp_abc",
		Model: "gpt-4o-2024-08-06",
		Content: []canon.ContentBlock{
			canon.TextBlock("Hello"),
			canon.TextBlock(" world"),
		},
		StopReason: canon.StopReasonStop,
		Usage: canon.Usage{
			InputTokens:          11,
			OutputTokens:         3,
			CacheReadInputTokens: 4,
		},
	}
	got, err := CanonToOpenAIResponsesResponse(resp, "gpt-4o", nil)
	require.NoError(t, err)

	assert.Equal(t, "resp_abc", got.ID)
	assert.Equal(t, "response", got.Object)
	assert.Equal(t, "completed", got.Status)
	assert.Equal(t, "gpt-4o", got.Model)
	assert.Nil(t, got.IncompleteDetails)
	assert.Greater(t, got.CreatedAt, int64(0))

	require.Len(t, got.Output, 1)
	item := got.Output[0]
	assert.Equal(t, "message", item.Type)
	assert.Equal(t, "assistant", item.Role)
	assert.Equal(t, "completed", item.Status)
	require.Len(t, item.Content, 1)
	assert.Equal(t, "output_text", item.Content[0].Type)
	assert.Equal(t, "Hello world", item.Content[0].Text)
	assert.NotNil(t, item.Content[0].Annotations)

	require.NotNil(t, got.Usage)
	assert.Equal(t, 11, got.Usage.InputTokens)
	assert.Equal(t, 3, got.Usage.OutputTokens)
	assert.Equal(t, 14, got.Usage.TotalTokens)
	assert.Equal(t, 4, got.Usage.InputTokensDetails.CachedTokens)
}

func TestCanonToOpenAIResponsesResponse_ReplacesForeignID(t *testing.T) {
	t.Parallel()

	// Chat Completions upstreams return `chatcmpl-*` ids; relaying them on the
	// Responses endpoint would expose an id from another object namespace.
	got, err := CanonToOpenAIResponsesResponse(&canon.ChatResponse{
		ID:         "chatcmpl-1",
		Model:      "m",
		Content:    []canon.ContentBlock{canon.TextBlock("ok")},
		StopReason: canon.StopReasonStop,
	}, "m", nil)
	require.NoError(t, err)
	assert.True(t, strings.HasPrefix(got.ID, "resp_"))
	assert.NotEqual(t, "chatcmpl-1", got.ID)
}

func TestOpenAIResponsesStreamRenderer_AdoptsResponsesID(t *testing.T) {
	t.Parallel()

	// A Responses-speaking upstream's id is kept, unlike a chatcmpl-* one.
	payload, _, terminal := renderResponsesStream(t, []canon.StreamEvent{
		{Type: canon.EventMessageStart, MessageID: "resp_upstream"},
		{Type: canon.EventMessageDelta, StopReason: canon.StopReasonStop},
		{Type: canon.EventMessageStop},
	})
	assert.True(t, terminal)
	assert.Equal(t, "resp_upstream", terminalResponse(t, payload).ID)
}

func TestCanonToOpenAIResponsesResponse_ToolCallAndReasoning(t *testing.T) {
	t.Parallel()

	resp := &canon.ChatResponse{
		Model: "upstream-model",
		Content: []canon.ContentBlock{
			{Type: canon.BlockThinking, Thinking: &canon.Thinking{Text: "thinking hard"}},
			{Type: canon.BlockToolUse, ToolUse: &canon.ToolUse{
				ID:    "call_9",
				Name:  "get_weather",
				Input: json.RawMessage(`{"city":"SF"}`),
			}},
		},
		StopReason: canon.StopReasonToolUse,
		Usage:      canon.Usage{InputTokens: 5, OutputTokens: 7},
	}
	got, err := CanonToOpenAIResponsesResponse(resp, "", nil)
	require.NoError(t, err)
	assert.True(t, strings.HasPrefix(got.ID, "resp_"), "a missing upstream id must be synthesized")
	assert.Equal(t, "upstream-model", got.Model)
	assert.Equal(t, "completed", got.Status)

	require.Len(t, got.Output, 2)
	assert.Equal(t, "reasoning", got.Output[0].Type)
	require.Len(t, got.Output[0].Summary, 1)
	assert.Equal(t, "summary_text", got.Output[0].Summary[0].Type)
	assert.Equal(t, "thinking hard", got.Output[0].Summary[0].Text)

	call := got.Output[1]
	assert.Equal(t, "function_call", call.Type)
	assert.Equal(t, "call_9", call.CallID)
	assert.Equal(t, "get_weather", call.Name)
	assert.JSONEq(t, `{"city":"SF"}`, call.Arguments)
}

func TestCanonToOpenAIResponsesResponse_Incomplete(t *testing.T) {
	t.Parallel()

	resp := &canon.ChatResponse{
		Model:      "m",
		Content:    []canon.ContentBlock{canon.TextBlock("partial")},
		StopReason: canon.StopReasonLength,
	}
	got, err := CanonToOpenAIResponsesResponse(resp, "m", nil)
	require.NoError(t, err)
	assert.Equal(t, "incomplete", got.Status)
	require.NotNil(t, got.IncompleteDetails)
	assert.Equal(t, "max_output_tokens", got.IncompleteDetails.Reason)
}

func TestCanonToOpenAIResponsesResponse_EchoesRequest(t *testing.T) {
	t.Parallel()

	req, err := ParseOpenAIResponsesRequest([]byte(`{
		"model":"gpt-4o","input":"hi","instructions":"be brief","max_output_tokens":32,
		"temperature":0.5,"truncation":"auto","metadata":{"tag":"x"},
		"tools":[{"type":"function","name":"f"}],"parallel_tool_calls":false
	}`))
	require.NoError(t, err)

	got, err := CanonToOpenAIResponsesResponse(&canon.ChatResponse{
		Model:      "m",
		Content:    []canon.ContentBlock{canon.TextBlock("ok")},
		StopReason: canon.StopReasonStop,
	}, "gpt-4o", req)
	require.NoError(t, err)

	require.NotNil(t, got.Instructions)
	assert.Equal(t, "be brief", *got.Instructions)
	require.NotNil(t, got.MaxOutputTokens)
	assert.Equal(t, 32, *got.MaxOutputTokens)
	require.NotNil(t, got.Temperature)
	assert.InDelta(t, 0.5, *got.Temperature, 1e-9)
	assert.Equal(t, "auto", got.Truncation)
	assert.Equal(t, map[string]string{"tag": "x"}, got.Metadata)
	assert.False(t, got.ParallelToolCalls)
	require.Len(t, got.Tools, 1)
	assert.Equal(t, "f", got.Tools[0].Name)
}

// sseEventNames extracts the `event:` names from a concatenated SSE payload.
func sseEventNames(payload []byte) []string {
	var names []string
	for _, line := range strings.Split(string(payload), "\n") {
		if strings.HasPrefix(line, "event: ") {
			names = append(names, strings.TrimPrefix(line, "event: "))
		}
	}
	return names
}

// terminalResponse extracts the response object from the final SSE frame.
func terminalResponse(t *testing.T, payload []byte) dto.ResponsesResponse {
	t.Helper()
	idx := strings.LastIndex(string(payload), "data: ")
	require.GreaterOrEqual(t, idx, 0)
	data := string(payload)[idx+len("data: "):]
	if end := strings.Index(data, "\n\n"); end >= 0 {
		data = data[:end]
	}
	var env struct {
		Response dto.ResponsesResponse `json:"response"`
	}
	require.NoError(t, json.Unmarshal([]byte(strings.TrimSpace(data)), &env))
	return env.Response
}

func renderResponsesStream(t *testing.T, events []canon.StreamEvent) ([]byte, []string, bool) {
	t.Helper()
	r := NewOpenAIResponsesStreamRenderer("gpt-4o", nil)
	var all []byte
	terminal := false
	for _, evt := range events {
		payload, done, err := r.Render(evt)
		require.NoError(t, err)
		all = append(all, payload...)
		if done {
			terminal = true
		}
	}
	return all, sseEventNames(all), terminal
}

func TestOpenAIResponsesStreamRenderer_Text(t *testing.T) {
	t.Parallel()

	payload, names, terminal := renderResponsesStream(t, []canon.StreamEvent{
		{Type: canon.EventMessageStart, MessageID: "msg_upstream", Model: "m", Usage: &canon.Usage{InputTokens: 5, CacheReadInputTokens: 2}},
		{Type: canon.EventContentBlockStart, Index: 0, BlockType: canon.BlockText},
		{Type: canon.EventTextDelta, Index: 0, Text: "Hel"},
		{Type: canon.EventTextDelta, Index: 0, Text: "lo"},
		{Type: canon.EventContentBlockStop, Index: 0},
		{Type: canon.EventMessageDelta, StopReason: canon.StopReasonStop, Usage: &canon.Usage{OutputTokens: 2}},
		{Type: canon.EventMessageStop},
	})

	assert.True(t, terminal, "the stream must report a terminal frame")
	assert.Equal(t, []string{
		dto.ResponsesEventCreated,
		dto.ResponsesEventInProgress,
		dto.ResponsesEventOutputItemAdded,
		dto.ResponsesEventContentPartAdded,
		dto.ResponsesEventOutputTextDelta,
		dto.ResponsesEventOutputTextDelta,
		dto.ResponsesEventOutputTextDone,
		dto.ResponsesEventContentPartDone,
		dto.ResponsesEventOutputItemDone,
		dto.ResponsesEventCompleted,
	}, names)

	// Every frame must carry a monotonically increasing sequence_number and a
	// data payload whose `type` matches the event name.
	var lastSeq = -1
	for _, chunk := range strings.Split(strings.TrimSpace(string(payload)), "\n\n") {
		lines := strings.Split(chunk, "\n")
		require.GreaterOrEqual(t, len(lines), 2)
		eventName := strings.TrimPrefix(lines[0], "event: ")
		data := strings.TrimPrefix(lines[1], "data: ")
		var env struct {
			Type           string `json:"type"`
			SequenceNumber int    `json:"sequence_number"`
		}
		require.NoError(t, json.Unmarshal([]byte(data), &env))
		assert.Equal(t, eventName, env.Type, "event name and payload type must agree")
		assert.Greater(t, env.SequenceNumber, lastSeq)
		lastSeq = env.SequenceNumber
	}

	// The terminal frame carries the assembled response object.
	done := terminalResponse(t, payload)
	assert.Equal(t, "completed", done.Status)
	assert.Equal(t, "response", done.Object)
	assert.Equal(t, "gpt-4o", done.Model)
	require.Len(t, done.Output, 1)
	assert.Equal(t, "message", done.Output[0].Type)
	require.Len(t, done.Output[0].Content, 1)
	assert.Equal(t, "Hello", done.Output[0].Content[0].Text)
	require.NotNil(t, done.Usage)
	assert.Equal(t, 5, done.Usage.InputTokens)
	assert.Equal(t, 2, done.Usage.InputTokensDetails.CachedTokens)
	assert.Equal(t, 2, done.Usage.OutputTokens)
	assert.Equal(t, 7, done.Usage.TotalTokens)
}

func TestOpenAIResponsesStreamRenderer_ToolCall(t *testing.T) {
	t.Parallel()

	payload, names, terminal := renderResponsesStream(t, []canon.StreamEvent{
		{Type: canon.EventMessageStart, Usage: &canon.Usage{InputTokens: 3}},
		{Type: canon.EventContentBlockStart, Index: 0, BlockType: canon.BlockToolUse,
			ToolCall: &canon.ToolCallDelta{ID: "call_1", Name: "get_weather"}},
		{Type: canon.EventToolCallDelta, Index: 0, ToolCall: &canon.ToolCallDelta{ArgumentsFragment: `{"ci`}},
		{Type: canon.EventToolCallDelta, Index: 0, ToolCall: &canon.ToolCallDelta{ArgumentsFragment: `ty":"SF"}`}},
		{Type: canon.EventContentBlockStop, Index: 0},
		{Type: canon.EventMessageDelta, StopReason: canon.StopReasonToolUse},
		{Type: canon.EventMessageStop},
	})

	assert.True(t, terminal)
	assert.Equal(t, []string{
		dto.ResponsesEventCreated,
		dto.ResponsesEventInProgress,
		dto.ResponsesEventOutputItemAdded,
		dto.ResponsesEventFunctionCallArgsDelta,
		dto.ResponsesEventFunctionCallArgsDelta,
		dto.ResponsesEventFunctionCallArgsDone,
		dto.ResponsesEventOutputItemDone,
		dto.ResponsesEventCompleted,
	}, names)

	final := terminalResponse(t, payload)
	require.Len(t, final.Output, 1)
	call := final.Output[0]
	assert.Equal(t, "function_call", call.Type)
	assert.Equal(t, "completed", call.Status)
	assert.Equal(t, "call_1", call.CallID)
	assert.Equal(t, "get_weather", call.Name)
	assert.JSONEq(t, `{"city":"SF"}`, call.Arguments)
}

func TestOpenAIResponsesStreamRenderer_ReasoningThenText(t *testing.T) {
	t.Parallel()

	_, names, terminal := renderResponsesStream(t, []canon.StreamEvent{
		{Type: canon.EventMessageStart},
		{Type: canon.EventContentBlockStart, Index: 0, BlockType: canon.BlockThinking},
		{Type: canon.EventThinkingDelta, Index: 0, Thinking: "hmm"},
		{Type: canon.EventContentBlockStop, Index: 0},
		{Type: canon.EventContentBlockStart, Index: 1, BlockType: canon.BlockText},
		{Type: canon.EventTextDelta, Index: 1, Text: "answer"},
		{Type: canon.EventContentBlockStop, Index: 1},
		{Type: canon.EventMessageDelta, StopReason: canon.StopReasonStop},
		{Type: canon.EventMessageStop},
	})

	assert.True(t, terminal)
	assert.Equal(t, []string{
		dto.ResponsesEventCreated,
		dto.ResponsesEventInProgress,
		dto.ResponsesEventOutputItemAdded,
		dto.ResponsesEventReasoningItemAdded,
		dto.ResponsesEventReasoningTextDelta,
		dto.ResponsesEventReasoningTextDone,
		dto.ResponsesEventReasoningPartDone,
		dto.ResponsesEventOutputItemDone,
		dto.ResponsesEventOutputItemAdded,
		dto.ResponsesEventContentPartAdded,
		dto.ResponsesEventOutputTextDelta,
		dto.ResponsesEventOutputTextDone,
		dto.ResponsesEventContentPartDone,
		dto.ResponsesEventOutputItemDone,
		dto.ResponsesEventCompleted,
	}, names)
}

func TestOpenAIResponsesStreamRenderer_LengthStopsIncomplete(t *testing.T) {
	t.Parallel()

	payload, names, terminal := renderResponsesStream(t, []canon.StreamEvent{
		{Type: canon.EventMessageStart},
		{Type: canon.EventTextDelta, Index: 0, Text: "trunc"},
		{Type: canon.EventMessageDelta, StopReason: canon.StopReasonLength, Usage: &canon.Usage{OutputTokens: 1}},
		{Type: canon.EventMessageStop},
	})

	assert.True(t, terminal)
	assert.Equal(t, dto.ResponsesEventIncomplete, names[len(names)-1])
	assert.Contains(t, string(payload), `"reason":"max_output_tokens"`)
}

func TestOpenAIResponsesStreamRenderer_ContentFilterStopsIncomplete(t *testing.T) {
	t.Parallel()

	payload, names, terminal := renderResponsesStream(t, []canon.StreamEvent{
		{Type: canon.EventMessageStart},
		{Type: canon.EventTextDelta, Index: 0, Text: "blocked"},
		{Type: canon.EventMessageDelta, StopReason: canon.StopReasonContentFilter},
		{Type: canon.EventMessageStop},
	})

	assert.True(t, terminal)
	assert.Equal(t, dto.ResponsesEventIncomplete, names[len(names)-1])
	assert.Contains(t, string(payload), `"status":"incomplete"`)
	assert.Contains(t, string(payload), `"reason":"content_filter"`)
}

func TestOpenAIResponsesStreamRenderer_EchoesInstructions(t *testing.T) {
	t.Parallel()

	r := NewOpenAIResponsesStreamRenderer("gpt-4o", &dto.ResponsesRequest{Instructions: "be brief"})
	created, terminal, err := r.Render(canon.StreamEvent{Type: canon.EventMessageStart})
	require.NoError(t, err)
	assert.False(t, terminal)
	assert.Contains(t, string(created), `"instructions":"be brief"`)

	final, terminal, err := r.Render(canon.StreamEvent{Type: canon.EventMessageStop})
	require.NoError(t, err)
	assert.True(t, terminal)
	assert.Contains(t, string(final), `"instructions":"be brief"`)
}

func TestOpenAIResponsesStreamRenderer_DeltasWithoutExplicitStart(t *testing.T) {
	t.Parallel()

	// Some upstreams emit text deltas with no preceding content_block_start.
	_, names, terminal := renderResponsesStream(t, []canon.StreamEvent{
		{Type: canon.EventTextDelta, Index: 0, Text: "hi"},
		{Type: canon.EventMessageStop},
	})
	assert.True(t, terminal)
	assert.Contains(t, names, dto.ResponsesEventOutputItemAdded)
	assert.Contains(t, names, dto.ResponsesEventOutputTextDelta)
	assert.Equal(t, dto.ResponsesEventCompleted, names[len(names)-1])
}

func TestOpenAIResponsesStreamRenderer_ErrorPropagates(t *testing.T) {
	t.Parallel()

	r := NewOpenAIResponsesStreamRenderer("gpt-4o", nil)
	_, _, err := r.Render(canon.StreamEvent{Type: canon.EventError})
	require.Error(t, err)
}
