package convert

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/fishpond-studio/Weirgate/protocol/canon"
	"github.com/fishpond-studio/Weirgate/protocol/dto"
)

// responsesStatus maps a canonical stop reason onto the Responses `status`
// field and its accompanying incomplete_details.
func responsesStatus(reason canon.StopReason) (string, *dto.ResponsesIncompleteDetail) {
	switch reason {
	case canon.StopReasonLength:
		return "incomplete", &dto.ResponsesIncompleteDetail{Reason: "max_output_tokens"}
	case canon.StopReasonContentFilter:
		return "incomplete", &dto.ResponsesIncompleteDetail{Reason: "content_filter"}
	case canon.StopReasonError:
		return "failed", nil
	default:
		return "completed", nil
	}
}

func responsesUsage(u canon.Usage) *dto.ResponsesUsage {
	return &dto.ResponsesUsage{
		InputTokens:        u.InputTokens,
		InputTokensDetails: dto.ResponsesInputTokensInfo{CachedTokens: u.CacheReadInputTokens},
		OutputTokens:       u.OutputTokens,
		// Canonical form does not split reasoning tokens out of the output
		// count, so the detail is reported as zero rather than guessed.
		OutputTokensDetails: dto.ResponsesOutputTokensInfo{},
		TotalTokens:         u.TotalTokens(),
	}
}

// canonContentToResponsesOutput turns canonical assistant content into the
// Responses `output` array: reasoning items for thinking blocks, one message
// item per run of text blocks, and one function_call item per tool use.
func canonContentToResponsesOutput(blocks []canon.ContentBlock) ([]dto.ResponsesOutputItem, error) {
	out := []dto.ResponsesOutputItem{}
	var msg *dto.ResponsesOutputItem
	closeMsg := func() {
		if msg != nil {
			msg.Status = "completed"
			out = append(out, *msg)
			msg = nil
		}
	}
	for _, b := range blocks {
		switch b.Type {
		case canon.BlockThinking:
			if b.Thinking == nil || b.Thinking.Text == "" {
				continue
			}
			closeMsg()
			out = append(out, dto.ResponsesOutputItem{
				Type:   "reasoning",
				ID:     "rs_" + uuid.NewString(),
				Status: "completed",
				Summary: []dto.ResponsesReasoningSummary{{
					Type: "summary_text",
					Text: b.Thinking.Text,
				}},
			})
		case canon.BlockText:
			if msg == nil {
				msg = &dto.ResponsesOutputItem{
					Type: "message",
					ID:   "msg_" + uuid.NewString(),
					Role: "assistant",
					Content: []dto.ResponsesOutputContent{{
						Type:        "output_text",
						Annotations: []any{},
					}},
				}
			}
			msg.Content[0].Text += b.Text
		case canon.BlockToolUse:
			if b.ToolUse == nil {
				continue
			}
			closeMsg()
			out = append(out, dto.ResponsesOutputItem{
				Type:      "function_call",
				ID:        "fc_" + uuid.NewString(),
				Status:    "completed",
				CallID:    b.ToolUse.ID,
				Name:      b.ToolUse.Name,
				Arguments: string(b.ToolUse.Input),
			})
		}
	}
	closeMsg()
	return out, nil
}

// responsesResponseID maps an upstream response id into the Responses
// namespace. Chat Completions upstreams return `chatcmpl-*` ids, which belong
// to a different object type and are not valid response ids, so they are
// replaced; a genuine `resp_*` id is kept.
func responsesResponseID(upstream string) string {
	if strings.HasPrefix(upstream, "resp_") {
		return upstream
	}
	return "resp_" + uuid.NewString()
}

