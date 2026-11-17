package convert

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"

	"github.com/fishpond-studio/Weirgate/protocol/canon"
	"github.com/fishpond-studio/Weirgate/protocol/dto"
)

// ParseClaudeRequest decodes and validates a raw Anthropic /v1/messages request body.
func ParseClaudeRequest(raw []byte) (*dto.ClaudeRequest, error) {
	if !gjson.ValidBytes(raw) {
		return nil, newClientErr(ErrInvalidJSON, "malformed JSON request body")
	}
	var req dto.ClaudeRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return nil, newClientErr(ErrInvalidJSON, fmt.Sprintf("invalid Claude request: %v", err))
	}
	if err := ValidateClaudeRequest(&req); err != nil {
		return nil, err
	}
	return &req, nil
}

// ValidateClaudeRequest checks Anthropic Messages API boundaries.
func ValidateClaudeRequest(req *dto.ClaudeRequest) error {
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
	if isNonNullJSON(req.Betas) {
		return newClientErr(ErrUnsupportedParameter, "betas parameter is not supported")
	}
	if req.MaxTokens == nil {
		return newClientErr(ErrMissingMaxTokens, "max_tokens is required")
	}
	if err := validateMaxTokens(req.MaxTokens, "max_tokens"); err != nil {
		return err
	}
	if req.Temperature != nil && (*req.Temperature < 0 || *req.Temperature > 2) {
		return newClientErr(ErrInvalidTemperature, "temperature must be between 0 and 2")
	}
	if req.TopP != nil && (*req.TopP <= 0 || *req.TopP > 1) {
		return newClientErr(ErrInvalidTopP, "top_p must be in (0, 1]")
	}
	if len(req.Messages) == 0 {
		return newClientErr(ErrMissingMessages, "messages must not be empty")
	}
	if len(req.Messages) > MaxMessagesCount {
		return newClientErr(ErrTooManyMessages, "messages must contain at most 10000 items")
	}
	for i, m := range req.Messages {
		if len(m.Content) > MaxMessageContentSize {
			return newClientErr(ErrMessageTooLarge, fmt.Sprintf("messages[%d].content exceeds 1MB limit", i))
		}
		if m.Role != "user" && m.Role != "assistant" {
			return newClientErr(ErrInvalidRole, fmt.Sprintf("messages[%d] has unsupported role %q", i, m.Role))
		}
	}
	if len(req.Tools) > MaxToolsCount {
		return newClientErr(ErrTooManyTools, "tools must contain at most 128 items")
	}
	for i, t := range req.Tools {
		if strings.TrimSpace(t.Name) == "" {
			return newClientErr(ErrMissingToolName, fmt.Sprintf("tools[%d].name is required", i))
		}
	}
	return nil
}

// CanPassthroughClaude reports whether a validated Claude request already obeys
// strict user/assistant alternation starting with "user" and needs no structural
// message normalization.
func CanPassthroughClaude(req *dto.ClaudeRequest) bool {
	if req == nil || len(req.Messages) == 0 {
		return false
	}
	if req.Messages[0].Role != "user" {
		return false
	}
	for i := 1; i < len(req.Messages); i++ {
		if req.Messages[i].Role == req.Messages[i-1].Role {
			return false
		}
	}
	return true
}

