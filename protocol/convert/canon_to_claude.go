package convert

import (
	"encoding/base64"
	"encoding/json"
	"fmt"

	"github.com/google/uuid"
	"github.com/samber/lo"

	"github.com/fishpond-studio/Weirgate/protocol/canon"
	"github.com/fishpond-studio/Weirgate/protocol/dto"
)

// CanonToClaudeRequest converts a canonical ChatRequest into an Anthropic ClaudeRequest.
func CanonToClaudeRequest(req *canon.ChatRequest, defaultMaxTokens int) (*dto.ClaudeRequest, error) {
	if req == nil {
		return nil, newClientErr(ErrInvalidJSON, "canon request is nil")
	}
	if req.Seed != nil {
		return nil, newUnsupportedParamErr("seed", "claude")
	}
	if req.PresencePenalty != nil {
		return nil, newUnsupportedParamErr("presence_penalty", "claude")
	}
	if req.FrequencyPenalty != nil {
		return nil, newUnsupportedParamErr("frequency_penalty", "claude")
	}
	if req.ResponseFormat != nil && req.ResponseFormat.Type != "" && req.ResponseFormat.Type != "text" {
		return nil, newUnsupportedParamErr("response_format", "claude")
	}

	maxTok := DefaultMaxTokens
	if defaultMaxTokens > 0 {
		maxTok = defaultMaxTokens
	}
	if req.MaxTokens != nil {
		maxTok = *req.MaxTokens
	}

	out := &dto.ClaudeRequest{
		Model:       req.Model,
		MaxTokens:   lo.ToPtr(maxTok),
		Temperature: req.Temperature,
		TopP:        req.TopP,
		TopK:        req.TopK,
		Stream:      req.Stream,
		Thinking:    req.Thinking,
	}
	if len(req.Stop) > 0 {
		out.StopSequences = append([]string(nil), req.Stop...)
	}

	if len(req.System) > 0 {
		sysRaw, err := marshalClaudeSystem(req.System)
		if err != nil {
			return nil, err
		}
		out.System = sysRaw
	}

	normalized := NormalizeClaudeCanonMessages(req.Messages)
	out.Messages = make([]dto.ClaudeMessage, 0, len(normalized))
	for _, m := range normalized {
		role := "user"
		if m.Role == canon.RoleAssistant {
			role = "assistant"
		}
		blocks, err := canonBlocksToClaude(m.Content)
		if err != nil {
			return nil, err
		}
		rawContent, err := marshalClaudeMessageBlocks(blocks)
		if err != nil {
			return nil, err
		}
		out.Messages = append(out.Messages, dto.ClaudeMessage{
			Role:    role,
			Content: rawContent,
		})
	}

	if len(req.Tools) > 0 {
		out.Tools = make([]dto.ClaudeTool, 0, len(req.Tools))
		for _, t := range req.Tools {
			schema := t.InputSchema
			if !isNonNullJSON(schema) {
				schema = json.RawMessage(`{"type":"object","properties":{}}`)
			}
			out.Tools = append(out.Tools, dto.ClaudeTool{
				Name:        t.Name,
				Description: t.Description,
				InputSchema: schema,
			})
		}
	}

	if req.ToolChoice != nil {
		tcRaw, err := marshalClaudeToolChoice(req.ToolChoice)
		if err != nil {
			return nil, err
		}
		out.ToolChoice = tcRaw
	}

	return out, nil
}

func marshalClaudeSystem(blocks []canon.ContentBlock) (json.RawMessage, error) {
	if len(blocks) == 1 && blocks[0].Type == canon.BlockText {
		return json.Marshal(blocks[0].Text)
	}
	cb, err := canonBlocksToClaude(blocks)
	if err != nil {
		return nil, err
	}
	return json.Marshal(cb)
}

func marshalClaudeMessageBlocks(blocks []dto.ClaudeContentBlock) (json.RawMessage, error) {
	if len(blocks) == 0 {
		return json.RawMessage(`""`), nil
	}
	if len(blocks) == 1 && blocks[0].Type == "text" && blocks[0].Text != nil {
		return json.Marshal(*blocks[0].Text)
	}
	return json.Marshal(blocks)
}