// CanonToOpenAIResponsesResponse renders a canonical chat response as an OpenAI
// Responses object. req may be nil, in which case only the fields derivable
// from the response itself are echoed back.
func CanonToOpenAIResponsesResponse(resp *canon.ChatResponse, publicModel string, req *dto.ResponsesRequest) (*dto.ResponsesResponse, error) {
	if resp == nil {
		return nil, newClientErr(ErrInvalidJSON, "nil canon response")
	}
	id := responsesResponseID(resp.ID)
	model := publicModel
	if model == "" {
		model = resp.Model
	}
	output, err := canonContentToResponsesOutput(resp.Content)
	if err != nil {
		return nil, err
	}
	status, incomplete := responsesStatus(resp.StopReason)

	out := &dto.ResponsesResponse{
		ID:                id,
		Object:            "response",
		CreatedAt:         time.Now().Unix(),
		Status:            status,
		Model:             model,
		Output:            output,
		Usage:             responsesUsage(resp.Usage),
		IncompleteDetails: incomplete,
		Store:             false,
		Truncation:        "disabled",
		Metadata:          map[string]string{},
		Tools:             []dto.ResponsesTool{},
		ParallelToolCalls: true,
		ToolChoice:        json.RawMessage(`"auto"`),
	}
	if status == "failed" {
		out.Error = &dto.ResponsesErrorDetail{
			Code:    "upstream_error",
			Message: "the upstream did not produce a complete response",
		}
	}
	if req != nil {
		if req.Instructions != "" {
			out.Instructions = &req.Instructions
		}
		out.MaxOutputTokens = req.MaxOutputTokens
		out.Temperature = req.Temperature
		out.TopP = req.TopP
		out.Reasoning = req.Reasoning
		out.Text = req.Text
		if req.Metadata != nil {
			out.Metadata = req.Metadata
		}
		if len(req.Tools) > 0 {
			out.Tools = req.Tools
		}
		if req.ParallelToolCalls != nil {
			out.ParallelToolCalls = *req.ParallelToolCalls
		}
		if isNonNullJSON(req.ToolChoice) {
			out.ToolChoice = req.ToolChoice
		}
		if req.Truncation != "" {
			out.Truncation = req.Truncation
		}
		if req.Store != nil {
			out.Store = *req.Store
		}
	}
	return out, nil
}

// responsesOpenKind tracks which output item the renderer is currently streaming.
type responsesOpenKind int

const (
	responsesOpenNone responsesOpenKind = iota
	responsesOpenMessage
	responsesOpenReasoning
	responsesOpenFunctionCall
)

// OpenAIResponsesStreamRenderer renders canonical stream events as Responses
// SSE frames. Each frame carries both an `event:` name and a `type` field
// inside the data payload, as the Responses API requires.
type OpenAIResponsesStreamRenderer struct {
	req       *dto.ResponsesRequest
	id        string
	model     string
	createdAt int64
	seq       int

	output   []dto.ResponsesOutputItem
	openKind responsesOpenKind
	openSlot int
	text     strings.Builder
	args     strings.Builder

	inputTokens          int
	cacheReadInputTokens int
	outputTokens         int
	hasUsage             bool
	stopReason           canon.StopReason
}

// NewOpenAIResponsesStreamRenderer constructs a StreamRenderer for clients
// speaking POST /v1/responses.
func NewOpenAIResponsesStreamRenderer(publicModel string, req *dto.ResponsesRequest) *OpenAIResponsesStreamRenderer {
	return &OpenAIResponsesStreamRenderer{
		req:       req,
		model:     publicModel,
		createdAt: time.Now().Unix(),
	}
}

func (r *OpenAIResponsesStreamRenderer) nextSeq() int {
	n := r.seq
	r.seq++
	return n
}

func (r *OpenAIResponsesStreamRenderer) frame(typ string, ev dto.ResponsesStreamEvent) ([]byte, error) {
	ev.Type = typ
	ev.SequenceNumber = r.nextSeq()
	b, err := json.Marshal(ev)
	if err != nil {
		return nil, err
	}
	out := make([]byte, 0, len(b)+len(typ)+16)
	out = append(out, "event: "...)
	out = append(out, typ...)
	out = append(out, "\ndata: "...)
	out = append(out, b...)
	out = append(out, "\n\n"...)
	return out, nil
}

