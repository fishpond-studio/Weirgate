package convert

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/samber/lo"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"

	"github.com/fishpond-studio/Weirgate/protocol/canon"
	"github.com/fishpond-studio/Weirgate/protocol/dto"
)

// ParseOpenAIChatRequest decodes and validates a raw OpenAI chat request body.
func ParseOpenAIChatRequest(raw []byte) (*dto.ChatRequest, error) {
	if !gjson.ValidBytes(raw) {
		return nil, newClientErr(ErrInvalidJSON, "malformed JSON request body")
	}

	if so := gjson.GetBytes(raw, "stream_options"); so.Exists() && so.Type != gjson.Null {
		if !so.IsObject() {
			return nil, newClientErr(ErrInvalidJSON, "stream_options must be an object")
		}
		var badKey string
		so.ForEach(func(key, _ gjson.Result) bool {
			if key.String() != "include_usage" {
				badKey = key.String()
				return false
			}
			return true
		})
		if badKey != "" {
			return nil, newClientErr(ErrUnsupportedParameter, fmt.Sprintf("stream_options.%s is not supported", badKey))
		}
	}

	var req dto.ChatRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return nil, newClientErr(ErrInvalidJSON, fmt.Sprintf("invalid OpenAI chat request: %v", err))
	}
	if err := ValidateOpenAIChatRequest(&req); err != nil {
		return nil, err
	}
	return &req, nil
}

// ValidateOpenAIChatRequest checks OpenAI chat request boundaries and normalizes
// omitted tool types in place.
func ValidateOpenAIChatRequest(req *dto.ChatRequest) error {
	if req == nil {
		return newClientErr(ErrInvalidJSON, "request is nil")
	}
	model := strings.TrimSpace(req.Model)
	if model == "" {
		return newClientErr(ErrMissingModel, "model is required")
	}
	if len(model) > MaxModelNameLen {
		return newClientErr(ErrModelTooLong, "model must be at most 255 characters")
	}

	if isTruthyLogprobs(req.Logprobs) || isNonNullJSON(req.TopLogprobs) {
		return newClientErr(ErrUnsupportedParameter, "logprobs is not supported")
	}
	if isNonNullJSON(req.Functions) || isNonNullJSON(req.FunctionCall) {
		return newClientErr(ErrUnsupportedParameter, "legacy functions parameter is not supported; use tools")
	}

	if req.N != nil && *req.N != 1 {
		return newClientErr(ErrUnsupportedN, "only n=1 is supported")
	}
	if err := validateMaxTokens(req.MaxTokens, "max_tokens"); err != nil {
		return err
	}
	if err := validateMaxTokens(req.MaxCompletionTokens, "max_completion_tokens"); err != nil {
		return err
	}
	if req.Temperature != nil && (*req.Temperature < 0 || *req.Temperature > 2) {
		return newClientErr(ErrInvalidTemperature, "temperature must be between 0 and 2")
	}
	if req.TopP != nil && (*req.TopP <= 0 || *req.TopP > 1) {
		return newClientErr(ErrInvalidTopP, "top_p must be in (0, 1]")
	}
	if req.ResponseFormat != nil {
		switch req.ResponseFormat.Type {
		case "", "text", "json_object", "json_schema":
		default:
			return newClientErr(ErrInvalidResponseFormat, fmt.Sprintf("unsupported response_format.type %q", req.ResponseFormat.Type))
		}
	}

	if len(req.Messages) == 0 {
		return newClientErr(ErrMissingMessages, "messages must not be empty")
	}
	if len(req.Messages) > MaxMessagesCount {
		return newClientErr(ErrTooManyMessages, "messages must contain at most 10000 items")
	}
	for i := range req.Messages {
		m := &req.Messages[i]
		if len(m.Content) > MaxMessageContentSize {
			return newClientErr(ErrMessageTooLarge, fmt.Sprintf("messages[%d].content exceeds 1MB limit", i))
		}
		switch m.Role {
		case "system", "user", "assistant":
		case "tool":
			if strings.TrimSpace(m.ToolCallID) == "" {
				return newClientErr(ErrMissingToolCallID, fmt.Sprintf("messages[%d] with role=tool requires tool_call_id", i))
			}
		default:
			return newClientErr(ErrInvalidRole, fmt.Sprintf("messages[%d] has unsupported role %q", i, m.Role))
		}
	}

	if len(req.Tools) > MaxToolsCount {
		return newClientErr(ErrTooManyTools, "tools must contain at most 128 items")
	}
	for i := range req.Tools {
		if req.Tools[i].Type == "" {
			req.Tools[i].Type = "function"
		}
		if req.Tools[i].Type != "function" && req.Tools[i].Type != "custom" {
			return newClientErr(ErrInvalidToolType, fmt.Sprintf("tools[%d].type %q is not supported", i, req.Tools[i].Type))
		}
		if req.Tools[i].Type == "function" && strings.TrimSpace(req.Tools[i].Function.Name) == "" {
			return newClientErr(ErrMissingToolName, fmt.Sprintf("tools[%d].function.name is required", i))
		}
	}
	return nil
}

