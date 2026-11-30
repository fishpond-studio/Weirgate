package canon

import "encoding/json"

// Role identifies the speaker of a canon message.
type Role string

const (
	RoleUser      Role = "user"
	RoleAssistant Role = "assistant"
	RoleTool      Role = "tool"
)

// BlockType identifies the kind of content inside a message.
type BlockType string

const (
	BlockText       BlockType = "text"
	BlockImage      BlockType = "image"
	BlockToolUse    BlockType = "tool_use"
	BlockToolResult BlockType = "tool_result"
	BlockThinking   BlockType = "thinking"
)

// ToolChoiceMode describes how the model may invoke tools.
type ToolChoiceMode string

const (
	ToolChoiceAuto     ToolChoiceMode = "auto"
	ToolChoiceNone     ToolChoiceMode = "none"
	ToolChoiceRequired ToolChoiceMode = "required"
	ToolChoiceSpecific ToolChoiceMode = "specific"
)

// ChatRequest is the canonical, protocol-neutral chat request.
type ChatRequest struct {
	Model      string         `json:"model"`
	System     []ContentBlock `json:"system,omitempty"`
	Messages   []Message      `json:"messages"`
	Tools      []Tool         `json:"tools,omitempty"`
	ToolChoice *ToolChoice    `json:"tool_choice,omitempty"`

	Temperature      *float64        `json:"temperature,omitempty"`
	TopP             *float64        `json:"top_p,omitempty"`
	TopK             *int            `json:"top_k,omitempty"`
	MaxTokens        *int            `json:"max_tokens,omitempty"`
	Stop             []string        `json:"stop,omitempty"`
	Seed             *int64          `json:"seed,omitempty"`
	PresencePenalty  *float64        `json:"presence_penalty,omitempty"`
	FrequencyPenalty *float64        `json:"frequency_penalty,omitempty"`
	User             string          `json:"user,omitempty"`
	ResponseFormat   *ResponseFormat `json:"response_format,omitempty"`
	Thinking         json.RawMessage `json:"thinking,omitempty"`
	// ReasoningEffort carries OpenAI's reasoning effort verbatim. Upstreams with
	// a different mechanism (Claude thinking budgets, Gemini thinkingBudget)
	// ignore it rather than rejecting the request, so cross-protocol routing of
	// o-series traffic keeps working.
	ReasoningEffort string `json:"reasoning_effort,omitempty"`

	Stream bool `json:"stream,omitempty"`
}

// Message is one conversational turn in canonical form.
type Message struct {
	Role    Role           `json:"role"`
	Content []ContentBlock `json:"content"`
}

// ContentBlock is a typed segment inside a message or system prompt.
type ContentBlock struct {
	Type       BlockType    `json:"type"`
	Text       string       `json:"text,omitempty"`
	Image      *ImageSource `json:"image,omitempty"`
	ToolUse    *ToolUse     `json:"tool_use,omitempty"`
	ToolResult *ToolResult  `json:"tool_result,omitempty"`
	Thinking   *Thinking    `json:"thinking,omitempty"`
}

// ImageSource represents an inline or URL-referenced image.
type ImageSource struct {
	MediaType string `json:"media_type,omitempty"`
	URL       string `json:"url,omitempty"`
	Data      []byte `json:"data,omitempty"`
}

// ToolUse represents a tool/function call emitted by the assistant.
type ToolUse struct {
	ID    string          `json:"id"`
	Name  string          `json:"name"`
	Input json.RawMessage `json:"input"`
}

// ToolResult represents the output returned from executing a ToolUse.
type ToolResult struct {
	ToolUseID string         `json:"tool_use_id"`
	Name      string         `json:"name,omitempty"`
	Content   []ContentBlock `json:"content,omitempty"`
	IsError   bool           `json:"is_error,omitempty"`
}

// Thinking represents an assistant reasoning block (Claude extended thinking).
type Thinking struct {
	Text      string `json:"text,omitempty"`
	Signature string `json:"signature,omitempty"`
}

// Tool declares a callable function exposed to the model.
type Tool struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	InputSchema json.RawMessage `json:"input_schema"`
}

// ToolChoice constrains how the model selects tools.
type ToolChoice struct {
	Mode ToolChoiceMode `json:"mode"`
	Name string         `json:"name,omitempty"`
}

// ResponseFormat requests structured output when supported by the upstream.
type ResponseFormat struct {
	Type       string          `json:"type"`
	JSONSchema json.RawMessage `json:"json_schema,omitempty"`
}

// EmbeddingRequest is the canonical embedding request.
type EmbeddingRequest struct {
	Model          string   `json:"model"`
	Inputs         []string `json:"inputs"`
	EncodingFormat string   `json:"encoding_format,omitempty"`
}

// TextBlock constructs a text ContentBlock.
func TextBlock(text string) ContentBlock {
	return ContentBlock{Type: BlockText, Text: text}
}
