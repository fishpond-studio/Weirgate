package convert

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/fishpond-studio/Weirgate/protocol/canon"
	"github.com/fishpond-studio/Weirgate/protocol/dto"
)

// GeminiRequestToCanon converts a GeminiRequest into canonical form.
func GeminiRequestToCanon(req *dto.GeminiRequest, model string) (*canon.ChatRequest, error) {
	if req == nil {
		return nil, newClientErr(ErrInvalidJSON, "gemini request is nil")
	}

	out := &canon.ChatRequest{
		Model: model,
	}
	if req.GenerationConfig != nil {
		out.Temperature = req.GenerationConfig.Temperature
		out.TopP = req.GenerationConfig.TopP
		out.TopK = req.GenerationConfig.TopK
		out.MaxTokens = req.GenerationConfig.MaxOutputTokens
		if len(req.GenerationConfig.StopSequences) > 0 {
			out.Stop = append([]string(nil), req.GenerationConfig.StopSequences...)
		}
	}

	if req.SystemInstruction != nil {
		sysBlocks, err := geminiPartsToCanonBlocks(req.SystemInstruction.Parts)
		if err != nil {
			return nil, err
		}
		out.System = sysBlocks
	}

	for _, c := range req.Contents {
		blocks, err := geminiPartsToCanonBlocks(c.Parts)
		if err != nil {
			return nil, err
		}
		role := canon.RoleUser
		if c.Role == "model" {
			role = canon.RoleAssistant
		} else if allToolResults(blocks) {
			role = canon.RoleTool
		}
		out.Messages = append(out.Messages, canon.Message{
			Role:    role,
			Content: blocks,
		})
	}

	for _, gt := range req.Tools {
		for _, fd := range gt.FunctionDeclarations {
			schema := fd.Parameters
			if !isNonNullJSON(schema) {
				schema = json.RawMessage(`{"type":"object","properties":{}}`)
			}
			out.Tools = append(out.Tools, canon.Tool{
				Name:        fd.Name,
				Description: fd.Description,
				InputSchema: schema,
			})
		}
	}

	if req.ToolConfig != nil && req.ToolConfig.FunctionCallingConfig != nil {
		fcc := req.ToolConfig.FunctionCallingConfig
		switch strings.ToUpper(fcc.Mode) {
		case "AUTO":
			out.ToolChoice = &canon.ToolChoice{Mode: canon.ToolChoiceAuto}
		case "NONE":
			out.ToolChoice = &canon.ToolChoice{Mode: canon.ToolChoiceNone}
		case "ANY":
			if len(fcc.AllowedFunctionNames) == 1 {
				out.ToolChoice = &canon.ToolChoice{
					Mode: canon.ToolChoiceSpecific,
					Name: fcc.AllowedFunctionNames[0],
				}
			} else {
				out.ToolChoice = &canon.ToolChoice{Mode: canon.ToolChoiceRequired}
			}
		}
	}

	return out, nil
}

func allToolResults(blocks []canon.ContentBlock) bool {
	if len(blocks) == 0 {
		return false
	}
	for _, b := range blocks {
		if b.Type != canon.BlockToolResult {
			return false
		}
	}
	return true
}

func geminiPartsToCanonBlocks(parts []dto.GeminiPart) ([]canon.ContentBlock, error) {
	out := make([]canon.ContentBlock, 0, len(parts))
	callIdx := 0
	for _, p := range parts {
		switch {
		case p.Text != nil:
			if p.Thought {
				out = append(out, canon.ContentBlock{
					Type:     canon.BlockThinking,
					Thinking: &canon.Thinking{Text: *p.Text},
				})
			} else {
				out = append(out, canon.TextBlock(*p.Text))
			}

		case p.InlineData != nil:
			decoded, err := base64.StdEncoding.DecodeString(p.InlineData.Data)
			if err != nil {
				return nil, newClientErr(ErrInvalidJSON, "invalid base64 in Gemini inlineData")
			}
			out = append(out, canon.ContentBlock{
				Type: canon.BlockImage,
				Image: &canon.ImageSource{
					MediaType: p.InlineData.MimeType,
					Data:      decoded,
				},
			})

		case p.FileData != nil:
			out = append(out, canon.ContentBlock{
				Type: canon.BlockImage,
				Image: &canon.ImageSource{
					MediaType: p.FileData.MimeType,
					URL:       p.FileData.FileURI,
				},
			})

		case p.FunctionCall != nil:
			id := p.FunctionCall.ID
			if id == "" {
				id = fmt.Sprintf("call_%d_%s", callIdx, p.FunctionCall.Name)
			}
			callIdx++
			out = append(out, canon.ContentBlock{
				Type: canon.BlockToolUse,
				ToolUse: &canon.ToolUse{
					ID:    id,
					Name:  p.FunctionCall.Name,
					Input: ensureJSONObject(p.FunctionCall.Args),
				},
			})

		case p.FunctionResponse != nil:
			id := p.FunctionResponse.ID
			if id == "" {
				id = "call_0_" + p.FunctionResponse.Name
			}
			txt := extractGeminiFunctionResponseText(p.FunctionResponse.Response)
			out = append(out, canon.ContentBlock{
				Type: canon.BlockToolResult,
				ToolResult: &canon.ToolResult{
					ToolUseID: id,
					Name:      p.FunctionResponse.Name,
					Content:   []canon.ContentBlock{canon.TextBlock(txt)},
				},
			})
		}
	}
	return out, nil
}

