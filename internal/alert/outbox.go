package alert

import (
	"context"
	"encoding/json"
	stderrors "errors"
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
	claimed, err := d.claim()
	if err != nil {
		return 0, err
	}

	var wg sync.WaitGroup

	for _, raw := range claimed {
		wg.Add(1)

		go func(raw json.RawMessage) {
			defer wg.Done()

			if err := d.deliverRaw(ctx, raw); err != nil {
				klog.Errorf("Failed to record the delivery of an alert notification: %v", err)
			}
		}(raw)
	}

	wg.Wait()

	return len(claimed), nil
}

// verbatim keeps a response body as it is. Its UnmarshalJSON never fails, so
// the storage client never quotes the body in a decode error.
type verbatim []byte

func (v *verbatim) UnmarshalJSON(data []byte) error {
	*v = append((*v)[:0], data...)
	return nil
}

// claim leases due notifications and returns them one raw row each. The
// response holds decrypted webhook secrets, so no error quotes any of it.
func (d *Dispatcher) claim() ([]json.RawMessage, error) {
	var body verbatim

	err := d.rpc.CallDatabaseFunction("claim_alert_notifications", map[string]interface{}{
		"p_limit":         dispatchBatch,
		"p_lease_seconds": int(claimLease / time.Second),
		"p_max_attempts":  MaxAttempts,
	}, &body)
	if err != nil {
		// Only the innermost cause: the storage client's wrapping can quote the body.
		return nil, errors.Wrap(errors.Cause(err), "failed to claim alert notifications")
	}

	var rows []json.RawMessage
	if json.Unmarshal(body, &rows) == nil {
		return rows, nil
	}

	// The RPC client hands back PostgREST's error body as the result.
	var rpcErr struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	}

	if json.Unmarshal(body, &rpcErr) == nil && rpcErr.Code != "" {
		return nil, errors.Errorf("failed to claim alert notifications: %s (code %s)", rpcErr.Message, rpcErr.Code)
	}

	return nil, errors.New("failed to claim alert notifications: the response is not a list of notifications")
}

// deliverRaw decodes one claimed row and delivers it. A row that does not
// decode is made dead on its own, with an error that names the field only.
func (d *Dispatcher) deliverRaw(ctx context.Context, raw json.RawMessage) error {
	var n Notification

	decodeErr := json.Unmarshal(raw, &n)
	if decodeErr == nil {
		return d.deliver(ctx, &n)
	}

	var row struct {
		ID int64 `json:"id"`
	}

	if err := json.Unmarshal(raw, &row); err != nil || row.ID == 0 {
		return errors.New("a claimed notification has no id")
	}

	msg := "the claimed notification cannot be read"

	var typeErr *json.UnmarshalTypeError
	if stderrors.As(decodeErr, &typeErr) {
		msg += ": " + typeErr.Field + " is not a " + typeErr.Type.String()
	}

	return d.record(row.ID, map[string]interface{}{"p_status": "dead", "p_error": msg})
}

func (d *Dispatcher) deliver(ctx context.Context, n *Notification) error {
	// A client error means an unusable ca_cert, which no retry can fix.
	outcome := Dead

	client, deliverErr := d.clients.For(n.Webhook)
	if deliverErr == nil {
		outcome, deliverErr = Deliver(ctx, client, n, d.consoleURL, d.now())
	}

	params := map[string]interface{}{}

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

	return d.record(n.ID, params)
}

// record stores the result of an attempt of notification id.
func (d *Dispatcher) record(id int64, params map[string]interface{}) error {
	params["p_id"] = id

	// The RPC client hands back PostgREST's error body as the result, which does
	// not decode into a bool. False means the lease was lost, which is no error.
	var recorded bool

	if err := d.rpc.CallDatabaseFunction("complete_alert_notification", params, &recorded); err != nil {
		return errors.Wrapf(err, "notification %d", id)
	}

	return nil
}