func canonBlocksToClaude(blocks []canon.ContentBlock) ([]dto.ClaudeContentBlock, error) {
	out := make([]dto.ClaudeContentBlock, 0, len(blocks))
	for i, b := range blocks {
		switch b.Type {
		case canon.BlockText:
			txt := b.Text
			out = append(out, dto.ClaudeContentBlock{
				Type: "text",
				Text: &txt,
			})
		case canon.BlockImage:
			if b.Image == nil {
				continue
			}
			var src *dto.ClaudeImageSource
			if len(b.Image.Data) > 0 {
				mt := b.Image.MediaType
				if mt == "" {
					mt = "image/png"
				}
				src = &dto.ClaudeImageSource{
					Type:      "base64",
					MediaType: mt,
					Data:      base64.StdEncoding.EncodeToString(b.Image.Data),
				}
			} else if b.Image.URL != "" {
				src = &dto.ClaudeImageSource{
					Type: "url",
					URL:  b.Image.URL,
				}
			}
			if src != nil {
				out = append(out, dto.ClaudeContentBlock{
					Type:   "image",
					Source: src,
				})
			}
		case canon.BlockToolUse:
			if b.ToolUse == nil {
				continue
			}
			id := b.ToolUse.ID
			if id == "" {
				id = fmt.Sprintf("toolu_%d_%s", i, b.ToolUse.Name)
			}
			out = append(out, dto.ClaudeContentBlock{
				Type:  "tool_use",
				ID:    id,
				Name:  b.ToolUse.Name,
				Input: ensureJSONObject(b.ToolUse.Input),
			})
		case canon.BlockToolResult:
			if b.ToolResult == nil {
				continue
			}
			nested, err := canonBlocksToClaude(b.ToolResult.Content)
			if err != nil {
				return nil, err
			}
			nestedRaw, err := marshalClaudeMessageBlocks(nested)
			if err != nil {
				return nil, err
			}
			out = append(out, dto.ClaudeContentBlock{
				Type:      "tool_result",
				ToolUseID: b.ToolResult.ToolUseID,
				Content:   nestedRaw,
				IsError:   b.ToolResult.IsError,
			})
		case canon.BlockThinking:
			if b.Thinking == nil {
				continue
			}
			th := b.Thinking.Text
			out = append(out, dto.ClaudeContentBlock{
				Type:      "thinking",
				Thinking:  &th,
				Signature: b.Thinking.Signature,
			})
		}
	}
	return out, nil
}

func marshalClaudeToolChoice(tc *canon.ToolChoice) (json.RawMessage, error) {
	switch tc.Mode {
	case canon.ToolChoiceAuto:
		return json.RawMessage(`{"type":"auto"}`), nil
	case canon.ToolChoiceRequired:
		return json.RawMessage(`{"type":"any"}`), nil
	case canon.ToolChoiceNone:
		return json.RawMessage(`{"type":"none"}`), nil
	case canon.ToolChoiceSpecific:
		return json.Marshal(map[string]string{
			"type": "tool",
			"name": tc.Name,
		})
	default:
		return nil, newClientErr(ErrUnsupportedParameter, fmt.Sprintf("unsupported tool_choice mode %q", tc.Mode))
	}
}

// CanonToClaudeResponse converts a canonical ChatResponse into Anthropic format.
func CanonToClaudeResponse(resp *canon.ChatResponse, publicModel string) (*dto.ClaudeResponse, error) {
	if resp == nil {
		return nil, newClientErr(ErrInvalidJSON, "nil canon response")
	}
	id := resp.ID
	if id == "" {
		id = "msg_" + uuid.NewString()
	}
	model := publicModel
	if model == "" {
		model = resp.Model
	}
	blocks, err := canonBlocksToClaude(resp.Content)
	if err != nil {
		return nil, err
	}
	if blocks == nil {
		blocks = []dto.ClaudeContentBlock{}
	}
	stop := mapCanonStopToClaude(resp.StopReason)
	return &dto.ClaudeResponse{
		ID:           id,
		Type:         "message",
		Role:         "assistant",
		Model:        model,
		Content:      blocks,
		StopReason:   &stop,
		StopSequence: resp.StopSequence,
		Usage: dto.ClaudeUsage{
			InputTokens:              resp.Usage.InputTokens,
			OutputTokens:             resp.Usage.OutputTokens,
			CacheReadInputTokens:     resp.Usage.CacheReadInputTokens,
			CacheCreationInputTokens: resp.Usage.CacheCreationInputTokens,
		},
	}, nil
}