func (r *OpenAIResponsesStreamRenderer) ensureIdentity() {
	if r.id == "" {
		r.id = "resp_" + uuid.NewString()
	}
	if r.createdAt == 0 {
		r.createdAt = time.Now().Unix()
	}
}

// snapshot builds the response object embedded in lifecycle events.
func (r *OpenAIResponsesStreamRenderer) snapshot(status string) *dto.ResponsesResponse {
	output := append([]dto.ResponsesOutputItem(nil), r.output...)
	if output == nil {
		output = []dto.ResponsesOutputItem{}
	}
	resp := &dto.ResponsesResponse{
		ID:                r.id,
		Object:            "response",
		CreatedAt:         r.createdAt,
		Status:            status,
		Model:             r.model,
		Output:            output,
		Truncation:        "disabled",
		Metadata:          map[string]string{},
		Tools:             []dto.ResponsesTool{},
		ParallelToolCalls: true,
		ToolChoice:        json.RawMessage(`"auto"`),
	}
	if r.hasUsage {
		resp.Usage = responsesUsage(canon.Usage{
			InputTokens:          r.inputTokens,
			OutputTokens:         r.outputTokens,
			CacheReadInputTokens: r.cacheReadInputTokens,
		})
	}
	if r.req != nil {
		if r.req.Instructions != "" {
			resp.Instructions = &r.req.Instructions
		}
		resp.MaxOutputTokens = r.req.MaxOutputTokens
		resp.Temperature = r.req.Temperature
		resp.TopP = r.req.TopP
		resp.Reasoning = r.req.Reasoning
		resp.Text = r.req.Text
		if r.req.Metadata != nil {
			resp.Metadata = r.req.Metadata
		}
		if len(r.req.Tools) > 0 {
			resp.Tools = r.req.Tools
		}
		if r.req.ParallelToolCalls != nil {
			resp.ParallelToolCalls = *r.req.ParallelToolCalls
		}
		if isNonNullJSON(r.req.ToolChoice) {
			resp.ToolChoice = r.req.ToolChoice
		}
		if r.req.Truncation != "" {
			resp.Truncation = r.req.Truncation
		}
		if r.req.Store != nil {
			resp.Store = *r.req.Store
		}
	}
	return resp
}

func (r *OpenAIResponsesStreamRenderer) openItem(item dto.ResponsesOutputItem) (int, []byte, error) {
	r.output = append(r.output, item)
	slot := len(r.output) - 1
	idx := slot
	b, err := r.frame(dto.ResponsesEventOutputItemAdded, dto.ResponsesStreamEvent{
		OutputIndex: &idx,
		Item:        &r.output[slot],
	})
	return slot, b, err
}

