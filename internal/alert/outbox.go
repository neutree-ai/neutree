package alert

import (
	"context"
	"encoding/json"
	stderrors "errors"
	"net/http"
	"net/url"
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
	// deadLogInterval is the least time between two warnings about the dead
	// notifications of one receiver; the ones in between are counted.
	deadLogInterval = time.Minute

	statusDead = "dead"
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

	deadLog deadLog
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
	defer d.deadLog.flush(d.now(), true)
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

		d.deadLog.flush(d.now(), false)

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
	d.deadLog.flush(d.now(), true)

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

	rows, dead, err := d.claim(asked, busy)
	if err != nil {
		return 0, asked, err
	}

	for _, g := range dead {
		d.deadLog.add(d.now(), g.ReceiverName, g.Reason, g.Count)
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

// deadGroup is how many notifications of a receiver the claim made dead for one reason.
type deadGroup struct {
	// ReceiverName is empty once the receiver is hard-deleted.
	ReceiverName string `json:"receiver_name"`
	Reason       string `json:"reason"`
	Count        int    `json:"count"`
}

// claim leases up to limit due notifications, given what each receiver id
// already holds, and returns them one raw row each, with what the claim made
// dead. The response holds decrypted webhook secrets, so no error quotes any of it.
func (d *Dispatcher) claim(limit int, busy map[string]int) ([]json.RawMessage, []deadGroup, error) {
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
		return nil, nil, errors.Wrap(errors.Cause(err), "failed to claim alert notifications")
	}

	var res struct {
		Notifications *[]json.RawMessage `json:"notifications"`
		Dead          []deadGroup        `json:"dead"`
	}

	if json.Unmarshal(body, &res) == nil && res.Notifications != nil {
		return *res.Notifications, res.Dead, nil
	}

	// The RPC client hands back PostgREST's error body as the result.
	var rpcErr struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	}

	if json.Unmarshal(body, &rpcErr) == nil && rpcErr.Code != "" {
		return nil, nil, errors.Errorf("failed to claim alert notifications: %s (code %s)", rpcErr.Message, rpcErr.Code)
	}

	return nil, nil, errors.New("failed to claim alert notifications: the response is not a list of notifications")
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
		ID           int64  `json:"id"`
		ReceiverName string `json:"receiver_name"`
	}

	if err := json.Unmarshal(raw, &row); err != nil || row.ID == 0 {
		return errors.New("a claimed notification has no id")
	}

	msg := "the claimed notification cannot be read"

	var typeErr *json.UnmarshalTypeError
	if stderrors.As(decodeErr, &typeErr) {
		msg += ": " + typeErr.Field + " is not a " + typeErr.Type.String()
	}

	d.deadLog.add(d.now(), row.ReceiverName, msg, 1)

	return d.record(row.ID, map[string]interface{}{"p_status": statusDead, "p_error": msg})
}

func (d *Dispatcher) deliver(ctx context.Context, n *Notification) error {
	var (
		outcome    Outcome
		deliverErr error
	)

	if n.Error != "" {
		// The claim could not prepare it, e.g. a secret that does not decrypt
		// yet; the receiver's owner can still fix that.
		outcome, deliverErr = Retry, errors.New(n.Error)
	} else {
		var client *http.Client

		// A client error means an unusable ca_cert, which no retry can fix.
		outcome = Dead

		if client, deliverErr = d.clients.For(n.Webhook); deliverErr == nil {
			outcome, deliverErr = Deliver(ctx, client, n, d.consoleURL, d.now())
		}

		if outcome == Retry && ctx.Err() != nil {
			// Cut short by shutdown: hand it back for the next leader at once.
			return d.record(n.ID, map[string]interface{}{"p_status": "released"})
		}
	}

	params := map[string]interface{}{}

	switch outcome {
	case Delivered:
		params["p_status"] = "delivered"
	case Retry:
		if n.Attempts >= MaxAttempts {
			params["p_status"] = statusDead
			deliverErr = errors.Wrapf(deliverErr, "gave up after %d attempts", n.Attempts)
		} else {
			params["p_status"] = "pending"
			// A delay, not a time: the database's clock decides when it is due.
			params["p_retry_after_seconds"] = int(RetryDelay(n.Attempts) / time.Second)
		}
	case Dead:
		params["p_status"] = statusDead
	}

	if params["p_status"] == statusDead {
		d.deadLog.add(d.now(), n.ReceiverName, withoutURL(deliverErr), 1)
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

// withoutURL is err's text without the receiver URL that an *url.Error
// quotes, whose path or query may hold a token.
func withoutURL(err error) string {
	if err == nil {
		return ""
	}

	msg := err.Error()

	var urlErr *url.Error
	if stderrors.As(err, &urlErr) && urlErr.URL != "" {
		msg = strings.ReplaceAll(msg, strconv.Quote(urlErr.URL), "the receiver")
		msg = strings.ReplaceAll(msg, urlErr.URL, "the receiver")
	}

	return msg
}

// deadLog warns about notifications that end dead, at most once per
// deadLogInterval per receiver; the ones in between are counted into the next
// warning, which a later flush writes if no further one comes.
type deadLog struct {
	mu        sync.Mutex
	receivers map[string]*deadLogEntry
}

type deadLogEntry struct {
	pending  int
	reason   string
	loggedAt time.Time
}

func (l *deadLog) add(now time.Time, receiver, reason string, count int) {
	if count <= 0 {
		return
	}

	l.mu.Lock()
	defer l.mu.Unlock()

	if l.receivers == nil {
		l.receivers = map[string]*deadLogEntry{}
	}

	e, ok := l.receivers[receiver]
	if !ok {
		e = &deadLogEntry{}
		l.receivers[receiver] = e
	}

	e.pending += count
	e.reason = reason

	if now.Sub(e.loggedAt) >= deadLogInterval {
		l.write(now, receiver, e)
	}
}

// flush writes the counted warnings that are due, or all of them with force.
func (l *deadLog) flush(now time.Time, force bool) {
	l.mu.Lock()
	defer l.mu.Unlock()

	for receiver, e := range l.receivers {
		switch {
		case e.pending > 0 && (force || now.Sub(e.loggedAt) >= deadLogInterval):
			l.write(now, receiver, e)
		case e.pending == 0 && now.Sub(e.loggedAt) >= deadLogInterval:
			delete(l.receivers, receiver)
		}
	}
}

func (l *deadLog) write(now time.Time, receiver string, e *deadLogEntry) {
	if receiver == "" {
		receiver = "(deleted)"
	}

	klog.Warningf("Gave up %d alert notification(s) to receiver %q; last reason: %s", e.pending, receiver, e.reason)

	e.pending = 0
	e.loggedAt = now
}
