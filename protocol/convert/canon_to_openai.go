package convert

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/samber/lo"

	"github.com/fishpond-studio/Weirgate/protocol/canon"
	"github.com/fishpond-studio/Weirgate/protocol/dto"
)

// CanonToOpenAIChatRequest converts a canonical ChatRequest into an OpenAI ChatRequest.
func CanonToOpenAIChatRequest(req *canon.ChatRequest) (*dto.ChatRequest, error) {
	if req == nil {
		return nil, newClientErr(ErrInvalidJSON, "canon request is nil")
	}
	if req.TopK != nil {
		return nil, newUnsupportedParamErr("top_k", "openai")
	}
	if isNonNullJSON(req.Thinking) {
		return nil, newUnsupportedParamErr("thinking", "openai")
	}

	out := &dto.ChatRequest{
		Model:            req.Model,
		MaxTokens:        req.MaxTokens,
		Temperature:      req.Temperature,
		TopP:             req.TopP,
		Seed:             req.Seed,
		PresencePenalty:  req.PresencePenalty,
		FrequencyPenalty: req.FrequencyPenalty,
		User:             req.User,
		Stream:           req.Stream,
		ReasoningEffort:  req.ReasoningEffort,
	}
	if len(req.Stop) > 0 {
		out.Stop = append(dto.OpenAIStop(nil), req.Stop...)
	}
	if req.Stream {
		out.StreamOptions = &dto.OpenAIStreamOptions{IncludeUsage: lo.ToPtr(true)}
	}
	if req.ResponseFormat != nil && req.ResponseFormat.Type != "" {
		out.ResponseFormat = &dto.OpenAIResponseFormat{
			Type:       req.ResponseFormat.Type,
			JSONSchema: req.ResponseFormat.JSONSchema,
		}
	}

	if len(req.System) > 0 {
		sysContent, err := marshalOpenAIContentBlocks(req.System)
		if err != nil {
			return nil, err
		}
		out.Messages = append(out.Messages, dto.OpenAIMessage{
			Role:    "system",
			Content: sysContent,
		})
	}

	for _, m := range req.Messages {
		switch m.Role {
		case canon.RoleUser:
			var regular []canon.ContentBlock
			for _, blk := range m.Content {
				if blk.Type == canon.BlockToolResult && blk.ToolResult != nil {
					if len(regular) > 0 {
						raw, err := marshalOpenAIContentBlocks(regular)
						if err != nil {
							return nil, err
						}
						out.Messages = append(out.Messages, dto.OpenAIMessage{Role: "user", Content: raw})
						regular = nil
					}
					toolMsg, err := canonToolResultToOpenAIMessage(blk.ToolResult)
					if err != nil {
						return nil, err
					}
					out.Messages = append(out.Messages, toolMsg)
				} else {
					regular = append(regular, blk)
				}
			}
			if len(regular) > 0 || len(m.Content) == 0 {
				raw, err := marshalOpenAIContentBlocks(regular)
				if err != nil {
					return nil, err
				}
				out.Messages = append(out.Messages, dto.OpenAIMessage{Role: "user", Content: raw})
			}

		case canon.RoleAssistant:
			msg, err := canonAssistantToOpenAIMessage(m.Content)
			if err != nil {
				return nil, err
			}
			out.Messages = append(out.Messages, msg)

		case canon.RoleTool:
			for _, blk := range m.Content {
				if blk.Type == canon.BlockToolResult && blk.ToolResult != nil {
					toolMsg, err := canonToolResultToOpenAIMessage(blk.ToolResult)
					if err != nil {
						return nil, err
					}
					out.Messages = append(out.Messages, toolMsg)
				}
			}
		}
	}

	if len(req.Tools) > 0 {
		out.Tools = make([]dto.OpenAITool, 0, len(req.Tools))
		for _, t := range req.Tools {
			schema := t.InputSchema
			if !isNonNullJSON(schema) {
				schema = json.RawMessage(`{"type":"object","properties":{}}`)
			}
			out.Tools = append(out.Tools, dto.OpenAITool{
				Type: "function",
				Function: dto.OpenAIFunction{
					Name:        t.Name,
					Description: t.Description,
					Parameters:  schema,
				},
			})
		}
	}

	if req.ToolChoice != nil {
		tcRaw, err := marshalOpenAIToolChoice(req.ToolChoice)
		if err != nil {
			return nil, err
		}
		out.ToolChoice = tcRaw
	}

	return out, nil
}

