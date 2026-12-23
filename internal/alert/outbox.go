package alert

import (
	"context"
	"encoding/json"
	stderrors "errors"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/pkg/errors"
	"k8s.io/klog/v2"

	"github.com/neutree-ai/neutree/internal/cron"
)

const (
	// MaxAttempts is how many deliveries a notification gets before it is dead.
	MaxAttempts = 12

	retryBaseDelay = 10 * time.Second
	retryMaxDelay  = 10 * time.Minute

	dispatchInterval = 5 * time.Second
	// dispatchWorkers bounds concurrent deliveries. Each is claimed just before
	// it starts and takes at most one webhook timeout (60s at most), well
	// inside the claim lease.
	dispatchWorkers = 32
	// receiverSlots is the most deliveries one receiver holds at once, so a
	// hung receiver cannot take every worker.
	receiverSlots = 4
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
	// interval is how often due notifications are looked for; zero is dispatchInterval.
	interval time.Duration

	mu sync.Mutex
	// busy counts the deliveries in flight per receiver id.
	busy     map[int]int
	inFlight int
	wg       sync.WaitGroup
	// freed wakes Start when a delivery ends.
	freed chan struct{}
}

func NewDispatcher(rpc cron.RPCCaller, opts Options) *Dispatcher {
	return &Dispatcher{rpc: rpc, clients: NewWebhookClients(opts.AddressPolicy), consoleURL: opts.ConsoleURL, now: time.Now}
}

// Start delivers due notifications until ctx ends, claiming whenever a worker
// is free, and returns once the deliveries in flight have ended.
func (d *Dispatcher) Start(ctx context.Context) {
	interval := d.interval
	if interval <= 0 {
		interval = dispatchInterval
	}

	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	defer d.wg.Wait()

	for {
		// A claim that fills every slot it asked for may have left more due.
		for ctx.Err() == nil {
			claimed, asked, err := d.claimAndDeliver(ctx)
			if err != nil {
				klog.Errorf("Failed to deliver alert notifications: %v", err)
				break
			}

			if claimed < asked || asked == 0 {
				break
			}
		}

		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case <-d.freedCh():
		}
	}
}

// RunOnce claims what the free workers allow, delivers it, and waits for
// every delivery in flight. It returns how many it claimed.
func (d *Dispatcher) RunOnce(ctx context.Context) (int, error) {
	claimed, _, err := d.claimAndDeliver(ctx)
	d.wg.Wait()

	return claimed, err
}

func (d *Dispatcher) freedCh() chan struct{} {
	d.mu.Lock()
	defer d.mu.Unlock()

	if d.freed == nil {
		d.freed = make(chan struct{}, 1)
	}

	return d.freed
}

// claimAndDeliver claims up to the free workers' worth of notifications,
// none for a receiver beyond its free slots, and starts their deliveries.
func (d *Dispatcher) claimAndDeliver(ctx context.Context) (claimed, asked int, err error) {
	d.mu.Lock()
	asked = dispatchWorkers - d.inFlight
	busy := make(map[string]int, len(d.busy))

	for id, n := range d.busy {
		busy[strconv.Itoa(id)] = n
	}
	d.mu.Unlock()

	if asked <= 0 {
		return 0, 0, nil
	}

	rows, err := d.claim(asked, busy)
	if err != nil {
		return 0, asked, err
	}

	freed := d.freedCh()

	for _, raw := range rows {
		var head struct {
			ReceiverID int `json:"receiver_id"`
		}

		_ = json.Unmarshal(raw, &head)

		d.take(head.ReceiverID, 1)
		d.wg.Add(1)

		go func(raw json.RawMessage, receiver int) {
			defer d.wg.Done()

			if err := d.deliverRaw(ctx, raw); err != nil {
				klog.Errorf("Failed to record the delivery of an alert notification: %v", err)
			}

			d.take(receiver, -1)

			select {
			case freed <- struct{}{}:
			default:
			}
		}(raw, head.ReceiverID)
	}

	return len(rows), asked, nil
}

// take adds n deliveries in flight for receiver; a negative n ends them.
func (d *Dispatcher) take(receiver, n int) {
	d.mu.Lock()
	defer d.mu.Unlock()

	if d.busy == nil {
		d.busy = map[int]int{}
	}

	d.inFlight += n

	if d.busy[receiver] += n; d.busy[receiver] <= 0 {
		delete(d.busy, receiver)
	}
}

// verbatim keeps a response body as it is. Its UnmarshalJSON never fails, so
// the storage client never quotes the body in a decode error.
type verbatim []byte

func (v *verbatim) UnmarshalJSON(data []byte) error {
	*v = append((*v)[:0], data...)
	return nil
}

// claim leases up to limit due notifications, given what each receiver id
// already holds, and returns them one raw row each. The response holds
// decrypted webhook secrets, so no error quotes any of it.
func (d *Dispatcher) claim(limit int, busy map[string]int) ([]json.RawMessage, error) {
	var body verbatim

	err := d.rpc.CallDatabaseFunction("claim_alert_notifications", map[string]interface{}{
		"p_limit":          limit,
		"p_lease_seconds":  int(claimLease / time.Second),
		"p_max_attempts":   MaxAttempts,
		"p_receiver_limit": receiverSlots,
		"p_busy":           busy,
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