func mapCanonStopToClaude(reason canon.StopReason) string {
	switch reason {
	case canon.StopReasonLength:
		return "max_tokens"
	case canon.StopReasonToolUse:
		return "tool_use"
	case canon.StopReasonContentFilter:
		return "refusal"
	default:
		return "end_turn"
	}
}

// ClaudeStreamRenderer renders canonical stream events into Anthropic SSE frames.
//
// It guarantees strict event ordering: message_start -> paired content_block_start /
// content_block_delta / content_block_stop -> message_delta -> message_stop.
type ClaudeStreamRenderer struct {
	id         string
	model      string
	started    bool
	nextOutIdx int
	indexMap   map[int]int  // canon index -> Claude block index
	openBlocks map[int]bool // Claude block index -> open
	activeText int          // open implicit text block Claude index, or -1
}

// NewClaudeStreamRenderer constructs a StreamRenderer for Anthropic clients.
func NewClaudeStreamRenderer(publicModel string) *ClaudeStreamRenderer {
	return &ClaudeStreamRenderer{
		model:      publicModel,
		indexMap:   make(map[int]int),
		openBlocks: make(map[int]bool),
		activeText: -1,
	}
}

// Render implements StreamRenderer.
func (r *ClaudeStreamRenderer) Render(evt canon.StreamEvent) ([]byte, bool, error) {
	var buf []byte

	switch evt.Type {
	case canon.EventMessageStart:
		if r.started {
			return nil, false, nil
		}
		if evt.MessageID != "" {
			r.id = evt.MessageID
		}
		if r.id == "" {
			r.id = "msg_" + uuid.NewString()
		}
		if r.model == "" && evt.Model != "" {
			r.model = evt.Model
		}
		var usage dto.ClaudeUsage
		if evt.Usage != nil {
			usage = dto.ClaudeUsage{
				InputTokens:              evt.Usage.InputTokens,
				OutputTokens:             evt.Usage.OutputTokens,
				CacheReadInputTokens:     evt.Usage.CacheReadInputTokens,
				CacheCreationInputTokens: evt.Usage.CacheCreationInputTokens,
			}
		}
		r.started = true
		return encodeClaudeSSE("message_start", dto.ClaudeStreamEvent{
			Type: "message_start",
			Message: &dto.ClaudeResponse{
				ID:      r.id,
				Type:    "message",
				Role:    "assistant",
				Model:   r.model,
				Content: []dto.ClaudeContentBlock{},
				Usage:   usage,
			},
		})

	case canon.EventContentBlockStart:
		prefix, err := r.ensureStarted()
		if err != nil {
			return nil, false, err
		}
		buf = append(buf, prefix...)

		outIdx := r.nextOutIdx
		r.nextOutIdx++
		r.indexMap[evt.Index] = outIdx
		r.openBlocks[outIdx] = true

		var block dto.ClaudeContentBlock
		switch evt.BlockType {
		case canon.BlockToolUse:
			callID := ""
			callName := ""
			if evt.ToolCall != nil {
				callID = evt.ToolCall.ID
				callName = evt.ToolCall.Name
			}
			if callID == "" {
				callID = fmt.Sprintf("toolu_%d_%s", outIdx, callName)
			}
			block = dto.ClaudeContentBlock{
				Type:  "tool_use",
				ID:    callID,
				Name:  callName,
				Input: json.RawMessage(`{}`),
			}
		case canon.BlockThinking:
			empty := ""
			block = dto.ClaudeContentBlock{
				Type:     "thinking",
				Thinking: &empty,
			}
		default:
			empty := ""
			block = dto.ClaudeContentBlock{
				Type: "text",
				Text: &empty,
			}
			r.activeText = outIdx
		}
		frame, _, err := encodeClaudeSSE("content_block_start", dto.ClaudeStreamEvent{
			Type:         "content_block_start",
			Index:        lo.ToPtr(outIdx),
			ContentBlock: &block,
		})
		if err != nil {
			return nil, false, err
		}
		buf = append(buf, frame...)
		return buf, false, nil

	case canon.EventTextDelta:
		if evt.Text == "" {
			return nil, false, nil
		}
		prefix, err := r.ensureStarted()
		if err != nil {
			return nil, false, err
		}
		buf = append(buf, prefix...)

		outIdx, ok := r.indexMap[evt.Index]
		if !ok || !r.openBlocks[outIdx] {
			outIdx = r.nextOutIdx
			r.nextOutIdx++
			r.indexMap[evt.Index] = outIdx
			r.openBlocks[outIdx] = true
			r.activeText = outIdx
			empty := ""
			startFrame, _, err := encodeClaudeSSE("content_block_start", dto.ClaudeStreamEvent{
				Type:         "content_block_start",
				Index:        lo.ToPtr(outIdx),
				ContentBlock: &dto.ClaudeContentBlock{Type: "text", Text: &empty},
			})
			if err != nil {
				return nil, false, err
			}
			buf = append(buf, startFrame...)
		}
		txt := evt.Text
		deltaFrame, _, err := encodeClaudeSSE("content_block_delta", dto.ClaudeStreamEvent{
			Type:  "content_block_delta",
			Index: lo.ToPtr(outIdx),
			Delta: &dto.ClaudeStreamDelta{Type: "text_delta", Text: &txt},
		})
		if err != nil {
			return nil, false, err
		}
		buf = append(buf, deltaFrame...)
		return buf, false, nil

	case canon.EventToolCallDelta:
		if evt.ToolCall == nil {
			return nil, false, nil
		}
		prefix, err := r.ensureStarted()
		if err != nil {
			return nil, false, err
		}
		buf = append(buf, prefix...)

		outIdx, ok := r.indexMap[evt.Index]
		if !ok || !r.openBlocks[outIdx] {
			outIdx = r.nextOutIdx
			r.nextOutIdx++
			r.indexMap[evt.Index] = outIdx
			r.openBlocks[outIdx] = true
			callID := evt.ToolCall.ID
			if callID == "" {
				callID = fmt.Sprintf("toolu_%d_%s", outIdx, evt.ToolCall.Name)
			}
			startFrame, _, err := encodeClaudeSSE("content_block_start", dto.ClaudeStreamEvent{
				Type:  "content_block_start",
				Index: lo.ToPtr(outIdx),
				ContentBlock: &dto.ClaudeContentBlock{
					Type:  "tool_use",
					ID:    callID,
					Name:  evt.ToolCall.Name,
					Input: json.RawMessage(`{}`),
				},
			})
			if err != nil {
				return nil, false, err
			}
			buf = append(buf, startFrame...)
		}
		if evt.ToolCall.ArgumentsFragment != "" {
			frag := evt.ToolCall.ArgumentsFragment
			deltaFrame, _, err := encodeClaudeSSE("content_block_delta", dto.ClaudeStreamEvent{
				Type:  "content_block_delta",
				Index: lo.ToPtr(outIdx),
				Delta: &dto.ClaudeStreamDelta{Type: "input_json_delta", PartialJSON: &frag},
			})
			if err != nil {
				return nil, false, err
			}
			buf = append(buf, deltaFrame...)
		}
		return buf, false, nil

	case canon.EventThinkingDelta:
		prefix, err := r.ensureStarted()
		if err != nil {
			return nil, false, err
		}
		buf = append(buf, prefix...)

		outIdx, ok := r.indexMap[evt.Index]
		if !ok || !r.openBlocks[outIdx] {
			outIdx = r.nextOutIdx
			r.nextOutIdx++
			r.indexMap[evt.Index] = outIdx
			r.openBlocks[outIdx] = true
			empty := ""
			startFrame, _, err := encodeClaudeSSE("content_block_start", dto.ClaudeStreamEvent{
				Type:         "content_block_start",
				Index:        lo.ToPtr(outIdx),
				ContentBlock: &dto.ClaudeContentBlock{Type: "thinking", Thinking: &empty},
			})
			if err != nil {
				return nil, false, err
			}
			buf = append(buf, startFrame...)
		}
		if evt.Thinking != "" {
			th := evt.Thinking
			deltaFrame, _, err := encodeClaudeSSE("content_block_delta", dto.ClaudeStreamEvent{
				Type:  "content_block_delta",
				Index: lo.ToPtr(outIdx),
				Delta: &dto.ClaudeStreamDelta{Type: "thinking_delta", Thinking: &th},
			})
			if err != nil {
				return nil, false, err
			}
			buf = append(buf, deltaFrame...)
		}
		if evt.Signature != "" {
			sig := evt.Signature
			sigFrame, _, err := encodeClaudeSSE("content_block_delta", dto.ClaudeStreamEvent{
				Type:  "content_block_delta",
				Index: lo.ToPtr(outIdx),
				Delta: &dto.ClaudeStreamDelta{Type: "signature_delta", Signature: &sig},
			})
			if err != nil {
				return nil, false, err
			}
			buf = append(buf, sigFrame...)
		}
		return buf, false, nil

	case canon.EventContentBlockStop:
		outIdx, ok := r.indexMap[evt.Index]
		if !ok || !r.openBlocks[outIdx] {
			return nil, false, nil
		}
		delete(r.openBlocks, outIdx)
		if r.activeText == outIdx {
			r.activeText = -1
		}
		return encodeClaudeSSE("content_block_stop", dto.ClaudeStreamEvent{
			Type:  "content_block_stop",
			Index: lo.ToPtr(outIdx),
		})

	case canon.EventMessageDelta:
		prefix, err := r.ensureStarted()
		if err != nil {
			return nil, false, err
		}
		buf = append(buf, prefix...)
		closeFrames, err := r.closeAllOpenBlocks()
		if err != nil {
			return nil, false, err
		}
		buf = append(buf, closeFrames...)

		stop := mapCanonStopToClaude(evt.StopReason)
		outTokens := 0
		if evt.Usage != nil {
			outTokens = evt.Usage.OutputTokens
		}
		frame, _, err := encodeClaudeSSE("message_delta", dto.ClaudeStreamEvent{
			Type: "message_delta",
			Delta: &dto.ClaudeStreamDelta{
				StopReason:   &stop,
				StopSequence: evt.StopSequence,
			},
			Usage: &dto.ClaudeDeltaUsage{OutputTokens: outTokens},
		})
		if err != nil {
			return nil, false, err
		}
		buf = append(buf, frame...)
		return buf, false, nil

	case canon.EventMessageStop:
		prefix, err := r.ensureStarted()
		if err != nil {
			return nil, false, err
		}
		buf = append(buf, prefix...)
		closeFrames, err := r.closeAllOpenBlocks()
		if err != nil {
			return nil, false, err
		}
		buf = append(buf, closeFrames...)
		frame, _, err := encodeClaudeSSE("message_stop", dto.ClaudeStreamEvent{Type: "message_stop"})
		if err != nil {
			return nil, false, err
		}
		buf = append(buf, frame...)
		return buf, true, nil

	case canon.EventPing:
		return encodeClaudeSSE("ping", dto.ClaudeStreamEvent{Type: "ping"})

	case canon.EventError:
		errFrame, _, _ := encodeClaudeSSE("error", dto.ClaudeStreamEvent{
			Type: "error",
			Error: &dto.ClaudeErrorDetail{
				Type:    "api_error",
				Message: "upstream stream interrupted",
			},
		})
		cause := evt.Err
		if cause == nil {
			cause = fmt.Errorf("upstream stream interrupted")
		}
		return errFrame, false, cause
	}
	return nil, false, nil
}