func marshalOpenAIContentBlocks(blocks []canon.ContentBlock) (json.RawMessage, error) {
	if len(blocks) == 0 {
		return json.RawMessage(`""`), nil
	}
	if len(blocks) == 1 && blocks[0].Type == canon.BlockText {
		return json.Marshal(blocks[0].Text)
	}
	parts := make([]dto.OpenAIContentPart, 0, len(blocks))
	for _, b := range blocks {
		switch b.Type {
		case canon.BlockText:
			parts = append(parts, dto.OpenAIContentPart{Type: "text", Text: b.Text})
		case canon.BlockImage:
			if b.Image != nil {
				parts = append(parts, dto.OpenAIContentPart{
					Type:     "image_url",
					ImageURL: &dto.OpenAIImageURL{URL: formatImageDataURI(b.Image)},
				})
			}
		}
	}
	return json.Marshal(parts)
}

func canonToolResultToOpenAIMessage(tr *canon.ToolResult) (dto.OpenAIMessage, error) {
	var texts []string
	for _, b := range tr.Content {
		if b.Type == canon.BlockText {
			texts = append(texts, b.Text)
		}
	}
	joined := strings.Join(texts, "\n")
	raw, err := json.Marshal(joined)
	if err != nil {
		return dto.OpenAIMessage{}, err
	}
	return dto.OpenAIMessage{
		Role:       "tool",
		ToolCallID: tr.ToolUseID,
		Name:       tr.Name,
		Content:    raw,
	}, nil
}

func canonAssistantToOpenAIMessage(blocks []canon.ContentBlock) (dto.OpenAIMessage, error) {
	var texts []string
	var calls []dto.OpenAIToolCall
	for i, b := range blocks {
		switch b.Type {
		case canon.BlockText:
			texts = append(texts, b.Text)
		case canon.BlockToolUse:
			if b.ToolUse == nil {
				continue
			}
			id := b.ToolUse.ID
			if id == "" {
				id = fmt.Sprintf("call_%d_%s", i, b.ToolUse.Name)
			}
			args := string(ensureJSONObject(b.ToolUse.Input))
			calls = append(calls, dto.OpenAIToolCall{
				ID:   id,
				Type: "function",
				Function: dto.OpenAIFunctionCall{
					Name:      b.ToolUse.Name,
					Arguments: args,
				},
			})
		}
	}

	msg := dto.OpenAIMessage{
		Role:      "assistant",
		ToolCalls: calls,
	}
	switch {
	case len(texts) > 0:
		raw, err := json.Marshal(strings.Join(texts, ""))
		if err != nil {
			return dto.OpenAIMessage{}, err
		}
		msg.Content = raw
	case len(calls) > 0:
		msg.Content = json.RawMessage(`null`)
	default:
		msg.Content = json.RawMessage(`""`)
	}
	return msg, nil
}

func marshalOpenAIToolChoice(tc *canon.ToolChoice) (json.RawMessage, error) {
	switch tc.Mode {
	case canon.ToolChoiceAuto:
		return json.RawMessage(`"auto"`), nil
	case canon.ToolChoiceNone:
		return json.RawMessage(`"none"`), nil
	case canon.ToolChoiceRequired:
		return json.RawMessage(`"required"`), nil
	case canon.ToolChoiceSpecific:
		return json.Marshal(map[string]any{
			"type":     "function",
			"function": map[string]string{"name": tc.Name},
		})
	default:
		return nil, newClientErr(ErrUnsupportedParameter, fmt.Sprintf("unsupported tool_choice mode %q", tc.Mode))
	}
}

// CanonToOpenAIChatResponse converts a canonical ChatResponse into OpenAI format.
func CanonToOpenAIChatResponse(resp *canon.ChatResponse, publicModel string) (*dto.ChatResponse, error) {
	if resp == nil {
		return nil, newClientErr(ErrInvalidJSON, "nil canon response")
	}
	id := resp.ID
	if id == "" {
		id = "chatcmpl-" + uuid.NewString()
	}
	model := publicModel
	if model == "" {
		model = resp.Model
	}

	assistantMsg, err := canonAssistantToOpenAIMessage(resp.Content)
	if err != nil {
		return nil, err
	}

	return &dto.ChatResponse{
		ID:     id,
		Object: "chat.completion",
		Model:  model,
		Choices: []dto.OpenAIChoice{{
			Index:        0,
			Message:      assistantMsg,
			FinishReason: mapCanonStopToOpenAI(resp.StopReason),
		}},
		Usage: &dto.OpenAIUsage{
			PromptTokens:     resp.Usage.InputTokens,
			CompletionTokens: resp.Usage.OutputTokens,
			TotalTokens:      resp.Usage.TotalTokens(),
		},
	}, nil
}

