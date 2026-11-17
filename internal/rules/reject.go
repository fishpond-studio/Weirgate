package rules

import (
	"encoding/json"
	"fmt"
	"time"
)

type rejectConfig struct {
	StatusCode int    `json:"status_code"`
	Message    string `json:"message"`
	Until      string `json:"until"`
}

// evalReject evaluates a reject rule.
func evalReject(raw []byte, now time.Time) (hit bool, statusCode int, message string, err error) {
	var cfg rejectConfig
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return false, 0, "", fmt.Errorf("decode reject config: %w", err)
	}

	if cfg.Until != "" {
		untilTime, err := time.Parse(time.RFC3339, cfg.Until)
		if err == nil && now.After(untilTime) {
			// Rule expired
			return false, 0, "", nil
		}
	}

	status := cfg.StatusCode
	if status <= 0 {
		status = 503
	}
	msg := cfg.Message
	if msg == "" {
		msg = "channel temporarily disabled by operator"
	}

	return true, status, msg, nil
}
