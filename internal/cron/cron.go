package cron

import (
	"context"
	"time"

	gocron "github.com/go-co-op/gocron/v2"
	"github.com/pkg/errors"
	"k8s.io/klog/v2"

	"github.com/neutree-ai/neutree/pkg/storage"
)

// StartCrons starts all cron jobs
func StartCrons(ctx context.Context, storage storage.Storage) error {
	s, err := gocron.NewScheduler()
	if err != nil {
		return errors.Wrapf(err, "failed to init cron scheduler")
	}

	// Runs frequently (vs. the other jobs below) to bound how long an API key's
	// token_quota usage can lag actual consumption, since get_api_key_remaining
	// reads from the aggregated api_daily_usage table, not the raw usage records.
	_, err = s.NewJob(gocron.DurationJob(time.Second*30), gocron.NewTask(func() {
		klog.V(4).Infof("Start to aggregate usage records")

		jobErr := storage.CallDatabaseFunction("aggregate_usage_records", map[string]interface{}{
			"p_older_than": time.Now().Format(time.RFC3339Nano),
		}, nil)
		if jobErr != nil {
			klog.Errorf("Failed to aggregate usage records: %v", jobErr)
		}
	}), gocron.WithSingletonMode(gocron.LimitModeWait))
	if err != nil {
		return errors.Wrapf(err, "failed to add aggregate usage records cron job")
	}

	_, err = s.NewJob(gocron.DurationJob(time.Minute*5), gocron.NewTask(func() {
		klog.V(4).Infof("Start to cleanup aggregated records")

		deleted, jobErr := cleanupAggregatedRecords(storage)
		if jobErr != nil {
			klog.Errorf("Failed to cleanup aggregated records after deleting %d: %v", deleted, jobErr)
		}
	}), gocron.WithSingletonMode(gocron.LimitModeWait))
	if err != nil {
		return errors.Wrapf(err, "failed to add cleanup aggregated records cron job")
	}

	_, err = s.NewJob(gocron.DurationJob(time.Minute*5), gocron.NewTask(func() {
		klog.V(4).Infof("Start to sync api key usage")

		jobErr := storage.CallDatabaseFunction("sync_api_key_usage", nil, nil)
		if jobErr != nil {
			klog.Errorf("Failed to sync api key usage: %v", jobErr)
		}
	}), gocron.WithSingletonMode(gocron.LimitModeWait))
	if err != nil {
		return errors.Wrapf(err, "failed to add sync api key usage cron job")
	}

	_, err = s.NewJob(gocron.DurationJob(time.Minute), gocron.NewTask(func() {
		klog.V(4).Infof("Start to cleanup gateway rate limit counters")

		deleted, jobErr := cleanupRateLimitCounters(storage)
		if jobErr != nil {
			klog.Errorf("Failed to cleanup gateway rate limit counters after deleting %d: %v", deleted, jobErr)
		}
	}), gocron.WithSingletonMode(gocron.LimitModeWait))
	if err != nil {
		return errors.Wrapf(err, "failed to add cleanup gateway rate limit counters cron job")
	}

	s.Start()

	go func() {
		<-ctx.Done()

		err = s.Shutdown()
		if err != nil {
			klog.Errorf("Failed to shutdown cron scheduler: %v", err)
		}
	}()

	return nil
}

const (
	aggregatedRecordRetention = "15 minutes"
	cleanupBatchSize          = 1000
	// cleanupMaxBatches bounds one run. At one run every five minutes it still
	// drains far more than a single batch could, so the raw table cannot grow
	// without bound under sustained traffic.
	cleanupMaxBatches = 100

	// Longer than the longest window the gateway counts in PostgreSQL (a
	// minute), so a window is never deleted while it is still counting.
	rateLimitCounterRetention = "2 minutes"
	rateLimitCleanupBatchSize = 5000
)

// cleanupAggregatedRecords deletes aggregated raw usage records past the
// retention window. Only records already folded into the daily usage are ever deleted.
func cleanupAggregatedRecords(s RPCCaller) (int, error) {
	return DrainInBatches(s, "cleanup_aggregated_records", map[string]interface{}{
		"p_older_than": aggregatedRecordRetention,
		"p_batch_size": cleanupBatchSize,
	}, cleanupBatchSize, cleanupMaxBatches)
}

// cleanupRateLimitCounters deletes the gateway's expired rate-limit windows.
func cleanupRateLimitCounters(s RPCCaller) (int, error) {
	return DrainInBatches(s, "cleanup_gateway_rate_limit_counters", map[string]interface{}{
		"p_older_than": rateLimitCounterRetention,
		"p_batch_size": rateLimitCleanupBatchSize,
	}, rateLimitCleanupBatchSize, cleanupMaxBatches)
}

// RPCCaller calls a database function; storage.Storage implements it.
type RPCCaller interface {
	CallDatabaseFunction(name string, params map[string]interface{}, result interface{}) error
}

// DrainInBatches calls fn, which returns how many rows it handled, until a call
// handles fewer than batchSize or maxBatches calls are made. Each call is its
// own short transaction.
func DrainInBatches(s RPCCaller, fn string, params map[string]interface{}, batchSize, maxBatches int) (int, error) {
	total := 0

	for range maxBatches {
		var n int

		if err := s.CallDatabaseFunction(fn, params, &n); err != nil {
			return total, err
		}

		total += n

		if n < batchSize {
			break
		}
	}

	return total, nil
}
