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

// CanonToGeminiRequest converts a canonical ChatRequest into a GeminiRequest.
func CanonToGeminiRequest(req *canon.ChatRequest) (*dto.GeminiRequest, error) {
	if req == nil {
		return nil, newClientErr(ErrInvalidJSON, "canon request is nil")
	}
	if req.Seed != nil {
		return nil, newUnsupportedParamErr("seed", "gemini")
	}
	if req.PresencePenalty != nil {
		return nil, newUnsupportedParamErr("presence_penalty", "gemini")
	}
	if req.FrequencyPenalty != nil {
		return nil, newUnsupportedParamErr("frequency_penalty", "gemini")
	}
	if req.ResponseFormat != nil && req.ResponseFormat.Type != "" && req.ResponseFormat.Type != "text" {
		return nil, newUnsupportedParamErr("response_format", "gemini")
	}
	if isNonNullJSON(req.Thinking) {
		return nil, newUnsupportedParamErr("thinking", "gemini")
	}

	out := &dto.GeminiRequest{}

	if len(req.System) > 0 {
		parts := canonBlocksToGeminiParts(req.System, nil)
		if len(parts) > 0 {
			out.SystemInstruction = &dto.GeminiContent{Parts: parts}
		}
	}

	toolNames := collectToolCallNames(req.Messages)
	for _, m := range req.Messages {
		role := "user"
		if m.Role == canon.RoleAssistant {
			role = "model"
		}
		parts := canonBlocksToGeminiParts(m.Content, toolNames)
		if len(parts) == 0 {
			empty := ""
			parts = []dto.GeminiPart{{Text: &empty}}
		}
		if len(out.Contents) > 0 && out.Contents[len(out.Contents)-1].Role == role {
			last := &out.Contents[len(out.Contents)-1]
			last.Parts = append(last.Parts, parts...)
			continue
		}
		out.Contents = append(out.Contents, dto.GeminiContent{
			Role:  role,
			Parts: parts,
		})
	}
	if len(out.Contents) > 0 && out.Contents[0].Role != "user" {
		empty := ""
		out.Contents = append([]dto.GeminiContent{{
			Role:  "user",
			Parts: []dto.GeminiPart{{Text: &empty}},
		}}, out.Contents...)
	}

	if req.Temperature != nil || req.TopP != nil || req.TopK != nil || req.MaxTokens != nil || len(req.Stop) > 0 {
		out.GenerationConfig = &dto.GeminiGenerationConfig{
			Temperature:     req.Temperature,
			TopP:            req.TopP,
			TopK:            req.TopK,
			MaxOutputTokens: req.MaxTokens,
		}
		if len(req.Stop) > 0 {
			out.GenerationConfig.StopSequences = append([]string(nil), req.Stop...)
		}
	}

	if len(req.Tools) > 0 {
		decls := make([]dto.GeminiFunctionDeclaration, 0, len(req.Tools))
		for _, t := range req.Tools {
			decls = append(decls, dto.GeminiFunctionDeclaration{
				Name:        t.Name,
				Description: t.Description,
				Parameters:  t.InputSchema,
			})
		}
		out.Tools = []dto.GeminiTool{{FunctionDeclarations: decls}}
	}

	if req.ToolChoice != nil {
		tc, err := canonToolChoiceToGemini(req.ToolChoice)
		if err != nil {
			return nil, err
		}
		out.ToolConfig = tc
	}

	return out, nil
}

func collectToolCallNames(msgs []canon.Message) map[string]string {
	names := make(map[string]string)
	for _, m := range msgs {
		for _, b := range m.Content {
			if b.Type == canon.BlockToolUse && b.ToolUse != nil && b.ToolUse.ID != "" && b.ToolUse.Name != "" {
				names[b.ToolUse.ID] = b.ToolUse.Name
			}
		}
	}
	return names
}

func canonBlocksToGeminiParts(blocks []canon.ContentBlock, toolNames map[string]string) []dto.GeminiPart {
	parts := make([]dto.GeminiPart, 0, len(blocks))
	for _, b := range blocks {
		switch b.Type {
		case canon.BlockText:
			txt := b.Text
			parts = append(parts, dto.GeminiPart{Text: &txt})

		case canon.BlockImage:
			if b.Image == nil {
				continue
			}
			if len(b.Image.Data) > 0 {
				mt := b.Image.MediaType
				if mt == "" {
					mt = "image/png"
				}
				parts = append(parts, dto.GeminiPart{
					InlineData: &dto.GeminiInlineData{
						MimeType: mt,
						Data:     base64.StdEncoding.EncodeToString(b.Image.Data),
					},
				})
			} else if b.Image.URL != "" {
				parts = append(parts, dto.GeminiPart{
					FileData: &dto.GeminiFileData{
						MimeType: b.Image.MediaType,
						FileURI:  b.Image.URL,
					},
				})
			}

		case canon.BlockToolUse:
			if b.ToolUse == nil {
				continue
			}
			parts = append(parts, dto.GeminiPart{
				FunctionCall: &dto.GeminiFunctionCall{
					Name: b.ToolUse.Name,
					Args: ensureJSONObject(b.ToolUse.Input),
				},
			})

		case canon.BlockToolResult:
			if b.ToolResult == nil {
				continue
			}
			name := b.ToolResult.Name
			if name == "" && toolNames != nil {
				name = toolNames[b.ToolResult.ToolUseID]
			}
			if name == "" {
				name = b.ToolResult.ToolUseID
			}
			parts = append(parts, dto.GeminiPart{
				FunctionResponse: &dto.GeminiFunctionResponse{
					Name:     name,
					Response: buildGeminiFunctionResponseObj(b.ToolResult),
				},
			})

		case canon.BlockThinking:
			if b.Thinking == nil {
				continue
			}
			th := b.Thinking.Text
			parts = append(parts, dto.GeminiPart{
				Text:    &th,
				Thought: true,
			})
		}
	}
	return parts
}

