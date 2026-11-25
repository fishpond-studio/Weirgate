package relay

import (
	"encoding/json"

	"github.com/fishpond-studio/Weirgate/internal/channel"
	"github.com/fishpond-studio/Weirgate/protocol/canon"
	"github.com/fishpond-studio/Weirgate/protocol/convert"
	"github.com/fishpond-studio/Weirgate/protocol/dto"
)

// canPassthroughChat reports whether the inbound request can take the raw-JSON
// passthrough fast path to ch without losing protocol semantics.
func canPassthroughChat(reqCtx *RequestContext, ch *channel.Channel) bool {
	if reqCtx == nil || ch == nil || len(reqCtx.RawBody) == 0 {
		return false
	}
	switch {
	case reqCtx.EntryProtocol == EntryOpenAI && ch.Type == channel.ProtocolOpenAI:
		return true
	case reqCtx.EntryProtocol == EntryAnthropic && ch.Type == channel.ProtocolClaude:
		clReq, ok := reqCtx.Parsed.(*dto.ClaudeRequest)
		return ok && convert.CanPassthroughClaude(clReq)
	default:
		return false
	}
}

// buildPassthroughChatBody rewrites only the minimum required fields (upstream
// model name, resolved output budget, OpenAI default tool types, stream usage
// flag) while keeping unknown vendor extension fields untouched.
//
// outputBudget is the value admission reserved for this request; when it is
// positive it is written into the upstream body so the upstream cannot generate
// more than the context limit allowed for.
func buildPassthroughChatBody(reqCtx *RequestContext, upstreamModel string, outputBudget int) ([]byte, error) {
	switch reqCtx.EntryProtocol {
	case EntryOpenAI:
		return convert.RewriteOpenAIPassthrough(reqCtx.RawBody, upstreamModel, reqCtx.IsStream, outputBudget)
	case EntryAnthropic:
		return convert.RewriteClaudePassthrough(reqCtx.RawBody, upstreamModel, outputBudget)
	default:
		return nil, &GatewayError{
			Code:    "conversion_error",
			Status:  500,
			Message: "unsupported passthrough protocol",
		}
	}
}

// extractPassthroughChatUsage extracts token counts from a non-streaming
// passthrough response body without failing if optional fields are absent.
func extractPassthroughChatUsage(entry EntryProtocol, body []byte) canon.Usage {
	switch entry {
	case EntryOpenAI:
		var resp struct {
			Usage *dto.OpenAIUsage `json:"usage"`
		}
		if json.Unmarshal(body, &resp) == nil && resp.Usage != nil {
			return canon.Usage{
				InputTokens:          resp.Usage.PromptTokens,
				OutputTokens:         resp.Usage.CompletionTokens,
				CacheReadInputTokens: resp.Usage.CachedPromptTokens(),
			}
		}
	case EntryAnthropic:
		var resp struct {
			Usage *dto.ClaudeUsage `json:"usage"`
		}
		if json.Unmarshal(body, &resp) == nil && resp.Usage != nil {
			return canon.Usage{
				InputTokens:              resp.Usage.InputTokens,
				OutputTokens:             resp.Usage.OutputTokens,
				CacheReadInputTokens:     resp.Usage.CacheReadInputTokens,
				CacheCreationInputTokens: resp.Usage.CacheCreationInputTokens,
			}
		}
	}
	return canon.Usage{}
}