func mapCanonStopToOpenAI(reason canon.StopReason) string {
	switch reason {
	case canon.StopReasonLength:
		return "length"
	case canon.StopReasonToolUse:
		return "tool_calls"
	case canon.StopReasonContentFilter:
		return "content_filter"
	default:
		return "stop"
	}
}

// CanonToOpenAIEmbeddingRequest converts a canonical EmbeddingRequest into OpenAI format.
func CanonToOpenAIEmbeddingRequest(req *canon.EmbeddingRequest) (*dto.EmbeddingRequest, error) {
	if req == nil {
		return nil, newClientErr(ErrInvalidJSON, "nil canon embedding request")
	}
	var inputRaw json.RawMessage
	var err error
	if len(req.Inputs) == 1 {
		inputRaw, err = json.Marshal(req.Inputs[0])
	} else {
		inputRaw, err = json.Marshal(req.Inputs)
	}
	if err != nil {
		return nil, err
	}
	return &dto.EmbeddingRequest{
		Model:          req.Model,
		Input:          inputRaw,
		EncodingFormat: req.EncodingFormat,
	}, nil
}

// CanonToOpenAIEmbeddingResponse renders a canonical EmbeddingResponse as OpenAI format.
func CanonToOpenAIEmbeddingResponse(resp *canon.EmbeddingResponse, publicModel, encodingFormat string) (*dto.EmbeddingResponse, error) {
	if resp == nil {
		return nil, newClientErr(ErrInvalidJSON, "nil canon embedding response")
	}
	model := publicModel
	if model == "" {
		model = resp.Model
	}
	data := make([]dto.EmbeddingData, 0, len(resp.Embeddings))
	for _, vec := range resp.Embeddings {
		item := dto.EmbeddingData{
			Object: "embedding",
			Index:  vec.Index,
		}
		if encodingFormat == "base64" {
			if vec.Base64 != "" {
				item.Embedding = vec.Base64
			} else {
				item.Embedding = encodeFloat32Base64(vec.Embedding)
			}
		} else {
			floats := vec.Embedding
			if floats == nil {
				floats = []float64{}
			}
			item.Embedding = floats
		}
		data = append(data, item)
	}
	return &dto.EmbeddingResponse{
		Object: "list",
		Data:   data,
		Model:  model,
		Usage: dto.OpenAIUsage{
			PromptTokens: resp.Usage.InputTokens,
			TotalTokens:  resp.Usage.InputTokens,
		},
	}, nil
}

// OpenAIStreamRenderer renders canonical stream events as OpenAI SSE chunks.
type OpenAIStreamRenderer struct {
	id           string
	model        string
	sentRole     bool
	nextToolSlot int
	toolSlots    map[int]int // canon block index -> OpenAI tool_calls[].index
	inputTokens  int
	outputTokens int
	hasUsage     bool
}

// NewOpenAIStreamRenderer constructs a StreamRenderer for OpenAI clients.
func NewOpenAIStreamRenderer(publicModel string) *OpenAIStreamRenderer {
	return &OpenAIStreamRenderer{
		model:     publicModel,
		toolSlots: make(map[int]int),
	}
}

