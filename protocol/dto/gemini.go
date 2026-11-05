package dto

import "encoding/json"

// GeminiRequest is the Google Gemini generateContent / streamGenerateContent payload.
type GeminiRequest struct {
	SystemInstruction *GeminiContent          `json:"systemInstruction,omitempty"`
	Contents          []GeminiContent         `json:"contents"`
	GenerationConfig  *GeminiGenerationConfig `json:"generationConfig,omitempty"`
	Tools             []GeminiTool            `json:"tools,omitempty"`
	ToolConfig        *GeminiToolConfig       `json:"toolConfig,omitempty"`
}

// GeminiContent represents one turn in Gemini format.
type GeminiContent struct {
	Role  string       `json:"role,omitempty"`
	Parts []GeminiPart `json:"parts"`
}

// GeminiPart is one segment inside GeminiContent.
type GeminiPart struct {
	Text             *string                 `json:"text,omitempty"`
	InlineData       *GeminiInlineData       `json:"inlineData,omitempty"`
	FileData         *GeminiFileData         `json:"fileData,omitempty"`
	FunctionCall     *GeminiFunctionCall     `json:"functionCall,omitempty"`
	FunctionResponse *GeminiFunctionResponse `json:"functionResponse,omitempty"`
	Thought          bool                    `json:"thought,omitempty"`
}

// GeminiInlineData holds base64-encoded media bytes.
type GeminiInlineData struct {
	MimeType string `json:"mimeType"`
	Data     string `json:"data"`
}

// GeminiFileData references media by URI.
type GeminiFileData struct {
	MimeType string `json:"mimeType,omitempty"`
	FileURI  string `json:"fileUri"`
}

// GeminiFunctionCall represents a model-initiated function call.
type GeminiFunctionCall struct {
	ID   string          `json:"id,omitempty"`
	Name string          `json:"name"`
	Args json.RawMessage `json:"args,omitempty"`
}

// GeminiFunctionResponse represents the result of executing a function call.
type GeminiFunctionResponse struct {
	ID       string          `json:"id,omitempty"`
	Name     string          `json:"name"`
	Response json.RawMessage `json:"response"`
}

// GeminiGenerationConfig holds sampling and token limit settings.
type GeminiGenerationConfig struct {
	Temperature     *float64 `json:"temperature,omitempty"`
	TopP            *float64 `json:"topP,omitempty"`
	TopK            *int     `json:"topK,omitempty"`
	MaxOutputTokens *int     `json:"maxOutputTokens,omitempty"`
	StopSequences   []string `json:"stopSequences,omitempty"`
}

// GeminiTool wraps function declarations for Gemini.
type GeminiTool struct {
	FunctionDeclarations []GeminiFunctionDeclaration `json:"functionDeclarations,omitempty"`
}

// GeminiFunctionDeclaration describes a callable function in Gemini format.
type GeminiFunctionDeclaration struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters,omitempty"`
}

// GeminiToolConfig configures function calling mode.
type GeminiToolConfig struct {
	FunctionCallingConfig *GeminiFunctionCallingConfig `json:"functionCallingConfig,omitempty"`
}

// GeminiFunctionCallingConfig sets the tool invocation policy.
type GeminiFunctionCallingConfig struct {
	Mode                 string   `json:"mode"`
	AllowedFunctionNames []string `json:"allowedFunctionNames,omitempty"`
}

// GeminiResponse is a Gemini generateContent response or SSE stream chunk.
type GeminiResponse struct {
	ResponseID    string               `json:"responseId,omitempty"`
	ModelVersion  string               `json:"modelVersion,omitempty"`
	Candidates    []GeminiCandidate    `json:"candidates,omitempty"`
	UsageMetadata *GeminiUsageMetadata `json:"usageMetadata,omitempty"`
	Error         *GeminiErrorDetail   `json:"error,omitempty"`
}

// GeminiCandidate is one completion candidate in GeminiResponse.
type GeminiCandidate struct {
	Index        int           `json:"index"`
	Content      GeminiContent `json:"content"`
	FinishReason string        `json:"finishReason,omitempty"`
}

// GeminiUsageMetadata carries token counts in Gemini responses.
type GeminiUsageMetadata struct {
	PromptTokenCount        int `json:"promptTokenCount"`
	CandidatesTokenCount    int `json:"candidatesTokenCount"`
	TotalTokenCount         int `json:"totalTokenCount"`
	CachedContentTokenCount int `json:"cachedContentTokenCount,omitempty"`
}

// GeminiEmbedBatchRequest is POST /models/{model}:batchEmbedContents.
type GeminiEmbedBatchRequest struct {
	Requests []GeminiEmbedContentRequest `json:"requests"`
}

// GeminiEmbedContentRequest is one item inside GeminiEmbedBatchRequest.
type GeminiEmbedContentRequest struct {
	Model   string        `json:"model"`
	Content GeminiContent `json:"content"`
}

// GeminiEmbedBatchResponse is the response from batchEmbedContents.
type GeminiEmbedBatchResponse struct {
	Embeddings []GeminiContentEmbedding `json:"embeddings"`
}

// GeminiContentEmbedding holds one embedding vector from Gemini.
type GeminiContentEmbedding struct {
	Values []float64 `json:"values"`
}

// GeminiErrorBody is the Google API error envelope.
type GeminiErrorBody struct {
	Error GeminiErrorDetail `json:"error"`
}

// GeminiErrorDetail describes a Google API error.
type GeminiErrorDetail struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Status  string `json:"status,omitempty"`
}
