package rules

import (
	"github.com/neutree-ai/neutree/internal/alert"
)

// Builtin describes every rule neutree-core can run, whether or not this
// deployment turned it on.
func Builtin() []alert.RuleInfo {
	return []alert.RuleInfo{endpointUnavailableInfo()}
}

func endpointUnavailableInfo() alert.RuleInfo {
	return alert.RuleInfo{
		Name:            EndpointUnavailableRule,
		IntervalSeconds: int64(probeInterval.Seconds()),
		Params: map[string]int64{
			"failure_threshold":        probeFailureThreshold,
			"timeout_seconds":          int64(probeTimeout.Seconds()),
			"recheck_interval_seconds": int64(recheckInterval.Seconds()),
		},
		Alerts: []alert.RuleAlertInfo{
			{
				AlertName: AlertEndpointUnavailable,
				Severity:  severityCritical,
				Labels:    []string{alert.LabelWorkspace, alert.LabelEndpoint},
			},
			{
				AlertName: AlertGatewayUnreachable,
				Severity:  severityCritical,
				Labels:    []string{},
			},
		},
	}
}