func isTruthyLogprobs(raw json.RawMessage) bool {
	if !isNonNullJSON(raw) {
		return false
	}
	var b bool
	if err := json.Unmarshal(raw, &b); err == nil {
		return b
	}
	return true
}

func validateMaxTokens(v *int, field string) error {
	if v == nil {
		return nil
	}
	if *v < 1 {
		return newClientErr(ErrMaxTokensTooSmall, fmt.Sprintf("%s must be at least 1", field))
	}
	if *v > MaxTokensLimit {
		return newClientErr(ErrMaxTokensTooLarge, fmt.Sprintf("%s must be at most %d", field, MaxTokensLimit))
	}
	return nil
}

// OpenAIChatRequestToCanon converts an OpenAI ChatRequest into canonical form.
func OpenAIChatRequestToCanon(req *dto.ChatRequest) (*canon.ChatRequest, error) {
	if err := ValidateOpenAIChatRequest(req); err != nil {
		return nil, err
	}

	out := &canon.ChatRequest{
		Model:            strings.TrimSpace(req.Model),
		Temperature:      req.Temperature,
		TopP:             req.TopP,
		MaxTokens:        effectiveOpenAIMaxTokens(req.MaxTokens, req.MaxCompletionTokens),
		Seed:             req.Seed,
		PresencePenalty:  req.PresencePenalty,
		FrequencyPenalty: req.FrequencyPenalty,
		User:             req.User,
		Stream:           req.Stream,
		ReasoningEffort:  strings.TrimSpace(req.ReasoningEffort),
	}
	if len(req.Stop) > 0 {
		out.Stop = append([]string(nil), req.Stop...)
	}
	if req.ResponseFormat != nil && req.ResponseFormat.Type != "" {
		out.ResponseFormat = &canon.ResponseFormat{
			Type:       req.ResponseFormat.Type,
			JSONSchema: req.ResponseFormat.JSONSchema,
		}
	}

	for i, m := range req.Messages {
		switch m.Role {
		case "system":
			blocks, err := parseOpenAIContent(m.Content)
			if err != nil {
				return nil, fmt.Errorf("messages[%d]: %w", i, err)
			}
			out.System = append(out.System, blocks...)

		case "user":
			blocks, err := parseOpenAIContent(m.Content)
			if err != nil {
				return nil, fmt.Errorf("messages[%d]: %w", i, err)
			}
			out.Messages = append(out.Messages, canon.Message{
				Role:    canon.RoleUser,
				Content: blocks,
			})

		case "assistant":
			blocks, err := parseOpenAIContent(m.Content)
			if err != nil {
				return nil, fmt.Errorf("messages[%d]: %w", i, err)
			}
			for j, tc := range m.ToolCalls {
				id := tc.ID
				if id == "" {
					id = fmt.Sprintf("call_%d_%s", j, tc.Function.Name)
				}
				args := ensureJSONObject(json.RawMessage(tc.Function.Arguments))
				blocks = append(blocks, canon.ContentBlock{
					Type: canon.BlockToolUse,
					ToolUse: &canon.ToolUse{
						ID:    id,
						Name:  tc.Function.Name,
						Input: args,
					},
				})
			}
			out.Messages = append(out.Messages, canon.Message{
				Role:    canon.RoleAssistant,
				Content: blocks,
			})

		case "tool":
			blocks, err := parseOpenAIContent(m.Content)
			if err != nil {
				return nil, fmt.Errorf("messages[%d]: %w", i, err)
			}
			out.Messages = append(out.Messages, canon.Message{
				Role: canon.RoleTool,
				Content: []canon.ContentBlock{{
					Type: canon.BlockToolResult,
					ToolResult: &canon.ToolResult{
						ToolUseID: m.ToolCallID,
						Name:      m.Name,
						Content:   blocks,
					},
				}},
			})
		}
	}

	if len(req.Tools) > 0 {
		out.Tools = make([]canon.Tool, 0, len(req.Tools))
		for _, t := range req.Tools {
			schema := t.Function.Parameters
			if !isNonNullJSON(schema) {
				schema = json.RawMessage(`{"type":"object","properties":{}}`)
			}
			out.Tools = append(out.Tools, canon.Tool{
				Name:        t.Function.Name,
				Description: t.Function.Description,
				InputSchema: schema,
			})
		}
	}

	if isNonNullJSON(req.ToolChoice) {
		tc, err := parseOpenAIToolChoice(req.ToolChoice)
		if err != nil {
			return nil, err
		}
		out.ToolChoice = tc
	}

	return out, nil
}

