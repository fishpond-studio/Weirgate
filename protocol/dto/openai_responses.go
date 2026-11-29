package dto

import (
	"bytes"
	"encoding/json"
	"fmt"
)

// ResponsesRequest is the OpenAI POST /v1/responses payload.
//
// Unlike ChatRequest the tool declarations are flat (`name`/`parameters` sit
// next to `type` instead of nesting under a `function` object), and the
// conversation arrives as `input` + `instructions` rather than `messages`.
type ResponsesRequest struct {
	Model             string              `json:"model"`
	Input             json.RawMessage     `json:"input,omitempty"`
	Instructions      string              `json:"instructions,omitempty"`
	MaxOutputTokens   *int                `json:"max_output_tokens,omitempty"`
	Temperature       *float64            `json:"temperature,omitempty"`
	TopP              *float64            `json:"top_p,omitempty"`
	Stream            bool                `json:"stream,omitempty"`
	Tools             []ResponsesTool     `json:"tools,omitempty"`
	ToolChoice        json.RawMessage     `json:"tool_choice,omitempty"`
	Text              *ResponsesText      `json:"text,omitempty"`
	Reasoning         *ResponsesReasoning `json:"reasoning,omitempty"`
	ParallelToolCalls *bool               `json:"parallel_tool_calls,omitempty"`
	Truncation        string              `json:"truncation,omitempty"`
	Metadata          map[string]string   `json:"metadata,omitempty"`
	ServiceTier       string              `json:"service_tier,omitempty"`
	PromptCacheKey    string              `json:"prompt_cache_key,omitempty"`
	SafetyIdentifier  string              `json:"safety_identifier,omitempty"`

	// Store, Include and StreamOptions only affect OpenAI's server-side response
	// retention and anti-timing obfuscation padding. The gateway is stateless
	// and emits no padding, so all three are accepted and ignored rather than
	// rejected: `store` defaults to true and the official SDK may send
	// `stream_options`, so refusing them would break stock clients.
	Store         *bool           `json:"store,omitempty"`
	Include       []string        `json:"include,omitempty"`
	StreamOptions json.RawMessage `json:"stream_options,omitempty"`

	// Explicitly unsupported parameters captured so validation returns 400
	// instead of silently dropping them.
	PreviousResponseID string          `json:"previous_response_id,omitempty"`
	Background         json.RawMessage `json:"background,omitempty"`
	Conversation       json.RawMessage `json:"conversation,omitempty"`
	Prompt             json.RawMessage `json:"prompt,omitempty"`
	MaxToolCalls       json.RawMessage `json:"max_tool_calls,omitempty"`
	TopLogprobs        json.RawMessage `json:"top_logprobs,omitempty"`
}

// ResponsesTool declares a callable tool. Only `function` (and its `custom`
// grammar variant) can be expressed in canonical form; hosted tools such as
// `web_search` or `code_interpreter` are upstream-specific and rejected.
type ResponsesTool struct {
	Type        string          `json:"type"`
	Name        string          `json:"name,omitempty"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters,omitempty"`
	Strict      *bool           `json:"strict,omitempty"`
	Format      json.RawMessage `json:"format,omitempty"`
}

// ResponsesText configures the output modality and structured-output format.
type ResponsesText struct {
	Format    *ResponsesTextFormat `json:"format,omitempty"`
	Verbosity string               `json:"verbosity,omitempty"`
}

// ResponsesTextFormat is `text.format`: plain text, JSON object mode, or a
// JSON schema. The schema lives under `schema` here, not `json_schema` as in
// chat completions.
type ResponsesTextFormat struct {
	Type        string          `json:"type"`
	Name        string          `json:"name,omitempty"`
	Description string          `json:"description,omitempty"`
	Schema      json.RawMessage `json:"schema,omitempty"`
	Strict      *bool           `json:"strict,omitempty"`
}

// ResponsesReasoning carries the reasoning effort and whether the model should
// emit a human-readable reasoning summary.
type ResponsesReasoning struct {
	Effort  string `json:"effort,omitempty"`
	Summary string `json:"summary,omitempty"`
}

