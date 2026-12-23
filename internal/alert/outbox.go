package alert

import (
	"context"
	"strings"
	"sync"
	"time"

	"github.com/pkg/errors"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/klog/v2"

	"github.com/neutree-ai/neutree/internal/cron"
)

const (
	// MaxAttempts is how many deliveries a notification gets before it is dead.
	MaxAttempts = 12

	retryBaseDelay = 10 * time.Second
	retryMaxDelay  = 10 * time.Minute

	dispatchInterval = 5 * time.Second
	// dispatchBatch rows are delivered at once, so one batch takes at most one
	// webhook timeout (60s at most), well inside the claim lease.
	dispatchBatch = 32
	claimLease    = 5 * time.Minute
	// maxErrorLength bounds last_error.
	maxErrorLength = 1024
)

// RetryDelay is the wait before the next attempt after attempts failed ones:
// 10s, doubling, at most 10 minutes. Twelve attempts span about an hour.
func RetryDelay(attempts int) time.Duration {
	delay := retryBaseDelay

	for i := 1; i < attempts; i++ {
		delay *= 2
		if delay >= retryMaxDelay {
			return retryMaxDelay
		}
	}

	return delay
}

// Dispatcher delivers the notification outbox. Run it on one replica only;
// the claim lease keeps a crashed run's rows from being lost or duplicated.
type Dispatcher struct {
	rpc        cron.RPCCaller
	clients    *WebhookClients
	consoleURL string
	now        func() time.Time
}

func NewDispatcher(rpc cron.RPCCaller, opts Options) *Dispatcher {
	return &Dispatcher{rpc: rpc, clients: NewWebhookClients(opts.AddressPolicy), consoleURL: opts.ConsoleURL, now: time.Now}
}

// Start delivers due notifications every few seconds until ctx ends.
func (d *Dispatcher) Start(ctx context.Context) {
	wait.UntilWithContext(ctx, func(ctx context.Context) {
		for ctx.Err() == nil {
			n, err := d.RunOnce(ctx)
			if err != nil {
				klog.Errorf("Failed to deliver alert notifications: %v", err)
				return
			}

			// A full batch means more may be due now.
			if n < dispatchBatch {
				return
			}
		}
	}, dispatchInterval)
}

// RunOnce claims one batch of due notifications, delivers them concurrently
// and records each result. It returns how many it claimed.
func (d *Dispatcher) RunOnce(ctx context.Context) (int, error) {
	var claimed []Notification

	err := d.rpc.CallDatabaseFunction("claim_alert_notifications", map[string]interface{}{
		"p_limit":         dispatchBatch,
		"p_lease_seconds": int(claimLease / time.Second),
		"p_max_attempts":  MaxAttempts,
	}, &claimed)
	if err != nil {
		return 0, errors.Wrap(err, "failed to claim alert notifications")
	}

	var wg sync.WaitGroup

	for i := range claimed {
		wg.Add(1)

		go func(n *Notification) {
			defer wg.Done()

			if err := d.deliver(ctx, n); err != nil {
				klog.Errorf("Failed to record the delivery of alert notification %d: %v", n.ID, err)
			}
		}(&claimed[i])
	}

	wg.Wait()

	return len(claimed), nil
}

func (d *Dispatcher) deliver(ctx context.Context, n *Notification) error {
	// A client error means an unusable ca_cert, which no retry can fix.
	outcome := Dead

	client, deliverErr := d.clients.For(n.Webhook)
	if deliverErr == nil {
		outcome, deliverErr = Deliver(ctx, client, n, d.consoleURL, d.now())
	}

	params := map[string]interface{}{"p_id": n.ID}

	switch outcome {
	case Delivered:
		params["p_status"] = "delivered"
	case Retry:
		if n.Attempts >= MaxAttempts {
			params["p_status"] = "dead"
			deliverErr = errors.Wrapf(deliverErr, "gave up after %d attempts", n.Attempts)
		} else {
			params["p_status"] = "pending"
			params["p_next_attempt_at"] = d.now().Add(RetryDelay(n.Attempts)).UTC().Format(time.RFC3339Nano)
		}
	case Dead:
		params["p_status"] = "dead"
	}

	if deliverErr != nil {
		msg := deliverErr.Error()
		if len(msg) > maxErrorLength {
			// Drop a rune cut in half.
			msg = strings.ToValidUTF8(msg[:maxErrorLength], "")
		}

		params["p_error"] = msg

		klog.V(2).Infof("Alert notification %d to receiver %s: %s", n.ID, n.ReceiverName, msg)
	}

	// The RPC client hands back PostgREST's error body as the result, which does
	// not decode into a bool. False means the lease was lost, which is no error.
	var recorded bool

	return d.rpc.CallDatabaseFunction("complete_alert_notification", params, &recorded)
}
