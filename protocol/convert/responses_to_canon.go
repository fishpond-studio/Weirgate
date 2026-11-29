package convert

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/tidwall/gjson"

	"github.com/fishpond-studio/Weirgate/protocol/canon"
	"github.com/fishpond-studio/Weirgate/protocol/dto"
)

// ParseOpenAIResponsesRequest decodes and validates a raw POST /v1/responses body.
func ParseOpenAIResponsesRequest(raw []byte) (*dto.ResponsesRequest, error) {
	if !gjson.ValidBytes(raw) {
		return nil, newClientErr(ErrInvalidJSON, "malformed JSON request body")
	}
	var req dto.ResponsesRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return nil, newClientErr(ErrInvalidJSON, fmt.Sprintf("invalid OpenAI responses request: %v", err))
	}
	if err := ValidateOpenAIResponsesRequest(&req); err != nil {
		return nil, err
	}
	return &req, nil
}

// ValidateOpenAIResponsesRequest checks Responses request boundaries and rejects
// the parameters a stateless gateway cannot honor.
func ValidateOpenAIResponsesRequest(req *dto.ResponsesRequest) error {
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

	// previous_response_id resolves against OpenAI's server-side response store.
	// The gateway keeps no such state, so honoring it is impossible; failing
	// loudly beats silently dropping the conversation the client meant to continue.
	if strings.TrimSpace(req.PreviousResponseID) != "" {
		return newClientErr(ErrUnsupportedParameter,
			"previous_response_id is not supported: the gateway does not store responses")
	}
	for _, p := range []struct {
		name string
		raw  json.RawMessage
	}{
		{"background", req.Background},
		{"conversation", req.Conversation},
		{"prompt", req.Prompt},
		{"max_tool_calls", req.MaxToolCalls},
		{"top_logprobs", req.TopLogprobs},
	} {
		if isNonNullJSON(p.raw) {
			return newClientErr(ErrUnsupportedParameter, fmt.Sprintf("%s is not supported", p.name))
		}
	}

	if err := validateMaxTokens(req.MaxOutputTokens, "max_output_tokens"); err != nil {
		return err
	}
	if req.Temperature != nil && (*req.Temperature < 0 || *req.Temperature > 2) {
		return newClientErr(ErrInvalidTemperature, "temperature must be between 0 and 2")
	}
	if req.TopP != nil && (*req.TopP <= 0 || *req.TopP > 1) {
		return newClientErr(ErrInvalidTopP, "top_p must be in (0, 1]")
	}
	if req.Truncation != "" && req.Truncation != "auto" && req.Truncation != "disabled" {
		return newClientErr(ErrUnsupportedParameter, fmt.Sprintf("unsupported truncation %q", req.Truncation))
	}
	if req.Text != nil && req.Text.Format != nil {
		f := req.Text.Format
		switch f.Type {
		case "", "text", "json_object":
		case "json_schema":
			// Responses requires both fields; forwarding a schema-less format
			// would make the upstream reject the relayed chat completion request.
			if strings.TrimSpace(f.Name) == "" {
				return newClientErr(ErrInvalidResponseFormat,
					"text.format.name is required for json_schema")
			}
			if !isNonNullJSON(f.Schema) {
				return newClientErr(ErrInvalidResponseFormat,
					"text.format.schema is required for json_schema")
			}
		default:
			return newClientErr(ErrInvalidResponseFormat,
				fmt.Sprintf("unsupported text.format.type %q", f.Type))
		}
	}

	if len(req.Tools) > MaxToolsCount {
		return newClientErr(ErrTooManyTools, "tools must contain at most 128 items")
	}
	for i := range req.Tools {
		t := &req.Tools[i]
		if t.Type == "" {
			t.Type = "function"
		}
		switch t.Type {
		case "function":
			if strings.TrimSpace(t.Name) == "" {
				return newClientErr(ErrMissingToolName, fmt.Sprintf("tools[%d].name is required", i))
			}
		case "custom":
			// A custom tool's text grammar lives in `format`, which canonical
			// form has no place for.
			return newClientErr(ErrInvalidToolType, fmt.Sprintf("tools[%d].type %q is not supported", i, t.Type))
		default:
			// web_search, file_search, code_interpreter, computer_use, mcp and
			// friends execute inside OpenAI's own infrastructure.
			return newClientErr(ErrInvalidToolType,
				fmt.Sprintf("tools[%d].type %q is a hosted tool and cannot be relayed", i, t.Type))
		}
	}
	return nil
}

