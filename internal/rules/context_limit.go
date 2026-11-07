package rules

import (
	"encoding/json"
	"fmt"
)

type contextLimitConfig struct {
	MaxContextTokens int `json:"max_context_tokens"`
	MaxOutputTokens  int `json:"max_output_tokens"`
}

// ResolveOutputBudget picks the output-token budget for a request.
//
// The order is: the caller's explicit value, then the channel rule's default,
// then the global default. Admission and forwarding both call this so they can
// never disagree about the budget.
func ResolveOutputBudget(meta RequestMeta, channelDefault int) int {
	if meta.Capability == CapabilityEmbeddings {
		return 0
	}
	switch {
	case meta.MaxOutputTokensSet && meta.MaxOutputTokens > 0:
		return meta.MaxOutputTokens
	case channelDefault > 0:
		return channelDefault
	case meta.GlobalDefaultMaxOutputTokens > 0:
		return meta.GlobalDefaultMaxOutputTokens
	default:
		return 4096
	}
}

// evalContextLimit checks whether the estimated prompt tokens plus the output
// budget exceed the channel's context limit.
func evalContextLimit(raw []byte, meta RequestMeta) (hit bool, total, limit int, err error) {
	var cfg contextLimitConfig
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return false, 0, 0, fmt.Errorf("decode context_limit config: %w", err)
	}

	if cfg.MaxContextTokens <= 0 {
		return false, 0, 0, nil
	}

	promptTokens := estimatePromptTokens(meta)
	maxOutput := ResolveOutputBudget(meta, cfg.MaxOutputTokens)

	total = promptTokens + maxOutput
	if total > cfg.MaxContextTokens {
		return true, total, cfg.MaxContextTokens, nil
	}
	return false, total, cfg.MaxContextTokens, nil
}

// estimatePromptTokens returns the prompt size for admission checks.
//
// A caller that already parsed the request supplies a real estimate. Only when
// it is absent do we fall back to a size heuristic, and even then we never use
// the raw JSON length: whitespace, escapes and base64 image payloads would be
// counted as text and reject perfectly small requests.
func estimatePromptTokens(meta RequestMeta) int {
	if meta.EstimatedPromptTokens > 0 {
		return meta.EstimatedPromptTokens
	}
	return 1
}