// closeOpen finalizes whichever item is streaming and returns its lifecycle frames.
func (r *OpenAIResponsesStreamRenderer) closeOpen() ([]byte, error) {
	var buf []byte
	appendFrame := func(b []byte, err error) error {
		if err != nil {
			return err
		}
		buf = append(buf, b...)
		return nil
	}
	slot := r.openSlot
	zero := 0
	switch r.openKind {
	case responsesOpenMessage:
		text := r.text.String()
		r.output[slot].Content[0].Text = text
		r.output[slot].Status = "completed"
		itemID := r.output[slot].ID
		idx := slot
		if err := appendFrame(r.frame(dto.ResponsesEventOutputTextDone, dto.ResponsesStreamEvent{
			ItemID:       itemID,
			OutputIndex:  &idx,
			ContentIndex: &zero,
			Text:         &text,
		})); err != nil {
			return nil, err
		}
		part := r.output[slot].Content[0]
		if err := appendFrame(r.frame(dto.ResponsesEventContentPartDone, dto.ResponsesStreamEvent{
			ItemID:       itemID,
			OutputIndex:  &idx,
			ContentIndex: &zero,
			Part:         &part,
		})); err != nil {
			return nil, err
		}
		if err := appendFrame(r.frame(dto.ResponsesEventOutputItemDone, dto.ResponsesStreamEvent{
			OutputIndex: &idx,
			Item:        &r.output[slot],
		})); err != nil {
			return nil, err
		}
		r.text.Reset()

	case responsesOpenReasoning:
		text := r.text.String()
		r.output[slot].Summary = []dto.ResponsesReasoningSummary{{Type: "summary_text", Text: text}}
		r.output[slot].Status = "completed"
		itemID := r.output[slot].ID
		idx := slot
		if err := appendFrame(r.frame(dto.ResponsesEventReasoningTextDone, dto.ResponsesStreamEvent{
			ItemID:       itemID,
			OutputIndex:  &idx,
			SummaryIndex: &zero,
			Text:         &text,
		})); err != nil {
			return nil, err
		}
		part := r.output[slot].Summary[0]
		if err := appendFrame(r.frame(dto.ResponsesEventReasoningPartDone, dto.ResponsesStreamEvent{
			ItemID:       itemID,
			OutputIndex:  &idx,
			SummaryIndex: &zero,
			Summary:      &part,
		})); err != nil {
			return nil, err
		}
		if err := appendFrame(r.frame(dto.ResponsesEventOutputItemDone, dto.ResponsesStreamEvent{
			OutputIndex: &idx,
			Item:        &r.output[slot],
		})); err != nil {
			return nil, err
		}
		r.text.Reset()

	case responsesOpenFunctionCall:
		args := r.args.String()
		r.output[slot].Arguments = args
		r.output[slot].Status = "completed"
		itemID := r.output[slot].ID
		idx := slot
		if err := appendFrame(r.frame(dto.ResponsesEventFunctionCallArgsDone, dto.ResponsesStreamEvent{
			ItemID:      itemID,
			OutputIndex: &idx,
			Arguments:   &args,
		})); err != nil {
			return nil, err
		}
		if err := appendFrame(r.frame(dto.ResponsesEventOutputItemDone, dto.ResponsesStreamEvent{
			OutputIndex: &idx,
			Item:        &r.output[slot],
		})); err != nil {
			return nil, err
		}
		r.args.Reset()
	}
	r.openKind = responsesOpenNone
	return buf, nil
}

// ensureMessage opens a message output item plus its first content part.
func (r *OpenAIResponsesStreamRenderer) ensureMessage() ([]byte, error) {
	if r.openKind == responsesOpenMessage {
		return nil, nil
	}
	pre, err := r.closeOpen()
	if err != nil {
		return nil, err
	}
	slot, add, err := r.openItem(dto.ResponsesOutputItem{
		Type:   "message",
		ID:     "msg_" + uuid.NewString(),
		Status: "in_progress",
		Role:   "assistant",
		Content: []dto.ResponsesOutputContent{{
			Type:        "output_text",
			Annotations: []any{},
		}},
	})
	if err != nil {
		return nil, err
	}
	r.openKind = responsesOpenMessage
	r.openSlot = slot
	r.text.Reset()
	idx := slot
	zero := 0
	part := r.output[slot].Content[0]
	partFrame, err := r.frame(dto.ResponsesEventContentPartAdded, dto.ResponsesStreamEvent{
		ItemID:       r.output[slot].ID,
		OutputIndex:  &idx,
		ContentIndex: &zero,
		Part:         &part,
	})
	if err != nil {
		return nil, err
	}
	out := make([]byte, 0, len(pre)+len(add)+len(partFrame))
	out = append(out, pre...)
	out = append(out, add...)
	out = append(out, partFrame...)
	return out, nil
}