// RewriteClaudePassthrough rewrites the model name for the Claude->Claude fast path.
//
// When outputBudget is positive it is written as max_tokens so the upstream
// cannot generate more than admission reserved.
func RewriteClaudePassthrough(raw []byte, upstreamModel string, outputBudget int) ([]byte, error) {
	out, err := sjson.SetBytes(raw, "model", upstreamModel)
	if err != nil {
		return nil, err
	}
	if outputBudget > 0 && !gjson.GetBytes(out, "max_tokens").Exists() {
		out, err = sjson.SetBytes(out, "max_tokens", outputBudget)
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

// NormalizeClaudeCanonMessages merges consecutive same-role messages and ensures
// the conversation begins with a user turn.
func NormalizeClaudeCanonMessages(msgs []canon.Message) []canon.Message {
	if len(msgs) == 0 {
		return nil
	}

	result := make([]canon.Message, 0, len(msgs)+1)
	for _, msg := range msgs {
		role := msg.Role
		if role == canon.RoleTool {
			role = canon.RoleUser
		}
		cloned := canon.Message{
			Role:    role,
			Content: append([]canon.ContentBlock(nil), msg.Content...),
		}
		if len(result) > 0 && result[len(result)-1].Role == role {
			last := &result[len(result)-1]
			last.Content = mergeCanonBlocks(last.Content, cloned.Content)
			continue
		}
		result = append(result, cloned)
	}

	if result[0].Role != canon.RoleUser {
		result = append([]canon.Message{{
			Role:    canon.RoleUser,
			Content: []canon.ContentBlock{canon.TextBlock("")},
		}}, result...)
	}
	return result
}

func mergeCanonBlocks(a, b []canon.ContentBlock) []canon.ContentBlock {
	if len(a) == 1 && len(b) == 1 && a[0].Type == canon.BlockText && b[0].Type == canon.BlockText {
		return []canon.ContentBlock{canon.TextBlock(a[0].Text + "\n\n" + b[0].Text)}
	}
	out := make([]canon.ContentBlock, 0, len(a)+len(b))
	out = append(out, a...)
	out = append(out, b...)
	return out
}

// ClaudeRequestToCanon converts a ClaudeRequest into canonical form.
func ClaudeRequestToCanon(req *dto.ClaudeRequest) (*canon.ChatRequest, error) {
	if err := ValidateClaudeRequest(req); err != nil {
		return nil, err
	}

	out := &canon.ChatRequest{
		Model:       strings.TrimSpace(req.Model),
		MaxTokens:   req.MaxTokens,
		Temperature: req.Temperature,
		TopP:        req.TopP,
		TopK:        req.TopK,
		Stream:      req.Stream,
	}
	if len(req.StopSequences) > 0 {
		out.Stop = append([]string(nil), req.StopSequences...)
	}
	if isNonNullJSON(req.Thinking) {
		out.Thinking = append(json.RawMessage(nil), req.Thinking...)
	}

	if isNonNullJSON(req.System) {
		sysBlocks, err := parseClaudeContent(req.System)
		if err != nil {
			return nil, fmt.Errorf("system: %w", err)
		}
		out.System = sysBlocks
	}

	rawMsgs := make([]canon.Message, 0, len(req.Messages))
	for i, m := range req.Messages {
		blocks, err := parseClaudeContent(m.Content)
		if err != nil {
			return nil, fmt.Errorf("messages[%d]: %w", i, err)
		}
		role := canon.RoleUser
		if m.Role == "assistant" {
			role = canon.RoleAssistant
		}
		rawMsgs = append(rawMsgs, canon.Message{
			Role:    role,
			Content: blocks,
		})
	}
	out.Messages = NormalizeClaudeCanonMessages(rawMsgs)

	if len(req.Tools) > 0 {
		out.Tools = make([]canon.Tool, 0, len(req.Tools))
		for _, t := range req.Tools {
			schema := t.InputSchema
			if !isNonNullJSON(schema) {
				schema = json.RawMessage(`{"type":"object","properties":{}}`)
			}
			out.Tools = append(out.Tools, canon.Tool{
				Name:        t.Name,
				Description: t.Description,
				InputSchema: schema,
			})
		}
	}

	if isNonNullJSON(req.ToolChoice) {
		tc, err := parseClaudeToolChoice(req.ToolChoice)
		if err != nil {
			return nil, err
		}
		out.ToolChoice = tc
	}

	return out, nil
}

func parseClaudeContent(raw json.RawMessage) ([]canon.ContentBlock, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, nil
	}
	if trimmed[0] == '"' {
		var s string
		if err := json.Unmarshal(trimmed, &s); err != nil {
			return nil, newClientErr(ErrInvalidJSON, "invalid string content")
		}
		return []canon.ContentBlock{canon.TextBlock(s)}, nil
	}
	if trimmed[0] == '[' {
		var blocks []dto.ClaudeContentBlock
		if err := json.Unmarshal(trimmed, &blocks); err != nil {
			return nil, newClientErr(ErrInvalidJSON, "invalid content block array")
		}
		out := make([]canon.ContentBlock, 0, len(blocks))
		for _, b := range blocks {
			cb, err := claudeBlockToCanon(b)
			if err != nil {
				return nil, err
			}
			out = append(out, cb)
		}
		return out, nil
	}
	return nil, newClientErr(ErrInvalidJSON, "content must be a string or block array")
}

func claudeBlockToCanon(b dto.ClaudeContentBlock) (canon.ContentBlock, error) {
	switch b.Type {
	case "text":
		txt := ""
		if b.Text != nil {
			txt = *b.Text
		}
		return canon.TextBlock(txt), nil

	case "image":
		if b.Source == nil {
			return canon.ContentBlock{}, newClientErr(ErrInvalidJSON, "image block missing source")
		}
		switch b.Source.Type {
		case "base64":
			decoded, err := base64.StdEncoding.DecodeString(b.Source.Data)
			if err != nil {
				return canon.ContentBlock{}, newClientErr(ErrInvalidJSON, "invalid base64 in Claude image block")
			}
			return canon.ContentBlock{
				Type: canon.BlockImage,
				Image: &canon.ImageSource{
					MediaType: b.Source.MediaType,
					Data:      decoded,
				},
			}, nil
		case "url":
			return canon.ContentBlock{
				Type:  canon.BlockImage,
				Image: &canon.ImageSource{URL: b.Source.URL},
			}, nil
		default:
			return canon.ContentBlock{}, newClientErr(ErrUnsupportedParameter, fmt.Sprintf("unsupported Claude image source type %q", b.Source.Type))
		}

	case "tool_use":
		return canon.ContentBlock{
			Type: canon.BlockToolUse,
			ToolUse: &canon.ToolUse{
				ID:    b.ID,
				Name:  b.Name,
				Input: ensureJSONObject(b.Input),
			},
		}, nil

	case "tool_result":
		nested, err := parseClaudeContent(b.Content)
		if err != nil {
			return canon.ContentBlock{}, err
		}
		return canon.ContentBlock{
			Type: canon.BlockToolResult,
			ToolResult: &canon.ToolResult{
				ToolUseID: b.ToolUseID,
				Content:   nested,
				IsError:   b.IsError,
			},
		}, nil

	case "thinking":
		txt := ""
		if b.Thinking != nil {
			txt = *b.Thinking
		}
		return canon.ContentBlock{
			Type: canon.BlockThinking,
			Thinking: &canon.Thinking{
				Text:      txt,
				Signature: b.Signature,
			},
		}, nil

	default:
		return canon.ContentBlock{}, newClientErr(ErrUnsupportedParameter, fmt.Sprintf("unsupported Claude content block type %q", b.Type))
	}
}

func parseClaudeToolChoice(raw json.RawMessage) (*canon.ToolChoice, error) {
	var obj struct {
		Type string `json:"type"`
		Name string `json:"name"`
	}
	if err := json.Unmarshal(raw, &obj); err != nil {
		return nil, newClientErr(ErrInvalidJSON, "invalid Claude tool_choice")
	}
	switch obj.Type {
	case "auto":
		return &canon.ToolChoice{Mode: canon.ToolChoiceAuto}, nil
	case "any":
		return &canon.ToolChoice{Mode: canon.ToolChoiceRequired}, nil
	case "none":
		return &canon.ToolChoice{Mode: canon.ToolChoiceNone}, nil
	case "tool":
		if strings.TrimSpace(obj.Name) == "" {
			return nil, newClientErr(ErrInvalidJSON, "tool_choice type=tool requires name")
		}
		return &canon.ToolChoice{Mode: canon.ToolChoiceSpecific, Name: obj.Name}, nil
	default:
		return nil, newClientErr(ErrUnsupportedParameter, fmt.Sprintf("unsupported Claude tool_choice type %q", obj.Type))
	}
}

// ClaudeResponseToCanon converts an Anthropic Messages response into canon.
func ClaudeResponseToCanon(resp *dto.ClaudeResponse) (*canon.ChatResponse, error) {
	if resp == nil {
		return nil, newClientErr(ErrInvalidJSON, "nil Claude response")
	}
	blocks := make([]canon.ContentBlock, 0, len(resp.Content))
	hasToolUse := false
	for _, b := range resp.Content {
		cb, err := claudeBlockToCanon(b)
		if err != nil {
			return nil, err
		}
		if cb.Type == canon.BlockToolUse {
			hasToolUse = true
		}
		blocks = append(blocks, cb)
	}

	stopReason := ""
	if resp.StopReason != nil {
		stopReason = *resp.StopReason
	}
	return &canon.ChatResponse{
		ID:           resp.ID,
		Model:        resp.Model,
		Content:      blocks,
		StopReason:   mapClaudeStopReason(stopReason, hasToolUse),
		StopSequence: resp.StopSequence,
		Usage: canon.Usage{
			InputTokens:              resp.Usage.InputTokens,
			OutputTokens:             resp.Usage.OutputTokens,
			CacheReadInputTokens:     resp.Usage.CacheReadInputTokens,
			CacheCreationInputTokens: resp.Usage.CacheCreationInputTokens,
		},
	}, nil
}

func mapClaudeStopReason(reason string, hasToolUse bool) canon.StopReason {
	switch reason {
	case "end_turn", "stop_sequence":
		return canon.StopReasonStop
	case "max_tokens":
		return canon.StopReasonLength
	case "tool_use":
		return canon.StopReasonToolUse
	case "refusal":
		return canon.StopReasonContentFilter
	default:
		if hasToolUse {
			return canon.StopReasonToolUse
		}
		return canon.StopReasonStop
	}
}

// ClaudeStreamState tracks usage across Anthropic SSE stream events.
type ClaudeStreamState struct {
	inputTokens  int
	outputTokens int
	cacheRead    int
	cacheCreate  int
	hasUsage     bool
	toolMeta     map[int]canon.ToolCallDelta
}

// NewClaudeStreamState returns a fresh Anthropic stream converter state.
func NewClaudeStreamState() *ClaudeStreamState {
	return &ClaudeStreamState{
		toolMeta: make(map[int]canon.ToolCallDelta),
	}
}

// FinalUsage returns the aggregated usage observed across message_start and message_delta.
func (s *ClaudeStreamState) FinalUsage() *canon.Usage {
	if !s.hasUsage {
		return nil
	}
	return &canon.Usage{
		InputTokens:              s.inputTokens,
		OutputTokens:             s.outputTokens,
		CacheReadInputTokens:     s.cacheRead,
		CacheCreationInputTokens: s.cacheCreate,
	}
}

// EventToCanon translates one Anthropic SSE event into canonical stream events.
func (s *ClaudeStreamState) EventToCanon(evt *dto.ClaudeStreamEvent) ([]canon.StreamEvent, error) {
	if evt == nil {
		return nil, nil
	}
	idx := 0
	if evt.Index != nil {
		idx = *evt.Index
	}

	switch evt.Type {
	case "message_start":
		out := canon.StreamEvent{Type: canon.EventMessageStart}
		if evt.Message != nil {
			out.MessageID = evt.Message.ID
			out.Model = evt.Message.Model
			s.inputTokens = evt.Message.Usage.InputTokens
			s.outputTokens = evt.Message.Usage.OutputTokens
			s.cacheRead = evt.Message.Usage.CacheReadInputTokens
			s.cacheCreate = evt.Message.Usage.CacheCreationInputTokens
			s.hasUsage = true
			out.Usage = s.FinalUsage()
		}
		return []canon.StreamEvent{out}, nil

	case "content_block_start":
		if evt.ContentBlock == nil {
			return nil, nil
		}
		switch evt.ContentBlock.Type {
		case "text":
			events := []canon.StreamEvent{{
				Type:      canon.EventContentBlockStart,
				Index:     idx,
				BlockType: canon.BlockText,
			}}
			if evt.ContentBlock.Text != nil && *evt.ContentBlock.Text != "" {
				events = append(events, canon.StreamEvent{
					Type:  canon.EventTextDelta,
					Index: idx,
					Text:  *evt.ContentBlock.Text,
				})
			}
			return events, nil
		case "tool_use":
			meta := canon.ToolCallDelta{
				ID:   evt.ContentBlock.ID,
				Name: evt.ContentBlock.Name,
			}
			s.toolMeta[idx] = meta
			return []canon.StreamEvent{{
				Type:      canon.EventContentBlockStart,
				Index:     idx,
				BlockType: canon.BlockToolUse,
				ToolCall:  &meta,
			}}, nil
		case "thinking":
			return []canon.StreamEvent{{
				Type:      canon.EventContentBlockStart,
				Index:     idx,
				BlockType: canon.BlockThinking,
			}}, nil
		}
		return nil, nil

	case "content_block_delta":
		if evt.Delta == nil {
			return nil, nil
		}
		switch evt.Delta.Type {
		case "text_delta":
			txt := ""
			if evt.Delta.Text != nil {
				txt = *evt.Delta.Text
			}
			return []canon.StreamEvent{{
				Type:  canon.EventTextDelta,
				Index: idx,
				Text:  txt,
			}}, nil
		case "input_json_delta":
			frag := ""
			if evt.Delta.PartialJSON != nil {
				frag = *evt.Delta.PartialJSON
			}
			meta := s.toolMeta[idx]
			return []canon.StreamEvent{{
				Type:  canon.EventToolCallDelta,
				Index: idx,
				ToolCall: &canon.ToolCallDelta{
					ID:                meta.ID,
					Name:              meta.Name,
					ArgumentsFragment: frag,
				},
			}}, nil
		case "thinking_delta":
			th := ""
			if evt.Delta.Thinking != nil {
				th = *evt.Delta.Thinking
			}
			return []canon.StreamEvent{{
				Type:     canon.EventThinkingDelta,
				Index:    idx,
				Thinking: th,
			}}, nil
		case "signature_delta":
			sig := ""
			if evt.Delta.Signature != nil {
				sig = *evt.Delta.Signature
			}
			return []canon.StreamEvent{{
				Type:      canon.EventThinkingDelta,
				Index:     idx,
				Signature: sig,
			}}, nil
		}
		return nil, nil

	case "content_block_stop":
		return []canon.StreamEvent{{
			Type:  canon.EventContentBlockStop,
			Index: idx,
		}}, nil

	case "message_delta":
		if evt.Usage != nil {
			s.outputTokens = evt.Usage.OutputTokens
			s.hasUsage = true
		}
		reason := ""
		var stopSeq *string
		if evt.Delta != nil {
			if evt.Delta.StopReason != nil {
				reason = *evt.Delta.StopReason
			}
			stopSeq = evt.Delta.StopSequence
		}
		return []canon.StreamEvent{{
			Type:         canon.EventMessageDelta,
			StopReason:   mapClaudeStopReason(reason, len(s.toolMeta) > 0),
			StopSequence: stopSeq,
			Usage:        s.FinalUsage(),
		}}, nil

	case "message_stop":
		return []canon.StreamEvent{{Type: canon.EventMessageStop}}, nil

	case "ping":
		return []canon.StreamEvent{{Type: canon.EventPing}}, nil

	case "error":
		msg := "upstream Claude stream error"
		if evt.Error != nil && evt.Error.Message != "" {
			msg = evt.Error.Message
		}
		return []canon.StreamEvent{{
			Type: canon.EventError,
			Err:  fmt.Errorf("%s", msg),
		}}, nil
	}
	return nil, nil
}
