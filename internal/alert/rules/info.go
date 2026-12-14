package rules

import (
	"fmt"

	"github.com/neutree-ai/neutree/internal/alert"
)

// Builtin describes every rule neutree-core can run, whether or not this
// deployment turned it on.
func Builtin() []alert.RuleInfo {
	return []alert.RuleInfo{endpointUnavailableInfo()}
}

func endpointUnavailableInfo() alert.RuleInfo {
	return alert.RuleInfo{
		Name:   EndpointUnavailableRule,
		Source: alert.SourcePrefix + EndpointUnavailableRule,
		Description: "Sends a minimal inference request to every running endpoint through the gateway, " +
			"the path users take. Runs only when neutree-core has a gateway to probe through.",
		IntervalSeconds: int64(probeInterval.Seconds()),
		Alerts: []alert.RuleAlertInfo{
			{
				AlertName: AlertEndpointUnavailable,
				Severity:  severityCritical,
				Labels:    []string{alert.LabelWorkspace, LabelEndpoint},
				FireCondition: fmt.Sprintf("%d consecutive probes fail or take longer than %s.",
					probeFailureThreshold, probeTimeout),
				ResolveCondition: "One probe succeeds, or the endpoint is paused, scaled to zero or deleted.",
			},
			{
				AlertName: AlertGatewayUnreachable,
				Severity:  severityCritical,
				Labels:    []string{},
				FireCondition: fmt.Sprintf("%d consecutive gateway checks fail. Endpoint probes pause meanwhile.",
					probeFailureThreshold),
				ResolveCondition: "One gateway check succeeds.",
			},
		},
	}
}