// ensureReasoning opens a reasoning output item plus its first summary part.
func (r *OpenAIResponsesStreamRenderer) ensureReasoning() ([]byte, error) {
	if r.openKind == responsesOpenReasoning {
		return nil, nil
	}
	pre, err := r.closeOpen()
	if err != nil {
		return nil, err
	}
	slot, add, err := r.openItem(dto.ResponsesOutputItem{
		Type:    "reasoning",
		ID:      "rs_" + uuid.NewString(),
		Status:  "in_progress",
		Summary: []dto.ResponsesReasoningSummary{},
	})
	if err != nil {
		return nil, err
	}
	r.openKind = responsesOpenReasoning
	r.openSlot = slot
	r.text.Reset()
	idx := slot
	zero := 0
	itemID := r.output[slot].ID
	part := dto.ResponsesReasoningSummary{Type: "summary_text"}
	partFrame, err := r.frame(dto.ResponsesEventReasoningItemAdded, dto.ResponsesStreamEvent{
		ItemID:       itemID,
		OutputIndex:  &idx,
		SummaryIndex: &zero,
		Summary:      &part,
	})
	if err != nil {
		return nil, err
	}
	out := make([]byte, 0, len(pre)+len(add)+len(partFrame))
	out = append(out, pre...)
	out = append(out, add...)
	out = append(out, partFrame...)
	return out, nil
}

// ensureFunctionCall opens a function_call output item for a canon block index.
func (r *OpenAIResponsesStreamRenderer) ensureFunctionCall(callID, name string) ([]byte, error) {
	if r.openKind == responsesOpenFunctionCall {
		return nil, nil
	}
	pre, err := r.closeOpen()
	if err != nil {
		return nil, err
	}
	if callID == "" {
		callID = "call_" + uuid.NewString()
	}
	slot, add, err := r.openItem(dto.ResponsesOutputItem{
		Type:      "function_call",
		ID:        "fc_" + uuid.NewString(),
		Status:    "in_progress",
		CallID:    callID,
		Name:      name,
		Arguments: "",
	})
	if err != nil {
		return nil, err
	}
	r.openKind = responsesOpenFunctionCall
	r.openSlot = slot
	r.args.Reset()
	return append(pre, add...), nil
}

