package dto

import "encoding/json"

// ClaudeRequest is the Anthropic POST /v1/messages payload.
type ClaudeRequest struct {
	Model         string          `json:"model"`
	MaxTokens     *int            `json:"max_tokens"`
	System        json.RawMessage `json:"system,omitempty"`
	Messages      []ClaudeMessage `json:"messages"`
	Temperature   *float64        `json:"temperature,omitempty"`
	TopP          *float64        `json:"top_p,omitempty"`
	TopK          *int            `json:"top_k,omitempty"`
	StopSequences []string        `json:"stop_sequences,omitempty"`
	Stream        bool            `json:"stream,omitempty"`
	Tools         []ClaudeTool    `json:"tools,omitempty"`
	ToolChoice    json.RawMessage `json:"tool_choice,omitempty"`
	Thinking      json.RawMessage `json:"thinking,omitempty"`
	Metadata      json.RawMessage `json:"metadata,omitempty"`

	// Betas is explicitly unsupported; captured to return 400 rather than ignore.
	Betas json.RawMessage `json:"betas,omitempty"`
}

// ClaudeMessage is one turn in an Anthropic conversation.
type ClaudeMessage struct {
	Role    string          `json:"role"`
	Content json.RawMessage `json:"content"`
}

// ClaudeContentBlock is a typed block in Claude request/response messages.
type ClaudeContentBlock struct {
	Type      string             `json:"type"`
	Text      *string            `json:"text,omitempty"`
	Source    *ClaudeImageSource `json:"source,omitempty"`
	ID        string             `json:"id,omitempty"`
	Name      string             `json:"name,omitempty"`
	Input     json.RawMessage    `json:"input,omitempty"`
	ToolUseID string             `json:"tool_use_id,omitempty"`
	Content   json.RawMessage    `json:"content,omitempty"`
	IsError   bool               `json:"is_error,omitempty"`
	Thinking  *string            `json:"thinking,omitempty"`
	Signature string             `json:"signature,omitempty"`
}

// ClaudeImageSource describes an image payload in a Claude message.
type ClaudeImageSource struct {
	Type      string `json:"type"`
	MediaType string `json:"media_type,omitempty"`
	Data      string `json:"data,omitempty"`
	URL       string `json:"url,omitempty"`
}

// ClaudeTool declares a callable tool in Anthropic format.
type ClaudeTool struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	InputSchema json.RawMessage `json:"input_schema"`
}

// ClaudeUsage tracks token usage in Anthropic format.
type ClaudeUsage struct {
	InputTokens              int `json:"input_tokens"`
	OutputTokens             int `json:"output_tokens"`
	CacheCreationInputTokens int `json:"cache_creation_input_tokens,omitempty"`
	CacheReadInputTokens     int `json:"cache_read_input_tokens,omitempty"`
}

// ClaudeDeltaUsage carries output token count in message_delta events.
type ClaudeDeltaUsage struct {
	OutputTokens int `json:"output_tokens"`
}

// ClaudeResponse is the non-streaming Anthropic Messages response.
type ClaudeResponse struct {
	ID           string               `json:"id"`
	Type         string               `json:"type"`
	Role         string               `json:"role"`
	Model        string               `json:"model"`
	Content      []ClaudeContentBlock `json:"content"`
	StopReason   *string              `json:"stop_reason"`
	StopSequence *string              `json:"stop_sequence"`
	Usage        ClaudeUsage          `json:"usage"`
}

// ClaudeStreamEvent represents a single SSE event from/to Anthropic Messages API.
type ClaudeStreamEvent struct {
	Type         string              `json:"type"`
	Message      *ClaudeResponse     `json:"message,omitempty"`
	Index        *int                `json:"index,omitempty"`
	ContentBlock *ClaudeContentBlock `json:"content_block,omitempty"`
	Delta        *ClaudeStreamDelta  `json:"delta,omitempty"`
	Usage        *ClaudeDeltaUsage   `json:"usage,omitempty"`
	Error        *ClaudeErrorDetail  `json:"error,omitempty"`
}

// ClaudeStreamDelta carries incremental data for content_block_delta or message_delta.
type ClaudeStreamDelta struct {
	Type         string  `json:"type,omitempty"`
	Text         *string `json:"text,omitempty"`
	PartialJSON  *string `json:"partial_json,omitempty"`
	Thinking     *string `json:"thinking,omitempty"`
	Signature    *string `json:"signature,omitempty"`
	StopReason   *string `json:"stop_reason,omitempty"`
	StopSequence *string `json:"stop_sequence,omitempty"`
}

// ClaudeErrorBody is the Anthropic error envelope.
type ClaudeErrorBody struct {
	Type  string            `json:"type"`
	Error ClaudeErrorDetail `json:"error"`
}

// ClaudeErrorDetail describes an Anthropic API error.
type ClaudeErrorDetail struct {
	Type    string `json:"type"`
	Message string `json:"message"`
}