func (r *ClaudeStreamRenderer) ensureStarted() ([]byte, error) {
	if r.started {
		return nil, nil
	}
	if r.id == "" {
		r.id = "msg_" + uuid.NewString()
	}
	r.started = true
	frame, _, err := encodeClaudeSSE("message_start", dto.ClaudeStreamEvent{
		Type: "message_start",
		Message: &dto.ClaudeResponse{
			ID:      r.id,
			Type:    "message",
			Role:    "assistant",
			Model:   r.model,
			Content: []dto.ClaudeContentBlock{},
		},
	})
	return frame, err
}

func (r *ClaudeStreamRenderer) closeAllOpenBlocks() ([]byte, error) {
	var buf []byte
	for idx := 0; idx < r.nextOutIdx; idx++ {
		if !r.openBlocks[idx] {
			continue
		}
		delete(r.openBlocks, idx)
		frame, _, err := encodeClaudeSSE("content_block_stop", dto.ClaudeStreamEvent{
			Type:  "content_block_stop",
			Index: lo.ToPtr(idx),
		})
		if err != nil {
			return nil, err
		}
		buf = append(buf, frame...)
	}
	r.activeText = -1
	return buf, nil
}

func encodeClaudeSSE(eventName string, payload any) ([]byte, bool, error) {
	b, err := json.Marshal(payload)
	if err != nil {
		return nil, false, err
	}
	out := make([]byte, 0, len(eventName)+len(b)+16)
	out = append(out, "event: "...)
	out = append(out, eventName...)
	out = append(out, "\ndata: "...)
	out = append(out, b...)
	out = append(out, "\n\n"...)
	return out, false, nil
}