// ResponsesInputItem is one element of the `input` array. `type` is optional:
// OpenAI treats an item with a `role` and no `type` as a message.
type ResponsesInputItem struct {
	Type    string          `json:"type,omitempty"`
	ID      string          `json:"id,omitempty"`
	Role    string          `json:"role,omitempty"`
	Content json.RawMessage `json:"content,omitempty"`
	Status  string          `json:"status,omitempty"`

	// function_call
	CallID    string `json:"call_id,omitempty"`
	Name      string `json:"name,omitempty"`
	Arguments string `json:"arguments,omitempty"`

	// function_call_output; Output may be a string or a content-part array.
	Output json.RawMessage `json:"output,omitempty"`
}

// ResponsesContentPart is one multimodal part inside an input item's content.
type ResponsesContentPart struct {
	Type     string `json:"type"`
	Text     string `json:"text,omitempty"`
	ImageURL string `json:"image_url,omitempty"`
	FileID   string `json:"file_id,omitempty"`
	Detail   string `json:"detail,omitempty"`
}

// ResponsesResponse is the non-streaming `"object":"response"` payload.
type ResponsesResponse struct {
	ID                string                     `json:"id"`
	Object            string                     `json:"object"`
	CreatedAt         int64                      `json:"created_at"`
	Status            string                     `json:"status"`
	Model             string                     `json:"model"`
	Output            []ResponsesOutputItem      `json:"output"`
	Usage             *ResponsesUsage            `json:"usage,omitempty"`
	Error             *ResponsesErrorDetail      `json:"error"`
	IncompleteDetails *ResponsesIncompleteDetail `json:"incomplete_details"`

	// Echoed request parameters. OpenAI returns these on every response and
	// the official SDKs surface them, so they are emitted even when null.
	Instructions       *string             `json:"instructions"`
	MaxOutputTokens    *int                `json:"max_output_tokens"`
	PreviousResponseID *string             `json:"previous_response_id"`
	Reasoning          *ResponsesReasoning `json:"reasoning"`
	Store              bool                `json:"store"`
	Temperature        *float64            `json:"temperature"`
	Text               *ResponsesText      `json:"text"`
	ToolChoice         json.RawMessage     `json:"tool_choice"`
	Tools              []ResponsesTool     `json:"tools"`
	TopP               *float64            `json:"top_p"`
	Truncation         string              `json:"truncation"`
	Metadata           map[string]string   `json:"metadata"`
	ParallelToolCalls  bool                `json:"parallel_tool_calls"`
}

// ResponsesOutputItem is one entry of `output`: a message, a reasoning block,
// or a function call the client is expected to execute.
type ResponsesOutputItem struct {
	Type   string `json:"type"`
	ID     string `json:"id,omitempty"`
	Status string `json:"status,omitempty"`

	// message
	Role    string                   `json:"role,omitempty"`
	Content []ResponsesOutputContent `json:"content,omitempty"`

	// reasoning
	Summary []ResponsesReasoningSummary `json:"summary,omitempty"`

	// function_call
	CallID    string `json:"call_id,omitempty"`
	Name      string `json:"name,omitempty"`
	Arguments string `json:"arguments,omitempty"`
}

// ResponsesOutputContent is one content part inside a message output item.
type ResponsesOutputContent struct {
	Type        string `json:"type"`
	Text        string `json:"text,omitempty"`
	Annotations []any  `json:"annotations"`
}

// ResponsesReasoningSummary is one summary paragraph attached to a reasoning item.
type ResponsesReasoningSummary struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

// ResponsesUsage reports token consumption using Responses naming: input and
// output tokens rather than prompt and completion tokens.
type ResponsesUsage struct {
	InputTokens         int                       `json:"input_tokens"`
	InputTokensDetails  ResponsesInputTokensInfo  `json:"input_tokens_details"`
	OutputTokens        int                       `json:"output_tokens"`
	OutputTokensDetails ResponsesOutputTokensInfo `json:"output_tokens_details"`
	TotalTokens         int                       `json:"total_tokens"`
}

