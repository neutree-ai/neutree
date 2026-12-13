// Package rules runs the alert rules neutree-core evaluates itself.
package rules

import (
	"context"
	"time"

	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/klog/v2"

	"github.com/neutree-ai/neutree/internal/alert"
)

// Rule reports the alerts it currently sees. A firing alert has a zero EndsAt
// and is reported again on every evaluation, or it goes stale; a resolved one
// has an EndsAt that is not in the future.
type Rule interface {
	Name() string
	Interval() time.Duration
	Evaluate(ctx context.Context) ([]alert.PostableAlert, error)
}

// SourcePrefix marks alerts written by a rule; the source is SourcePrefix + Name().
const SourcePrefix = "core:"

// Run evaluates rule every Interval(), counted from the start of each round,
// until ctx ends and records the result. Rounds run one at a time, and each
// gets a context that ends at the next round's start; a late round delays the
// next instead of overlapping it.
func Run(ctx context.Context, rpc alert.RPCCaller, rule Rule) {
	wait.NonSlidingUntilWithContext(ctx, func(ctx context.Context) {
		ctx, cancel := context.WithTimeout(ctx, rule.Interval())
		defer cancel()

		alerts, err := rule.Evaluate(ctx)
		if err != nil {
			klog.Errorf("Alert rule %s failed: %v", rule.Name(), err)
		}

		if len(alerts) == 0 {
			return
		}

		if _, err := alert.Ingest(rpc, alerts, SourcePrefix+rule.Name()); err != nil {
			klog.Errorf("Failed to record the alerts of rule %s: %v", rule.Name(), err)
		}
	}, rule.Interval())
}