func effectiveOpenAIMaxTokens(maxTokens, maxCompletionTokens *int) *int {
	switch {
	case maxTokens != nil && maxCompletionTokens != nil:
		if *maxCompletionTokens > *maxTokens {
			return lo.ToPtr(*maxCompletionTokens)
		}
		return lo.ToPtr(*maxTokens)
	case maxCompletionTokens != nil:
		return lo.ToPtr(*maxCompletionTokens)
	case maxTokens != nil:
		return lo.ToPtr(*maxTokens)
	default:
		return nil
	}
}

func parseOpenAIContent(raw json.RawMessage) ([]canon.ContentBlock, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, nil
	}
	if trimmed[0] == '"' {
		var s string
		if err := json.Unmarshal(trimmed, &s); err != nil {
			return nil, newClientErr(ErrInvalidJSON, "invalid string message content")
		}
		return []canon.ContentBlock{canon.TextBlock(s)}, nil
	}
	if trimmed[0] == '[' {
		var parts []dto.OpenAIContentPart
		if err := json.Unmarshal(trimmed, &parts); err != nil {
			return nil, newClientErr(ErrInvalidJSON, "invalid array message content")
		}
		out := make([]canon.ContentBlock, 0, len(parts))
		for _, p := range parts {
			switch p.Type {
			case "text":
				out = append(out, canon.TextBlock(p.Text))
			case "image_url":
				if p.ImageURL == nil || strings.TrimSpace(p.ImageURL.URL) == "" {
					return nil, newClientErr(ErrInvalidJSON, "image_url.url is required")
				}
				img, err := parseImageURI(p.ImageURL.URL)
				if err != nil {
					return nil, err
				}
				out = append(out, canon.ContentBlock{
					Type:  canon.BlockImage,
					Image: img,
				})
			default:
				return nil, newClientErr(ErrUnsupportedParameter, fmt.Sprintf("unsupported OpenAI content part type %q", p.Type))
			}
		}
		return out, nil
	}
	return nil, newClientErr(ErrInvalidJSON, "message content must be a string or array")
}

