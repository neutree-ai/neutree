package alert

import (
	"context"
	"time"

	"k8s.io/klog/v2"

	"github.com/neutree-ai/neutree/internal/cron"
)

const (
	staleInterval   = 30 * time.Second
	cleanupInterval = 5 * time.Minute

	batchSize  = 1000
	maxBatches = 100
)

// Stale alerts are kept until they are closed; only finished history expires.
var cleanupJobs = []struct {
	rpc       string
	olderThan string
}{
	{rpc: "cleanup_resolved_alerts", olderThan: "365 days"},
	{rpc: "cleanup_alert_notifications", olderThan: "7 days"},
}

// Options configure notification delivery.
type Options struct {
	// ConsoleURL is the console's external base URL without a trailing slash;
	// empty leaves the webhook message's links empty.
	ConsoleURL string
	// AddressPolicy limits the addresses webhooks connect to.
	AddressPolicy *AddressPolicy
}

// Start runs alerting until ctx ends: the notification outbox, stale marking,
// history cleanup, and rules. Run it on one replica only. The returned channel
// closes once the outbox has recorded its deliveries in flight; wait for it
// before exiting, or their leases hold those alerts' later events back.
func Start(ctx context.Context, rpc cron.RPCCaller, opts Options, rules ...Rule) <-chan struct{} {
	dispatched := make(chan struct{})

	go func() {
		defer close(dispatched)

		NewDispatcher(rpc, opts).Start(ctx)
	}()

	go every(ctx, staleInterval, func() { markStale(rpc) })
	go every(ctx, cleanupInterval, func() { cleanupHistory(rpc) })

	for _, rule := range rules {
		go RunRule(ctx, rpc, rule)
	}

	return dispatched
}

// every runs f each interval, the first time one interval after the start.
func every(ctx context.Context, interval time.Duration, f func()) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			f()
		}
	}
}

func markStale(rpc cron.RPCCaller) {
	marked, err := cron.DrainInBatches(rpc, "mark_stale_alerts",
		map[string]interface{}{"p_limit": batchSize}, batchSize, maxBatches)
	if err != nil {
		klog.Errorf("Failed to mark stale alerts after marking %d: %v", marked, err)
	}
}

func cleanupHistory(rpc cron.RPCCaller) {
	for _, job := range cleanupJobs {
		deleted, err := cron.DrainInBatches(rpc, job.rpc, map[string]interface{}{
			"p_older_than": job.olderThan,
			"p_batch_size": batchSize,
		}, batchSize, maxBatches)
		if err != nil {
			klog.Errorf("Failed to %s after deleting %d: %v", job.rpc, deleted, err)
		}
	}
}