func extractGeminiFunctionResponseText(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return ""
	}
	var obj map[string]any
	if err := json.Unmarshal(trimmed, &obj); err == nil && len(obj) == 1 {
		if s, ok := obj["result"].(string); ok {
			return s
		}
	}
	return string(trimmed)
}

// GeminiResponseToCanon converts a Gemini generateContent response into canon.
func GeminiResponseToCanon(resp *dto.GeminiResponse, fallbackModel string) (*canon.ChatResponse, error) {
	if resp == nil {
		return nil, newClientErr(ErrInvalidJSON, "nil Gemini response")
	}
	if resp.Error != nil {
		return nil, fmt.Errorf("gemini error (%d): %s", resp.Error.Code, resp.Error.Message)
	}

	model := resp.ModelVersion
	if model == "" {
		model = fallbackModel
	}
	id := resp.ResponseID
	if id == "" {
		id = "gemini_resp"
	}

	out := &canon.ChatResponse{
		ID:         id,
		Model:      model,
		StopReason: canon.StopReasonStop,
	}
	if resp.UsageMetadata != nil {
		out.Usage = canon.Usage{
			InputTokens:          resp.UsageMetadata.PromptTokenCount,
			OutputTokens:         resp.UsageMetadata.CandidatesTokenCount,
			CacheReadInputTokens: resp.UsageMetadata.CachedContentTokenCount,
		}
	}
	if len(resp.Candidates) == 0 {
		return out, nil
	}

	cand := resp.Candidates[0]
	blocks, err := geminiPartsToCanonBlocks(cand.Content.Parts)
	if err != nil {
		return nil, err
	}
	hasToolCall := false
	for _, b := range blocks {
		if b.Type == canon.BlockToolUse {
			hasToolCall = true
			break
		}
	}
	out.Content = blocks
	out.StopReason = mapGeminiFinishReason(cand.FinishReason, hasToolCall)
	return out, nil
}

func mapGeminiFinishReason(reason string, hasToolCall bool) canon.StopReason {
	if hasToolCall && (reason == "" || reason == "STOP") {
		return canon.StopReasonToolUse
	}
	switch strings.ToUpper(reason) {
	case "", "STOP":
		return canon.StopReasonStop
	case "MAX_TOKENS":
		return canon.StopReasonLength
	case "SAFETY", "RECITATION", "BLOCKLIST", "PROHIBITED_CONTENT", "SPII":
		return canon.StopReasonContentFilter
	case "OTHER", "MALFORMED_FUNCTION_CALL":
		return canon.StopReasonError
	default:
		return canon.StopReasonStop
	}
}

// GeminiEmbeddingResponseToCanon converts a Gemini batchEmbedContents response into canon.
func GeminiEmbeddingResponseToCanon(resp *dto.GeminiEmbedBatchResponse, model string) (*canon.EmbeddingResponse, error) {
	if resp == nil {
		return nil, newClientErr(ErrInvalidJSON, "nil Gemini embedding response")
	}
	out := &canon.EmbeddingResponse{
		Model:      model,
		Embeddings: make([]canon.EmbeddingVector, 0, len(resp.Embeddings)),
	}
	for i, emb := range resp.Embeddings {
		out.Embeddings = append(out.Embeddings, canon.EmbeddingVector{
			Index:     i,
			Embedding: append([]float64(nil), emb.Values...),
		})
	}
	return out, nil
}