func parseOpenAIToolChoice(raw json.RawMessage) (*canon.ToolChoice, error) {
	trimmed := bytes.TrimSpace(raw)
	if trimmed[0] == '"' {
		var mode string
		if err := json.Unmarshal(trimmed, &mode); err != nil {
			return nil, newClientErr(ErrInvalidJSON, "invalid tool_choice string")
		}
		switch mode {
		case "auto":
			return &canon.ToolChoice{Mode: canon.ToolChoiceAuto}, nil
		case "none":
			return &canon.ToolChoice{Mode: canon.ToolChoiceNone}, nil
		case "required":
			return &canon.ToolChoice{Mode: canon.ToolChoiceRequired}, nil
		default:
			return nil, newClientErr(ErrUnsupportedParameter, fmt.Sprintf("unsupported tool_choice %q", mode))
		}
	}

	var obj struct {
		Type     string `json:"type"`
		Function struct {
			Name string `json:"name"`
		} `json:"function"`
	}
	if err := json.Unmarshal(trimmed, &obj); err != nil {
		return nil, newClientErr(ErrInvalidJSON, "invalid tool_choice object")
	}
	if obj.Type == "function" && strings.TrimSpace(obj.Function.Name) != "" {
		return &canon.ToolChoice{
			Mode: canon.ToolChoiceSpecific,
			Name: obj.Function.Name,
		}, nil
	}
	return nil, newClientErr(ErrUnsupportedParameter, "unsupported tool_choice object")
}

// OpenAIChatResponseToCanon converts an OpenAI non-streaming response to canon.
func OpenAIChatResponseToCanon(resp *dto.ChatResponse) (*canon.ChatResponse, error) {
	if resp == nil {
		return nil, newClientErr(ErrInvalidJSON, "nil OpenAI response")
	}

	out := &canon.ChatResponse{
		ID:         resp.ID,
		Model:      resp.Model,
		StopReason: canon.StopReasonStop,
	}
	if resp.Usage != nil {
		out.Usage = canon.Usage{
			InputTokens:          resp.Usage.PromptTokens,
			OutputTokens:         resp.Usage.CompletionTokens,
			CacheReadInputTokens: resp.Usage.CachedPromptTokens(),
		}
	}
	if len(resp.Choices) == 0 {
		return out, nil
	}

	ch := resp.Choices[0]
	blocks, err := parseOpenAIContent(ch.Message.Content)
	if err != nil {
		return nil, err
	}
	// Omit a single empty text block when tool_calls are present.
	if len(blocks) == 1 && blocks[0].Type == canon.BlockText && blocks[0].Text == "" && len(ch.Message.ToolCalls) > 0 {
		blocks = nil
	}
	for i, tc := range ch.Message.ToolCalls {
		id := tc.ID
		if id == "" {
			id = fmt.Sprintf("call_%d_%s", i, tc.Function.Name)
		}
		blocks = append(blocks, canon.ContentBlock{
			Type: canon.BlockToolUse,
			ToolUse: &canon.ToolUse{
				ID:    id,
				Name:  tc.Function.Name,
				Input: ensureJSONObject(json.RawMessage(tc.Function.Arguments)),
			},
		})
	}
	out.Content = blocks
	out.StopReason = mapOpenAIFinishReason(ch.FinishReason, len(ch.Message.ToolCalls) > 0)
	return out, nil
}

func mapOpenAIFinishReason(reason string, hasToolCalls bool) canon.StopReason {
	switch reason {
	case "stop":
		return canon.StopReasonStop
	case "length":
		return canon.StopReasonLength
	case "tool_calls", "function_call":
		return canon.StopReasonToolUse
	case "content_filter":
		return canon.StopReasonContentFilter
	default:
		if hasToolCalls {
			return canon.StopReasonToolUse
		}
		return canon.StopReasonStop
	}
}

// ParseOpenAIEmbeddingRequest decodes and validates a raw OpenAI embedding request.
func ParseOpenAIEmbeddingRequest(raw []byte) (*dto.EmbeddingRequest, error) {
	var req dto.EmbeddingRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return nil, newClientErr(ErrInvalidJSON, fmt.Sprintf("invalid embedding request: %v", err))
	}
	if _, err := OpenAIEmbeddingRequestToCanon(&req); err != nil {
		return nil, err
	}
	return &req, nil
}

