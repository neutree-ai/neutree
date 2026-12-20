package alert

import (
	"context"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/klog/v2"

	"github.com/neutree-ai/neutree/internal/cron"
)

// Rule reports the alerts it currently sees. A firing alert has a zero EndsAt
// and is reported again on every evaluation, or it goes stale; a resolved one
// has an EndsAt that is not in the future.
type Rule interface {
	Name() string
	Interval() time.Duration
	// Evaluate runs one round and passes alerts to report as soon as it has
	// them, possibly several times, so a recheck inside the round is not held
	// back until the round ends. report is safe for concurrent use.
	Evaluate(ctx context.Context, report func([]PostableAlert)) error
}

// SourcePrefix marks alerts written by a rule; the source is SourcePrefix + Name().
const SourcePrefix = "core:"

// RunRule evaluates rule every Interval(), counted from the start of each round,
// until ctx ends and records the result. Rounds run one at a time, and each
// gets a context that ends at the next round's start; a late round delays the
// next instead of overlapping it.
func RunRule(ctx context.Context, rpc cron.RPCCaller, rule Rule) {
	wait.NonSlidingUntilWithContext(ctx, func(ctx context.Context) {
		ctx, cancel := context.WithTimeout(ctx, rule.Interval())
		defer cancel()

		var mu sync.Mutex

		report := func(alerts []PostableAlert) {
			if len(alerts) == 0 {
				return
			}

			mu.Lock()
			defer mu.Unlock()

			if _, err := Ingest(rpc, alerts, SourcePrefix+rule.Name()); err != nil {
				klog.Errorf("Failed to record the alerts of rule %s: %v", rule.Name(), err)
			}
		}

		if err := rule.Evaluate(ctx, report); err != nil {
			klog.Errorf("Alert rule %s failed: %v", rule.Name(), err)
		}
	}, rule.Interval())
}

// RuleInfo identifies a built-in rule and its parameters. It carries no
// display text; the UI renders it from i18n keys named after Name and AlertName.
type RuleInfo struct {
	Name string `json:"name"`
	// IntervalSeconds is how often the rule is evaluated.
	IntervalSeconds int64 `json:"interval_seconds"`
	// Params are the values the UI's sentences use, e.g. failure_threshold.
	Params map[string]int64 `json:"params"`
	Alerts []RuleAlertInfo  `json:"alerts"`
}

// RuleAlertInfo describes one alertname a rule emits.
type RuleAlertInfo struct {
	AlertName string `json:"alertname"`
	Severity  string `json:"severity"`
	// Labels are the labels that tell one alert of this name from another;
	// empty means there is at most one.
	Labels []string `json:"labels"`
}