// Render implements StreamRenderer.
func (r *OpenAIStreamRenderer) Render(evt canon.StreamEvent) ([]byte, bool, error) {
	switch evt.Type {
	case canon.EventMessageStart:
		if evt.MessageID != "" {
			r.id = evt.MessageID
		}
		if r.id == "" {
			r.id = "chatcmpl-" + uuid.NewString()
		}
		if r.model == "" && evt.Model != "" {
			r.model = evt.Model
		}
		if evt.Usage != nil {
			r.inputTokens = evt.Usage.InputTokens
			if evt.Usage.OutputTokens > 0 {
				r.outputTokens = evt.Usage.OutputTokens
			}
			r.hasUsage = true
		}
		r.sentRole = true
		return r.encodeChunk(dto.ChatStreamChunk{
			ID:     r.id,
			Object: "chat.completion.chunk",
			Model:  r.model,
			Choices: []dto.OpenAIStreamChoice{{
				Index: 0,
				Delta: dto.OpenAIStreamDelta{Role: "assistant"},
			}},
		})

	case canon.EventContentBlockStart:
		r.ensureIdentity()
		if evt.BlockType == canon.BlockToolUse && evt.ToolCall != nil {
			slot := r.slotFor(evt.Index)
			callID := evt.ToolCall.ID
			if callID == "" {
				callID = fmt.Sprintf("call_%d_%s", slot, evt.ToolCall.Name)
			}
			return r.encodeChunk(dto.ChatStreamChunk{
				ID:     r.id,
				Object: "chat.completion.chunk",
				Model:  r.model,
				Choices: []dto.OpenAIStreamChoice{{
					Index: 0,
					Delta: dto.OpenAIStreamDelta{
						ToolCalls: []dto.OpenAIToolCall{{
							Index: lo.ToPtr(slot),
							ID:    callID,
							Type:  "function",
							Function: dto.OpenAIFunctionCall{
								Name:      evt.ToolCall.Name,
								Arguments: evt.ToolCall.ArgumentsFragment,
							},
						}},
					},
				}},
			})
		}
		return nil, false, nil

	case canon.EventTextDelta:
		if evt.Text == "" {
			return nil, false, nil
		}
		r.ensureIdentity()
		text := evt.Text
		return r.encodeChunk(dto.ChatStreamChunk{
			ID:     r.id,
			Object: "chat.completion.chunk",
			Model:  r.model,
			Choices: []dto.OpenAIStreamChoice{{
				Index: 0,
				Delta: dto.OpenAIStreamDelta{Content: &text},
			}},
		})

	case canon.EventToolCallDelta:
		if evt.ToolCall == nil {
			return nil, false, nil
		}
		r.ensureIdentity()
		slot, existed := r.toolSlots[evt.Index]
		if !existed {
			slot = r.slotFor(evt.Index)
		}
		tc := dto.OpenAIToolCall{
			Index: lo.ToPtr(slot),
			Function: dto.OpenAIFunctionCall{
				Arguments: evt.ToolCall.ArgumentsFragment,
			},
		}
		if !existed {
			tc.ID = evt.ToolCall.ID
			tc.Type = "function"
			tc.Function.Name = evt.ToolCall.Name
		}
		return r.encodeChunk(dto.ChatStreamChunk{
			ID:     r.id,
			Object: "chat.completion.chunk",
			Model:  r.model,
			Choices: []dto.OpenAIStreamChoice{{
				Index: 0,
				Delta: dto.OpenAIStreamDelta{ToolCalls: []dto.OpenAIToolCall{tc}},
			}},
		})

	case canon.EventThinkingDelta, canon.EventContentBlockStop, canon.EventPing:
		return nil, false, nil

	case canon.EventMessageDelta:
		r.ensureIdentity()
		if evt.Usage != nil {
			if evt.Usage.InputTokens > 0 {
				r.inputTokens = evt.Usage.InputTokens
			}
			if evt.Usage.OutputTokens > 0 {
				r.outputTokens = evt.Usage.OutputTokens
			}
			r.hasUsage = true
		}
		finish := mapCanonStopToOpenAI(evt.StopReason)
		chunk := dto.ChatStreamChunk{
			ID:     r.id,
			Object: "chat.completion.chunk",
			Model:  r.model,
			Choices: []dto.OpenAIStreamChoice{{
				Index:        0,
				Delta:        dto.OpenAIStreamDelta{},
				FinishReason: &finish,
			}},
		}
		if r.hasUsage {
			chunk.Usage = &dto.OpenAIUsage{
				PromptTokens:     r.inputTokens,
				CompletionTokens: r.outputTokens,
				TotalTokens:      r.inputTokens + r.outputTokens,
			}
		}
		return r.encodeChunk(chunk)

	case canon.EventMessageStop:
		return []byte("data: [DONE]\n\n"), true, nil

	case canon.EventError:
		if evt.Err != nil {
			return nil, false, evt.Err
		}
		return nil, false, fmt.Errorf("upstream stream error")
	}
	return nil, false, nil
}

func (r *OpenAIStreamRenderer) ensureIdentity() {
	if r.id == "" {
		r.id = "chatcmpl-" + uuid.NewString()
	}
}

func (r *OpenAIStreamRenderer) slotFor(canonIdx int) int {
	if s, ok := r.toolSlots[canonIdx]; ok {
		return s
	}
	s := r.nextToolSlot
	r.nextToolSlot++
	r.toolSlots[canonIdx] = s
	return s
}

func (r *OpenAIStreamRenderer) encodeChunk(chunk dto.ChatStreamChunk) ([]byte, bool, error) {
	b, err := json.Marshal(chunk)
	if err != nil {
		return nil, false, err
	}
	out := make([]byte, 0, len(b)+8)
	out = append(out, "data: "...)
	out = append(out, b...)
	out = append(out, "\n\n"...)
	return out, false, nil
}