// OpenAIEmbeddingRequestToCanon validates and converts an OpenAI EmbeddingRequest.
func OpenAIEmbeddingRequestToCanon(req *dto.EmbeddingRequest) (*canon.EmbeddingRequest, error) {
	if req == nil {
		return nil, newClientErr(ErrInvalidJSON, "embedding request is nil")
	}
	model := strings.TrimSpace(req.Model)
	if model == "" {
		return nil, newClientErr(ErrMissingModel, "model is required")
	}
	if len(model) > MaxModelNameLen {
		return nil, newClientErr(ErrModelTooLong, "model must be at most 255 characters")
	}

	switch req.EncodingFormat {
	case "", "float", "base64":
	default:
		return nil, newClientErr(ErrInvalidEncodingFormat, "encoding_format must be float or base64")
	}

	inputs, err := parseEmbeddingInputs(req.Input)
	if err != nil {
		return nil, err
	}

	format := req.EncodingFormat
	if format == "" {
		format = "float"
	}
	return &canon.EmbeddingRequest{
		Model:          model,
		Inputs:         inputs,
		EncodingFormat: format,
	}, nil
}

func parseEmbeddingInputs(raw json.RawMessage) ([]string, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, newClientErr(ErrMissingInput, "input is required")
	}
	if trimmed[0] == '"' {
		var s string
		if err := json.Unmarshal(trimmed, &s); err != nil {
			return nil, newClientErr(ErrInvalidJSON, "invalid string input")
		}
		if s == "" {
			return nil, newClientErr(ErrMissingInput, "input must not be empty")
		}
		if len(s) > MaxEmbeddingItemBytes {
			return nil, newClientErr(ErrInputTooLarge, "embedding input exceeds 8192 token limit")
		}
		return []string{s}, nil
	}
	if trimmed[0] == '[' {
		var list []string
		if err := json.Unmarshal(trimmed, &list); err != nil {
			return nil, newClientErr(ErrInvalidJSON, "embedding input must be a string or array of strings")
		}
		if len(list) == 0 {
			return nil, newClientErr(ErrMissingInput, "input array must not be empty")
		}
		if len(list) > MaxEmbeddingInputs {
			return nil, newClientErr(ErrTooManyInputs, "input array must contain at most 2048 items")
		}
		for i, item := range list {
			if item == "" {
				return nil, newClientErr(ErrMissingInput, fmt.Sprintf("input[%d] must not be empty", i))
			}
			if len(item) > MaxEmbeddingItemBytes {
				return nil, newClientErr(ErrInputTooLarge, fmt.Sprintf("input[%d] exceeds 8192 token limit", i))
			}
		}
		return list, nil
	}
	return nil, newClientErr(ErrInvalidJSON, "embedding input must be a string or array of strings")
}

// OpenAIEmbeddingResponseToCanon converts an OpenAI EmbeddingResponse into canon.
func OpenAIEmbeddingResponseToCanon(resp *dto.EmbeddingResponse) (*canon.EmbeddingResponse, error) {
	if resp == nil {
		return nil, newClientErr(ErrInvalidJSON, "nil embedding response")
	}
	out := &canon.EmbeddingResponse{
		Model:      resp.Model,
		Usage:      canon.Usage{InputTokens: resp.Usage.PromptTokens},
		Embeddings: make([]canon.EmbeddingVector, 0, len(resp.Data)),
	}
	for _, item := range resp.Data {
		vec := canon.EmbeddingVector{Index: item.Index}
		switch v := item.Embedding.(type) {
		case string:
			vec.Base64 = v
			floats, err := decodeFloat32Base64(v)
			if err == nil {
				vec.Embedding = floats
			}
		case []any:
			floats := make([]float64, len(v))
			for i, elem := range v {
				num, ok := elem.(float64)
				if !ok {
					return nil, newClientErr(ErrInvalidJSON, "non-numeric embedding value")
				}
				floats[i] = num
			}
			vec.Embedding = floats
		case []float64:
			vec.Embedding = append([]float64(nil), v...)
		default:
			raw, err := json.Marshal(item.Embedding)
			if err != nil {
				return nil, err
			}
			var floats []float64
			if err := json.Unmarshal(raw, &floats); err != nil {
				return nil, newClientErr(ErrInvalidJSON, "unsupported embedding payload")
			}
			vec.Embedding = floats
		}
		out.Embeddings = append(out.Embeddings, vec)
	}
	return out, nil
}

