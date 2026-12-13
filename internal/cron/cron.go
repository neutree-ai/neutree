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

	_, err = s.NewJob(gocron.DurationJob(time.Second*30), gocron.NewTask(func() {
		klog.V(4).Infof("Start to mark stale alerts")

		marked, jobErr := markStaleAlerts(storage)
		if jobErr != nil {
			klog.Errorf("Failed to mark stale alerts after marking %d: %v", marked, jobErr)
		}
	}), gocron.WithSingletonMode(gocron.LimitModeWait))
	if err != nil {
		return errors.Wrapf(err, "failed to add mark stale alerts cron job")
	}

	_, err = s.NewJob(gocron.DurationJob(time.Minute*5), gocron.NewTask(func() {
		klog.V(4).Infof("Start to cleanup alert history")

		for _, job := range alertCleanupJobs {
			deleted, jobErr := cleanupInBatches(storage, job.rpc, job.olderThan, alertCleanupBatchSize, alertCleanupMaxBatches)
			if jobErr != nil {
				klog.Errorf("Failed to %s after deleting %d: %v", job.rpc, deleted, jobErr)
			}
		}
	}), gocron.WithSingletonMode(gocron.LimitModeWait))
	if err != nil {
		return errors.Wrapf(err, "failed to add cleanup alert history cron job")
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
)

// cleanupAggregatedRecords deletes aggregated raw usage records past the
// retention window, one batch per call so each delete is its own short
// transaction, until a batch comes back short or the per-run cap is reached.
// Only records already folded into the daily usage are ever deleted.
func cleanupAggregatedRecords(s storage.Storage) (int, error) {
	total := 0

	for range cleanupMaxBatches {
		var deleted int

		err := s.CallDatabaseFunction("cleanup_aggregated_records", map[string]interface{}{
			"p_older_than": aggregatedRecordRetention,
			"p_batch_size": cleanupBatchSize,
		}, &deleted)
		if err != nil {
			return total, err
		}

		total += deleted

		if deleted < cleanupBatchSize {
			break
		}
	}

	return total, nil
}

const (
	// Longer than the longest window the gateway counts in PostgreSQL (a
	// minute), so a window is never deleted while it is still counting.
	rateLimitCounterRetention = "2 minutes"
	rateLimitCleanupBatchSize = 5000
	rateLimitCleanupMaxBatch  = 100
)

// cleanupRateLimitCounters deletes the gateway's expired rate-limit windows
// in short batches, like cleanupAggregatedRecords.
func cleanupRateLimitCounters(s storage.Storage) (int, error) {
	total := 0

	for range rateLimitCleanupMaxBatch {
		var deleted int

		err := s.CallDatabaseFunction("cleanup_gateway_rate_limit_counters", map[string]interface{}{
			"p_older_than": rateLimitCounterRetention,
			"p_batch_size": rateLimitCleanupBatchSize,
		}, &deleted)
		if err != nil {
			return total, err
		}

		total += deleted

		if deleted < rateLimitCleanupBatchSize {
			break
		}
	}

	return total, nil
}

const (
	staleAlertBatchSize  = 1000
	staleAlertMaxBatches = 100

	alertCleanupBatchSize  = 1000
	alertCleanupMaxBatches = 100
)

// Stale alerts are kept until they are closed; only finished history expires.
var alertCleanupJobs = []struct {
	rpc       string
	olderThan string
}{
	{rpc: "cleanup_resolved_alerts", olderThan: "30 days"},
	{rpc: "cleanup_alert_notifications", olderThan: "7 days"},
}

// markStaleAlerts marks firing alerts whose refresh stopped as stale, in
// batches until one comes back short.
func markStaleAlerts(s storage.Storage) (int, error) {
	total := 0

	for range staleAlertMaxBatches {
		var marked int

		if err := s.CallDatabaseFunction("mark_stale_alerts", map[string]interface{}{
			"p_limit": staleAlertBatchSize,
		}, &marked); err != nil {
			return total, err
		}

		total += marked

		if marked < staleAlertBatchSize {
			break
		}
	}

	return total, nil
}

// cleanupInBatches calls a cleanup RPC taking p_older_than and p_batch_size
// until a batch comes back short or maxBatches is reached.
func cleanupInBatches(s storage.Storage, rpc, olderThan string, batchSize, maxBatches int) (int, error) {
	total := 0

	for range maxBatches {
		var deleted int

		if err := s.CallDatabaseFunction(rpc, map[string]interface{}{
			"p_older_than": olderThan,
			"p_batch_size": batchSize,
		}, &deleted); err != nil {
			return total, err
		}

		total += deleted

		if deleted < batchSize {
			break
		}
	}

	return total, nil
}
