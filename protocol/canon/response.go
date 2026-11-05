package canon

// StopReason indicates why generation terminated.
type StopReason string

const (
	StopReasonStop          StopReason = "stop"
	StopReasonLength        StopReason = "length"
	StopReasonToolUse       StopReason = "tool_use"
	StopReasonContentFilter StopReason = "content_filter"
	StopReasonError         StopReason = "error"
)

// Usage tracks token consumption in canonical form.
type Usage struct {
	InputTokens              int `json:"input_tokens"`
	OutputTokens             int `json:"output_tokens"`
	CacheReadInputTokens     int `json:"cache_read_input_tokens,omitempty"`
	CacheCreationInputTokens int `json:"cache_creation_input_tokens,omitempty"`
}

// TotalTokens returns InputTokens + OutputTokens.
func (u Usage) TotalTokens() int {
	return u.InputTokens + u.OutputTokens
}

// ChatResponse is the canonical non-streaming chat completion response.
type ChatResponse struct {
	ID           string         `json:"id"`
	Model        string         `json:"model"`
	Content      []ContentBlock `json:"content"`
	StopReason   StopReason     `json:"stop_reason"`
	StopSequence *string        `json:"stop_sequence,omitempty"`
	Usage        Usage          `json:"usage"`
}

// EmbeddingVector holds one embedding vector in float or base64 representation.
type EmbeddingVector struct {
	Index     int       `json:"index"`
	Embedding []float64 `json:"embedding,omitempty"`
	Base64    string    `json:"base64,omitempty"`
}

// EmbeddingResponse is the canonical embedding response.
type EmbeddingResponse struct {
	Model      string            `json:"model"`
	Embeddings []EmbeddingVector `json:"embeddings"`
	Usage      Usage             `json:"usage"`
}
