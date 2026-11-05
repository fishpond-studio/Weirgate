package rules

import (
	"encoding/json"
	"fmt"
)

type contextLimitConfig struct {
	MaxContextTokens int `json:"max_context_tokens"`
	MaxOutputTokens  int `json:"max_output_tokens"`
}

// evalContextLimit checks whether the estimated prompt tokens + requested output tokens
// exceed the channel's configured context token limit.
func evalContextLimit(raw []byte, meta RequestMeta) (hit bool, total, limit int, err error) {
	var cfg contextLimitConfig
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return false, 0, 0, fmt.Errorf("decode context_limit config: %w", err)
	}

	if cfg.MaxContextTokens <= 0 {
		return false, 0, 0, nil
	}

	promptTokens := meta.EstimatedPromptTokens
	if promptTokens <= 0 && meta.RawBodyBytes > 0 {
		// Conservative heuristic estimate: ~2 bytes per token for mixed CJK/ASCII payloads.
		promptTokens = meta.RawBodyBytes / 2
		if promptTokens == 0 {
			promptTokens = 1
		}
	}

	maxOutput := meta.MaxOutputTokens
	if maxOutput <= 0 && cfg.MaxOutputTokens > 0 {
		maxOutput = cfg.MaxOutputTokens
	}
	if maxOutput <= 0 {
		maxOutput = 4096
	}

	total = promptTokens + maxOutput
	if total > cfg.MaxContextTokens {
		return true, total, cfg.MaxContextTokens, nil
	}
	return false, total, cfg.MaxContextTokens, nil
}