// GeminiStreamState converts Gemini SSE chunks into canonical stream events.
type GeminiStreamState struct {
	started     bool
	messageID   string
	model       string
	nextBlock   int
	activeBlock int
	activeKind  canon.BlockType
	callCounter int
	hasToolCall bool
	stopReason  canon.StopReason
	usage       *canon.Usage
}

// NewGeminiStreamState returns a fresh Gemini stream converter state.
func NewGeminiStreamState(fallbackModel string) *GeminiStreamState {
	return &GeminiStreamState{
		model:       fallbackModel,
		activeBlock: -1,
	}
}

// FinalUsage returns the latest usage reported in the Gemini stream, if any.
func (s *GeminiStreamState) FinalUsage() *canon.Usage {
	return s.usage
}

// ChunkToCanon converts one Gemini SSE GenerateContentResponse chunk into canon events.
func (s *GeminiStreamState) ChunkToCanon(chunk *dto.GeminiResponse) ([]canon.StreamEvent, error) {
	if chunk == nil {
		return nil, nil
	}
	if chunk.Error != nil {
		msg := chunk.Error.Message
		if msg == "" {
			msg = "upstream Gemini stream error"
		}
		return []canon.StreamEvent{{
			Type: canon.EventError,
			Err:  fmt.Errorf("%s", msg),
		}}, nil
	}

	if chunk.ResponseID != "" {
		s.messageID = chunk.ResponseID
	}
	if chunk.ModelVersion != "" {
		s.model = chunk.ModelVersion
	}
	if chunk.UsageMetadata != nil {
		u := canon.Usage{
			InputTokens:          chunk.UsageMetadata.PromptTokenCount,
			OutputTokens:         chunk.UsageMetadata.CandidatesTokenCount,
			CacheReadInputTokens: chunk.UsageMetadata.CachedContentTokenCount,
		}
		s.usage = &u
	}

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

	for _, cand := range chunk.Candidates {
		for _, p := range cand.Content.Parts {
			switch {
			case p.Text != nil && *p.Text != "":
				if p.Thought {
					events = append(events, s.ensureBlock(canon.BlockThinking)...)
					events = append(events, canon.StreamEvent{
						Type:     canon.EventThinkingDelta,
						Index:    s.activeBlock,
						Thinking: *p.Text,
					})
				} else {
					events = append(events, s.ensureBlock(canon.BlockText)...)
					events = append(events, canon.StreamEvent{
						Type:  canon.EventTextDelta,
						Index: s.activeBlock,
						Text:  *p.Text,
					})
				}

			case p.FunctionCall != nil:
				s.hasToolCall = true
				events = append(events, s.closeActiveBlock()...)
				idx := s.nextBlock
				s.nextBlock++
				callID := p.FunctionCall.ID
				if callID == "" {
					callID = fmt.Sprintf("call_%d_%s", s.callCounter, p.FunctionCall.Name)
				}
				s.callCounter++
				args := string(ensureJSONObject(p.FunctionCall.Args))
				events = append(events,
					canon.StreamEvent{
						Type:      canon.EventContentBlockStart,
						Index:     idx,
						BlockType: canon.BlockToolUse,
						ToolCall: &canon.ToolCallDelta{
							ID:   callID,
							Name: p.FunctionCall.Name,
						},
					},
					canon.StreamEvent{
						Type:  canon.EventToolCallDelta,
						Index: idx,
						ToolCall: &canon.ToolCallDelta{
							ID:                callID,
							Name:              p.FunctionCall.Name,
							ArgumentsFragment: args,
						},
					},
					canon.StreamEvent{
						Type:  canon.EventContentBlockStop,
						Index: idx,
					},
				)
			}
		}

		if cand.FinishReason != "" {
			s.stopReason = mapGeminiFinishReason(cand.FinishReason, s.hasToolCall)
		}
	}
	return events, nil
}

// FinishToCanon emits the terminal canonical events when a Gemini SSE stream reaches EOF.
func (s *GeminiStreamState) FinishToCanon() []canon.StreamEvent {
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
		reason = mapGeminiFinishReason("", s.hasToolCall)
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

func (s *GeminiStreamState) ensureBlock(kind canon.BlockType) []canon.StreamEvent {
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
	})
	return events
}

func (s *GeminiStreamState) closeActiveBlock() []canon.StreamEvent {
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