// ResponsesInputTokensInfo breaks the input token count down.
type ResponsesInputTokensInfo struct {
	CachedTokens int `json:"cached_tokens"`
}

// ResponsesOutputTokensInfo breaks the output token count down.
type ResponsesOutputTokensInfo struct {
	ReasoningTokens int `json:"reasoning_tokens"`
}

// ResponsesIncompleteDetail explains why a response stopped early.
type ResponsesIncompleteDetail struct {
	Reason string `json:"reason"`
}

// ResponsesErrorDetail is the error object embedded in a failed response.
type ResponsesErrorDetail struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// ResponsesStreamEvent is one SSE frame's data payload. A single struct with
// omitempty fields covers every event type; the emitter sets only the fields
// the event defines. Pointer fields are used wherever an empty or zero value is
// semantically meaningful (an empty `delta`, `output_index` 0).
type ResponsesStreamEvent struct {
	Type           string `json:"type"`
	SequenceNumber int    `json:"sequence_number"`

	// response.created / in_progress / completed / incomplete / failed
	Response *ResponsesResponse `json:"response,omitempty"`

	// output item and content part lifecycle
	Item         *ResponsesOutputItem    `json:"item,omitempty"`
	ItemID       string                  `json:"item_id,omitempty"`
	OutputIndex  *int                    `json:"output_index,omitempty"`
	ContentIndex *int                    `json:"content_index,omitempty"`
	Part         *ResponsesOutputContent `json:"part,omitempty"`

	// deltas
	Delta    *string `json:"delta,omitempty"`
	Text     *string `json:"text,omitempty"`
	Logprobs []any   `json:"logprobs,omitempty"`

	// function call arguments
	Arguments *string `json:"arguments,omitempty"`
	Name      string  `json:"name,omitempty"`

	// reasoning summary
	SummaryIndex *int                       `json:"summary_index,omitempty"`
	Summary      *ResponsesReasoningSummary `json:"summary,omitempty"`
	Content      []ResponsesOutputContent   `json:"content,omitempty"`
}

// ResponsesStreamEventType enumerates the SSE `event:` names the gateway emits.
const (
	ResponsesEventCreated               = "response.created"
	ResponsesEventInProgress            = "response.in_progress"
	ResponsesEventOutputItemAdded       = "response.output_item.added"
	ResponsesEventOutputItemDone        = "response.output_item.done"
	ResponsesEventContentPartAdded      = "response.content_part.added"
	ResponsesEventContentPartDone       = "response.content_part.done"
	ResponsesEventOutputTextDelta       = "response.output_text.delta"
	ResponsesEventOutputTextDone        = "response.output_text.done"
	ResponsesEventFunctionCallArgsDelta = "response.function_call_arguments.delta"
	ResponsesEventFunctionCallArgsDone  = "response.function_call_arguments.done"
	ResponsesEventReasoningItemAdded    = "response.reasoning_summary_part.added"
	ResponsesEventReasoningTextDelta    = "response.reasoning_summary_text.delta"
	ResponsesEventReasoningTextDone     = "response.reasoning_summary_text.done"
	ResponsesEventReasoningPartDone     = "response.reasoning_summary_part.done"
	ResponsesEventCompleted             = "response.completed"
	ResponsesEventIncomplete            = "response.incomplete"
	ResponsesEventFailed                = "response.failed"
)

// ParseResponsesInput decodes `input`, which is either a bare string or an
// array of input items.
func ParseResponsesInput(raw json.RawMessage) ([]ResponsesInputItem, string, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, "", nil
	}
	if trimmed[0] == '"' {
		var s string
		if err := json.Unmarshal(trimmed, &s); err != nil {
			return nil, "", fmt.Errorf("input must be a string or an array of items: %w", err)
		}
		return nil, s, nil
	}
	var items []ResponsesInputItem
	if err := json.Unmarshal(trimmed, &items); err != nil {
		return nil, "", fmt.Errorf("input must be a string or an array of items: %w", err)
	}
	return items, "", nil
}
