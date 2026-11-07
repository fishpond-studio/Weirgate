package relay

import (
	"context"

	"github.com/fishpond-studio/Weirgate/internal/channel"
	"github.com/fishpond-studio/Weirgate/internal/rules"
)

type engineAdapter struct {
	engine *rules.Engine
}

// NewRuleEngineAdapter adapts a rules.Engine to the relay.RuleEngine interface.
func NewRuleEngineAdapter(e *rules.Engine) RuleEngine {
	if e == nil {
		return NoopRuleEngine{}
	}
	return &engineAdapter{engine: e}
}

func (a *engineAdapter) Check(ctx context.Context, ch *channel.Channel, meta RuleRequestMeta) RuleDecision {
	d := a.engine.Check(ctx, ch, rules.RequestMeta{
		Model:                        meta.Model,
		IsStream:                     meta.IsStream,
		RawBodyBytes:                 meta.RawBodyBytes,
		EstimatedPromptTokens:        meta.EstimatedPromptTokens,
		Capability:                   meta.Capability,
		MaxOutputTokens:              meta.MaxOutputTokens,
		MaxOutputTokensSet:           meta.MaxOutputTokensSet,
		GlobalDefaultMaxOutputTokens: meta.GlobalDefaultMaxOutputTokens,
	})

	var gwErr *GatewayError
	if d.ErrorCode != "" {
		gwErr = &GatewayError{
			Code:    d.ErrorCode,
			Status:  d.StatusCode,
			Message: d.Message,
		}
	}

	var leases []RuleLease
	for _, l := range d.Leases {
		if l != nil {
			leases = append(leases, l)
		}
	}

	return RuleDecision{
		Allowed:      d.Allowed,
		HardReject:   d.HardReject,
		Error:        gwErr,
		Leases:       leases,
		IsProbe:      d.IsProbe,
		ProbeID:      d.ProbeID,
		OutputBudget: d.OutputBudget,
	}
}

func (a *engineAdapter) Report(channelID int64, o AttemptOutcome) {
	a.engine.Report(channelID, rules.Outcome{
		StatusCode: o.StatusCode,
		EndReason:  string(o.EndReason),
		Latency:    o.Latency,
		Err:        o.Err,
	})
}

// ReportForProbe reports an outcome attributed to a specific probe admission.
func (a *engineAdapter) ReportForProbe(channelID int64, o AttemptOutcome, probeID uint64) {
	a.engine.ReportForProbe(channelID, rules.Outcome{
		StatusCode: o.StatusCode,
		EndReason:  string(o.EndReason),
		Latency:    o.Latency,
		Err:        o.Err,
	}, probeID)
}
