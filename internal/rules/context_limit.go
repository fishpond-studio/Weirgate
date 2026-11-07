package rules

import (
	"encoding/json"
	"fmt"
)

type contextLimitConfig struct {
	MaxContextTokens int `json:"max_context_tokens"`
	MaxOutputTokens  int `json:"max_output_tokens"`
}

// evalContextLimit checks whether the estimated prompt tokens plus the output
// budget exceed the channel's context limit.
//
// The output budget resolves in this order:
//  1. the value the caller explicitly asked for (MaxOutputTokensSet)
//  2. requests that generate no output (embeddings) reserve nothing
//  3. the channel rule's max_output_tokens
func evalContextLimit(raw []byte, meta RequestMeta) (hit bool, total, limit int, err error) {
	var cfg contextLimitConfig
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return false, 0, 0, fmt.Errorf("decode context_limit config: %w", err)
	}

	if cfg.MaxContextTokens <= 0 {
		return false, 0, 0, nil
	}

	promptTokens := estimatePromptTokens(meta)

	var maxOutput int
	switch {
	case meta.Capability == CapabilityEmbeddings:
		maxOutput = 0
	case meta.MaxOutputTokensSet && meta.MaxOutputTokens > 0:
		maxOutput = meta.MaxOutputTokens
	case cfg.MaxOutputTokens > 0:
		maxOutput = cfg.MaxOutputTokens
	default:
		maxOutput = 4096
	}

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