// Render implements StreamRenderer.
func (r *OpenAIResponsesStreamRenderer) Render(evt canon.StreamEvent) ([]byte, bool, error) {
	switch evt.Type {
	case canon.EventMessageStart:
		if evt.MessageID != "" && strings.HasPrefix(evt.MessageID, "resp_") {
			r.id = evt.MessageID
		}
		r.ensureIdentity()
		if r.model == "" && evt.Model != "" {
			r.model = evt.Model
		}
		if evt.Usage != nil {
			r.inputTokens = evt.Usage.InputTokens
			r.cacheReadInputTokens = evt.Usage.CacheReadInputTokens
			if evt.Usage.OutputTokens > 0 {
				r.outputTokens = evt.Usage.OutputTokens
			}
			r.hasUsage = true
		}
		created, err := r.frame(dto.ResponsesEventCreated, dto.ResponsesStreamEvent{
			Response: r.snapshot("in_progress"),
		})
		if err != nil {
			return nil, false, err
		}
		inProgress, err := r.frame(dto.ResponsesEventInProgress, dto.ResponsesStreamEvent{
			Response: r.snapshot("in_progress"),
		})
		if err != nil {
			return nil, false, err
		}
		return append(created, inProgress...), false, nil

	case canon.EventContentBlockStart:
		r.ensureIdentity()
		if evt.BlockType == canon.BlockToolUse && evt.ToolCall != nil {
			callID := evt.ToolCall.ID
			buf, err := r.ensureFunctionCall(callID, evt.ToolCall.Name)
			if err != nil {
				return nil, false, err
			}
			if evt.ToolCall.ArgumentsFragment != "" {
				r.args.WriteString(evt.ToolCall.ArgumentsFragment)
				idx := r.openSlot
				delta := evt.ToolCall.ArgumentsFragment
				d, err := r.frame(dto.ResponsesEventFunctionCallArgsDelta, dto.ResponsesStreamEvent{
					ItemID:      r.output[idx].ID,
					OutputIndex: &idx,
					Delta:       &delta,
				})
				if err != nil {
					return nil, false, err
				}
				buf = append(buf, d...)
			}
			return buf, false, nil
		}
		return nil, false, nil

	case canon.EventTextDelta:
		if evt.Text == "" {
			return nil, false, nil
		}
		r.ensureIdentity()
		buf, err := r.ensureMessage()
		if err != nil {
			return nil, false, err
		}
		r.text.WriteString(evt.Text)
		idx := r.openSlot
		zero := 0
		delta := evt.Text
		d, err := r.frame(dto.ResponsesEventOutputTextDelta, dto.ResponsesStreamEvent{
			ItemID:       r.output[idx].ID,
			OutputIndex:  &idx,
			ContentIndex: &zero,
			Delta:        &delta,
			Logprobs:     []any{},
		})
		if err != nil {
			return nil, false, err
		}
		return append(buf, d...), false, nil

	case canon.EventThinkingDelta:
		if evt.Thinking == "" {
			return nil, false, nil
		}
		r.ensureIdentity()
		buf, err := r.ensureReasoning()
		if err != nil {
			return nil, false, err
		}
		r.text.WriteString(evt.Thinking)
		idx := r.openSlot
		zero := 0
		delta := evt.Thinking
		d, err := r.frame(dto.ResponsesEventReasoningTextDelta, dto.ResponsesStreamEvent{
			ItemID:       r.output[idx].ID,
			OutputIndex:  &idx,
			SummaryIndex: &zero,
			Delta:        &delta,
		})
		if err != nil {
			return nil, false, err
		}
		return append(buf, d...), false, nil

	case canon.EventToolCallDelta:
		if evt.ToolCall == nil || evt.ToolCall.ArgumentsFragment == "" {
			return nil, false, nil
		}
		r.ensureIdentity()
		buf, err := r.ensureFunctionCall(evt.ToolCall.ID, evt.ToolCall.Name)
		if err != nil {
			return nil, false, err
		}
		r.args.WriteString(evt.ToolCall.ArgumentsFragment)
		idx := r.openSlot
		delta := evt.ToolCall.ArgumentsFragment
		d, err := r.frame(dto.ResponsesEventFunctionCallArgsDelta, dto.ResponsesStreamEvent{
			ItemID:      r.output[idx].ID,
			OutputIndex: &idx,
			Delta:       &delta,
		})
		if err != nil {
			return nil, false, err
		}
		return append(buf, d...), false, nil

	case canon.EventContentBlockStop:
		buf, err := r.closeOpen()
		if err != nil {
			return nil, false, err
		}
		return buf, false, nil

	case canon.EventPing:
		return nil, false, nil

	case canon.EventMessageDelta:
		if evt.Usage != nil {
			if evt.Usage.InputTokens > 0 {
				r.inputTokens = evt.Usage.InputTokens
			}
			if evt.Usage.CacheReadInputTokens > 0 {
				r.cacheReadInputTokens = evt.Usage.CacheReadInputTokens
			}
			if evt.Usage.OutputTokens > 0 {
				r.outputTokens = evt.Usage.OutputTokens
			}
			r.hasUsage = true
		}
		if evt.StopReason != "" {
			r.stopReason = evt.StopReason
		}
		return nil, false, nil

	case canon.EventMessageStop:
		r.ensureIdentity()
		tail, err := r.closeOpen()
		if err != nil {
			return nil, false, err
		}
		status, incomplete := responsesStatus(r.stopReason)
		typ := dto.ResponsesEventCompleted
		switch status {
		case "incomplete":
			typ = dto.ResponsesEventIncomplete
		case "failed":
			typ = dto.ResponsesEventFailed
		}
		snap := r.snapshot(status)
		snap.IncompleteDetails = incomplete
		if status == "failed" {
			snap.Error = &dto.ResponsesErrorDetail{
				Code:    "upstream_error",
				Message: "the upstream did not produce a complete response",
			}
		}
		if !r.hasUsage {
			snap.Usage = nil
		}
		final, err := r.frame(typ, dto.ResponsesStreamEvent{Response: snap})
		if err != nil {
			return nil, false, err
		}
		return append(tail, final...), true, nil

	case canon.EventError:
		if evt.Err != nil {
			return nil, false, evt.Err
		}
		return nil, false, fmt.Errorf("upstream stream error")
	}
	return nil, false, nil
}