func buildGeminiFunctionResponseObj(tr *canon.ToolResult) json.RawMessage {
	var texts []string
	for _, b := range tr.Content {
		if b.Type == canon.BlockText {
			texts = append(texts, b.Text)
		}
	}
	joined := strings.Join(texts, "\n")
	trimmed := bytes.TrimSpace([]byte(joined))
	if len(trimmed) > 0 && trimmed[0] == '{' && json.Valid(trimmed) {
		return json.RawMessage(trimmed)
	}
	key := "result"
	if tr.IsError {
		key = "error"
	}
	encoded, _ := json.Marshal(map[string]any{key: joined})
	return encoded
}

func canonToolChoiceToGemini(tc *canon.ToolChoice) (*dto.GeminiToolConfig, error) {
	switch tc.Mode {
	case canon.ToolChoiceAuto:
		return &dto.GeminiToolConfig{
			FunctionCallingConfig: &dto.GeminiFunctionCallingConfig{Mode: "AUTO"},
		}, nil
	case canon.ToolChoiceNone:
		return &dto.GeminiToolConfig{
			FunctionCallingConfig: &dto.GeminiFunctionCallingConfig{Mode: "NONE"},
		}, nil
	case canon.ToolChoiceRequired:
		return &dto.GeminiToolConfig{
			FunctionCallingConfig: &dto.GeminiFunctionCallingConfig{Mode: "ANY"},
		}, nil
	case canon.ToolChoiceSpecific:
		return &dto.GeminiToolConfig{
			FunctionCallingConfig: &dto.GeminiFunctionCallingConfig{
				Mode:                 "ANY",
				AllowedFunctionNames: []string{tc.Name},
			},
		}, nil
	default:
		return nil, newClientErr(ErrUnsupportedParameter, fmt.Sprintf("unsupported tool_choice mode %q", tc.Mode))
	}
}

// CanonToGeminiResponse converts a canonical ChatResponse into Gemini format.
func CanonToGeminiResponse(resp *canon.ChatResponse) (*dto.GeminiResponse, error) {
	if resp == nil {
		return nil, newClientErr(ErrInvalidJSON, "nil canon response")
	}
	parts := canonBlocksToGeminiParts(resp.Content, nil)
	return &dto.GeminiResponse{
		ResponseID:   resp.ID,
		ModelVersion: resp.Model,
		Candidates: []dto.GeminiCandidate{{
			Index: 0,
			Content: dto.GeminiContent{
				Role:  "model",
				Parts: parts,
			},
			FinishReason: mapCanonStopToGemini(resp.StopReason),
		}},
		UsageMetadata: &dto.GeminiUsageMetadata{
			PromptTokenCount:        resp.Usage.InputTokens,
			CandidatesTokenCount:    resp.Usage.OutputTokens,
			TotalTokenCount:         resp.Usage.TotalTokens(),
			CachedContentTokenCount: resp.Usage.CacheReadInputTokens,
		},
	}, nil
}

func mapCanonStopToGemini(reason canon.StopReason) string {
	switch reason {
	case canon.StopReasonLength:
		return "MAX_TOKENS"
	case canon.StopReasonContentFilter:
		return "SAFETY"
	case canon.StopReasonError:
		return "OTHER"
	default:
		return "STOP"
	}
}

// CanonToGeminiEmbeddingRequest converts a canonical EmbeddingRequest into a
// Gemini batchEmbedContents payload.
//
// EncodingFormat needs no translation: Gemini always returns float vectors, and
// CanonToOpenAIEmbeddingResponse re-encodes them as base64 for the client when
// that format was requested.
func CanonToGeminiEmbeddingRequest(req *canon.EmbeddingRequest, upstreamModel string) (*dto.GeminiEmbedBatchRequest, error) {
	if req == nil {
		return nil, newClientErr(ErrInvalidJSON, "nil canon embedding request")
	}
	modelPath := upstreamModel
	if !strings.HasPrefix(modelPath, "models/") {
		modelPath = "models/" + modelPath
	}
	items := make([]dto.GeminiEmbedContentRequest, 0, len(req.Inputs))
	for _, in := range req.Inputs {
		text := in
		items = append(items, dto.GeminiEmbedContentRequest{
			Model: modelPath,
			Content: dto.GeminiContent{
				Parts: []dto.GeminiPart{{Text: &text}},
			},
		})
	}
	return &dto.GeminiEmbedBatchRequest{Requests: items}, nil
}