// RewriteOpenAIPassthrough performs minimal in-place JSON rewrites for the
// OpenAI->OpenAI passthrough fast path while preserving unknown vendor fields.
//
// When outputBudget is positive and the client did not already request an
// effective completion budget, it is written into the request's own budget
// dialect: max_completion_tokens when the request mentioned that field (even as
// null, because o-series models reject max_tokens), max_tokens otherwise. An
// explicit numeric budget is always left untouched.
func RewriteOpenAIPassthrough(raw []byte, upstreamModel string, isStream bool, outputBudget int) ([]byte, error) {
	out, err := sjson.SetBytes(raw, "model", upstreamModel)
	if err != nil {
		return nil, err
	}

	if outputBudget > 0 && !hasOpenAIOutputBudget(out) {
		field := "max_tokens"
		if gjson.GetBytes(out, "max_completion_tokens").Exists() {
			field = "max_completion_tokens"
		}
		out, err = sjson.SetBytes(out, field, outputBudget)
		if err != nil {
			return nil, err
		}
	}

	tools := gjson.GetBytes(out, "tools")
	if tools.IsArray() {
		idx := 0
		var setErr error
		tools.ForEach(func(_, item gjson.Result) bool {
			if item.Get("type").String() == "" {
				out, setErr = sjson.SetBytes(out, fmt.Sprintf("tools.%d.type", idx), "function")
				if setErr != nil {
					return false
				}
			}
			idx++
			return true
		})
		if setErr != nil {
			return nil, setErr
		}
	}

	if isStream {
		out, err = sjson.SetBytes(out, "stream_options.include_usage", true)
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

// hasOpenAIOutputBudget reports whether the request already carries an effective
// completion budget.
//
// Both max_tokens and max_completion_tokens count, and a JSON null is treated as
// absent because it means the client did not specify a value.
func hasOpenAIOutputBudget(raw []byte) bool {
	for _, field := range []string{"max_tokens", "max_completion_tokens"} {
		res := gjson.GetBytes(raw, field)
		if res.Exists() && res.Type == gjson.Number && res.Int() > 0 {
			return true
		}
	}
	return false
}

// OpenAIStreamState converts incremental OpenAI SSE chunks into a bracketed
// sequence of canonical stream events.
type OpenAIStreamState struct {
	started     bool
	messageID   string
	model       string
	nextBlock   int
	activeBlock int // -1 when no block is open
	activeKind  canon.BlockType
	toolBlocks  map[int]int // OpenAI tool_calls[].index -> canon block index
	hasToolCall bool
	stopReason  canon.StopReason
	usage       *canon.Usage
}

// NewOpenAIStreamState returns a fresh OpenAI stream converter state.
func NewOpenAIStreamState() *OpenAIStreamState {
	return &OpenAIStreamState{
		activeBlock: -1,
		toolBlocks:  make(map[int]int),
	}
}

// FinalUsage returns the latest usage reported in the stream, if any.
func (s *OpenAIStreamState) FinalUsage() *canon.Usage {
	return s.usage
}

// ChunkToCanon translates one OpenAI stream chunk into canonical stream events.
func (s *OpenAIStreamState) ChunkToCanon(chunk *dto.ChatStreamChunk) ([]canon.StreamEvent, error) {
	if chunk == nil {
		return nil, nil
	}
	if chunk.Error != nil {
		msg := chunk.Error.Message
		if msg == "" {
			msg = "upstream stream error"
		}
		return []canon.StreamEvent{{
			Type: canon.EventError,
			Err:  fmt.Errorf("%s", msg),
		}}, nil
	}

	var events []canon.StreamEvent
	if chunk.ID != "" {
		s.messageID = chunk.ID
	}
	if chunk.Model != "" {
		s.model = chunk.Model
	}
	if chunk.Usage != nil {
		u := canon.Usage{
			InputTokens:          chunk.Usage.PromptTokens,
			OutputTokens:         chunk.Usage.CompletionTokens,
			CacheReadInputTokens: chunk.Usage.CachedPromptTokens(),
		}
		s.usage = &u
	}

	if !s.started {
		s.started = true
		events = append(events, canon.StreamEvent{
			Type:      canon.EventMessageStart,
			MessageID: s.messageID,
			Model:     s.model,
			Usage:     s.usage,
		})
	}

	for _, ch := range chunk.Choices {
		if ch.Delta.ReasoningContent != nil && *ch.Delta.ReasoningContent != "" {
			events = append(events, s.ensureBlock(canon.BlockThinking, nil)...)
			events = append(events, canon.StreamEvent{
				Type:     canon.EventThinkingDelta,
				Index:    s.activeBlock,
				Thinking: *ch.Delta.ReasoningContent,
			})
		}

		if ch.Delta.Content != nil && *ch.Delta.Content != "" {
			events = append(events, s.ensureBlock(canon.BlockText, nil)...)
			events = append(events, canon.StreamEvent{
				Type:  canon.EventTextDelta,
				Index: s.activeBlock,
				Text:  *ch.Delta.Content,
			})
		}

		for i, tc := range ch.Delta.ToolCalls {
			s.hasToolCall = true
			oaIdx := i
			if tc.Index != nil {
				oaIdx = *tc.Index
			}
			blockIdx, exists := s.toolBlocks[oaIdx]
			if !exists {
				events = append(events, s.closeActiveBlock()...)
				blockIdx = s.nextBlock
				s.nextBlock++
				s.toolBlocks[oaIdx] = blockIdx
				s.activeBlock = blockIdx
				s.activeKind = canon.BlockToolUse
				callID := tc.ID
				if callID == "" {
					callID = fmt.Sprintf("call_%d_%s", oaIdx, tc.Function.Name)
				}
				events = append(events, canon.StreamEvent{
					Type:      canon.EventContentBlockStart,
					Index:     blockIdx,
					BlockType: canon.BlockToolUse,
					ToolCall: &canon.ToolCallDelta{
						ID:   callID,
						Name: tc.Function.Name,
					},
				})
			}
			if tc.Function.Arguments != "" {
				events = append(events, canon.StreamEvent{
					Type:  canon.EventToolCallDelta,
					Index: blockIdx,
					ToolCall: &canon.ToolCallDelta{
						ID:                tc.ID,
						Name:              tc.Function.Name,
						ArgumentsFragment: tc.Function.Arguments,
					},
				})
			}
		}

		if ch.FinishReason != nil && *ch.FinishReason != "" {
			events = append(events, s.closeActiveBlock()...)
			s.stopReason = mapOpenAIFinishReason(*ch.FinishReason, s.hasToolCall)
		}
	}
	return events, nil
}

// DoneToCanon emits the closing block/message events upon receiving [DONE].
func (s *OpenAIStreamState) DoneToCanon() []canon.StreamEvent {
	var events []canon.StreamEvent
	if !s.started {
		s.started = true
		events = append(events, canon.StreamEvent{
			Type:      canon.EventMessageStart,
			MessageID: s.messageID,
			Model:     s.model,
			Usage:     s.usage,
		})
	}
	events = append(events, s.closeActiveBlock()...)
	reason := s.stopReason
	if reason == "" {
		if s.hasToolCall {
			reason = canon.StopReasonToolUse
		} else {
			reason = canon.StopReasonStop
		}
	}
	events = append(events,
		canon.StreamEvent{
			Type:       canon.EventMessageDelta,
			StopReason: reason,
			Usage:      s.usage,
		},
		canon.StreamEvent{
			Type: canon.EventMessageStop,
		},
	)
	return events
}

func (s *OpenAIStreamState) ensureBlock(kind canon.BlockType, tc *canon.ToolCallDelta) []canon.StreamEvent {
	if s.activeBlock >= 0 && s.activeKind == kind {
		return nil
	}
	events := s.closeActiveBlock()
	idx := s.nextBlock
	s.nextBlock++
	s.activeBlock = idx
	s.activeKind = kind
	events = append(events, canon.StreamEvent{
		Type:      canon.EventContentBlockStart,
		Index:     idx,
		BlockType: kind,
		ToolCall:  tc,
	})
	return events
}

func (s *OpenAIStreamState) closeActiveBlock() []canon.StreamEvent {
	if s.activeBlock < 0 {
		return nil
	}
	ev := canon.StreamEvent{
		Type:  canon.EventContentBlockStop,
		Index: s.activeBlock,
	}
	s.activeBlock = -1
	s.activeKind = ""
	return []canon.StreamEvent{ev}
}