// OpenAIResponsesRequestToCanon converts a Responses request into canonical form.
//
// `reasoning.effort` is forwarded; `reasoning.summary` has no canonical
// equivalent. Parameters with no canonical equivalent that do not change
// generation semantics (store, include, stream_options, metadata, service_tier,
// prompt_cache_key, safety_identifier, truncation, parallel_tool_calls) are
// accepted and dropped; see docs/02-api-contract.md.
func OpenAIResponsesRequestToCanon(req *dto.ResponsesRequest) (*canon.ChatRequest, error) {
	if err := ValidateOpenAIResponsesRequest(req); err != nil {
		return nil, err
	}

	out := &canon.ChatRequest{
		Model:       strings.TrimSpace(req.Model),
		MaxTokens:   req.MaxOutputTokens,
		Temperature: req.Temperature,
		TopP:        req.TopP,
		Stream:      req.Stream,
	}
	if req.Reasoning != nil {
		out.ReasoningEffort = strings.TrimSpace(req.Reasoning.Effort)
	}
	if strings.TrimSpace(req.Instructions) != "" {
		out.System = append(out.System, canon.TextBlock(req.Instructions))
	}
	if rf, err := responsesTextFormatToCanon(req.Text); err != nil {
		return nil, err
	} else if rf != nil {
		out.ResponseFormat = rf
	}

	items, plain, err := dto.ParseResponsesInput(req.Input)
	if err != nil {
		return nil, newClientErr(ErrInvalidJSON, err.Error())
	}
	if plain != "" {
		out.Messages = append(out.Messages, canon.Message{
			Role:    canon.RoleUser,
			Content: []canon.ContentBlock{canon.TextBlock(plain)},
		})
	}
	for i := range items {
		if err := responsesInputItemToCanon(&items[i], i, out); err != nil {
			return nil, err
		}
	}
	if len(out.Messages) == 0 {
		return nil, newClientErr(ErrMissingMessages, "input must not be empty")
	}
	if len(out.Messages) > MaxMessagesCount {
		return nil, newClientErr(ErrTooManyMessages, "input must contain at most 10000 items")
	}

	if len(req.Tools) > 0 {
		out.Tools = make([]canon.Tool, 0, len(req.Tools))
		for _, t := range req.Tools {
			schema := t.Parameters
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
		tc, err := parseResponsesToolChoice(req.ToolChoice)
		if err != nil {
			return nil, err
		}
		out.ToolChoice = tc
	}
	return out, nil
}

// responsesInputItemToCanon appends one input item to out. function_call items
// attach to the trailing assistant turn because canonical form has no
// standalone tool-call message, mirroring how OpenAI chat completions groups
// tool_calls inside an assistant message.
func responsesInputItemToCanon(item *dto.ResponsesInputItem, i int, out *canon.ChatRequest) error {
	typ := item.Type
	if typ == "" {
		typ = "message"
	}
	switch typ {
	case "message":
		blocks, err := parseResponsesContent(item.Content, i)
		if err != nil {
			return err
		}
		switch item.Role {
		case "system", "developer":
			out.System = append(out.System, blocks...)
		case "user":
			out.Messages = append(out.Messages, canon.Message{Role: canon.RoleUser, Content: blocks})
		case "assistant":
			out.Messages = append(out.Messages, canon.Message{Role: canon.RoleAssistant, Content: blocks})
		default:
			return newClientErr(ErrInvalidRole,
				fmt.Sprintf("input[%d] has unsupported role %q", i, item.Role))
		}

	case "function_call":
		id := item.CallID
		if id == "" {
			id = item.ID
		}
		if id == "" {
			id = fmt.Sprintf("call_%d_%s", i, item.Name)
		}
		block := canon.ContentBlock{
			Type: canon.BlockToolUse,
			ToolUse: &canon.ToolUse{
				ID:    id,
				Name:  item.Name,
				Input: ensureJSONObject(json.RawMessage(item.Arguments)),
			},
		}
		if n := len(out.Messages); n > 0 && out.Messages[n-1].Role == canon.RoleAssistant {
			out.Messages[n-1].Content = append(out.Messages[n-1].Content, block)
		} else {
			out.Messages = append(out.Messages, canon.Message{
				Role:    canon.RoleAssistant,
				Content: []canon.ContentBlock{block},
			})
		}

	case "function_call_output":
		if strings.TrimSpace(item.CallID) == "" {
			return newClientErr(ErrMissingToolCallID,
				fmt.Sprintf("input[%d] of type function_call_output requires call_id", i))
		}
		blocks, err := parseResponsesContent(item.Output, i)
		if err != nil {
			return err
		}
		out.Messages = append(out.Messages, canon.Message{
			Role: canon.RoleTool,
			Content: []canon.ContentBlock{{
				Type: canon.BlockToolResult,
				ToolResult: &canon.ToolResult{
					ToolUseID: item.CallID,
					Content:   blocks,
				},
			}},
		})

	case "reasoning":
		// Reasoning items are replay artifacts. Canonical form can carry them,
		// but an OpenAI upstream rejects `thinking`, so dropping them keeps the
		// request routable to every upstream.
		return nil

	case "item_reference":
		return newClientErr(ErrUnsupportedParameter,
			fmt.Sprintf("input[%d] of type item_reference is not supported: the gateway does not store responses", i))

	default:
		return newClientErr(ErrInvalidJSON, fmt.Sprintf("input[%d] has unsupported type %q", i, item.Type))
	}
	return nil
}

// parseResponsesContent decodes a string or content-part array into canonical blocks.
func parseResponsesContent(raw json.RawMessage, i int) ([]canon.ContentBlock, error) {
	if !isNonNullJSON(raw) {
		return nil, nil
	}
	trimmed := []byte(strings.TrimSpace(string(raw)))
	if trimmed[0] == '"' {
		var s string
		if err := json.Unmarshal(trimmed, &s); err != nil {
			return nil, newClientErr(ErrInvalidJSON, fmt.Sprintf("input[%d].content must be a string or an array", i))
		}
		return []canon.ContentBlock{canon.TextBlock(s)}, nil
	}
	var parts []dto.ResponsesContentPart
	if err := json.Unmarshal(trimmed, &parts); err != nil {
		return nil, newClientErr(ErrInvalidJSON, fmt.Sprintf("input[%d].content must be a string or an array", i))
	}
	blocks := make([]canon.ContentBlock, 0, len(parts))
	for j := range parts {
		p := &parts[j]
		switch p.Type {
		case "input_text", "output_text", "text":
			blocks = append(blocks, canon.TextBlock(p.Text))
		case "input_image":
			if p.ImageURL == "" {
				return nil, newClientErr(ErrInvalidJSON,
					fmt.Sprintf("input[%d].content[%d] of type input_image requires image_url", i, j))
			}
			src, err := parseImageURI(p.ImageURL)
			if err != nil {
				return nil, err
			}
			blocks = append(blocks, canon.ContentBlock{Type: canon.BlockImage, Image: src})
		case "input_file":
			return nil, newClientErr(ErrUnsupportedParameter,
				fmt.Sprintf("input[%d].content[%d] of type input_file is not supported", i, j))
		default:
			return nil, newClientErr(ErrInvalidJSON,
				fmt.Sprintf("input[%d].content[%d] has unsupported type %q", i, j, p.Type))
		}
	}
	return blocks, nil
}

// responsesTextFormatToCanon maps `text.format` onto the canonical response
// format. The schema is rewrapped into the `{name, description, schema, strict}`
// object chat completions uses, so every upstream converter keeps working.
func responsesTextFormatToCanon(text *dto.ResponsesText) (*canon.ResponseFormat, error) {
	if text == nil || text.Format == nil {
		return nil, nil
	}
	f := text.Format
	switch f.Type {
	case "", "text":
		return nil, nil
	case "json_object":
		return &canon.ResponseFormat{Type: "json_object"}, nil
	case "json_schema":
		wrapped := map[string]any{}
		if f.Name != "" {
			wrapped["name"] = f.Name
		}
		if f.Description != "" {
			wrapped["description"] = f.Description
		}
		if isNonNullJSON(f.Schema) {
			wrapped["schema"] = f.Schema
		}
		if f.Strict != nil {
			wrapped["strict"] = *f.Strict
		}
		b, err := json.Marshal(wrapped)
		if err != nil {
			return nil, newClientErr(ErrInvalidResponseFormat, "invalid text.format.schema")
		}
		return &canon.ResponseFormat{Type: "json_schema", JSONSchema: b}, nil
	default:
		return nil, newClientErr(ErrInvalidResponseFormat, fmt.Sprintf("unsupported text.format.type %q", f.Type))
	}
}

// parseResponsesToolChoice handles the string forms plus the flat function
// object form ({"type":"function","name":...}) that Responses uses.
func parseResponsesToolChoice(raw json.RawMessage) (*canon.ToolChoice, error) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return nil, nil
	}
	if trimmed[0] == '"' {
		var s string
		if err := json.Unmarshal([]byte(trimmed), &s); err != nil {
			return nil, newClientErr(ErrInvalidJSON, "tool_choice must be a string or an object")
		}
		switch s {
		case "auto":
			return &canon.ToolChoice{Mode: canon.ToolChoiceAuto}, nil
		case "none":
			return &canon.ToolChoice{Mode: canon.ToolChoiceNone}, nil
		case "required":
			return &canon.ToolChoice{Mode: canon.ToolChoiceRequired}, nil
		default:
			return nil, newClientErr(ErrInvalidJSON, fmt.Sprintf("unsupported tool_choice %q", s))
		}
	}
	var obj struct {
		Type          string          `json:"type"`
		Name          string          `json:"name"`
		AllowedTools  json.RawMessage `json:"allowed_tools"`
		ToolSelection json.RawMessage `json:"tool_selection"`
		Mode          string          `json:"mode"`
	}
	if err := json.Unmarshal([]byte(trimmed), &obj); err != nil {
		return nil, newClientErr(ErrInvalidJSON, "tool_choice must be a string or an object")
	}
	switch obj.Type {
	case "function":
		if strings.TrimSpace(obj.Name) == "" {
			return nil, newClientErr(ErrMissingToolName, "tool_choice.name is required")
		}
		return &canon.ToolChoice{Mode: canon.ToolChoiceSpecific, Name: obj.Name}, nil
	case "allowed_tools":
		return nil, newClientErr(ErrUnsupportedParameter, "tool_choice of type allowed_tools is not supported")
	case "custom":
		return nil, newClientErr(ErrUnsupportedParameter, "tool_choice of type custom is not supported")
	default:
		return nil, newClientErr(ErrInvalidJSON, fmt.Sprintf("unsupported tool_choice.type %q", obj.Type))
	}
}
