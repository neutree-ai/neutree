package lease

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/pkg/errors"
	"k8s.io/klog/v2"
)

var (
	// ErrHeld is returned by Hold when another owner holds a live lease.
	ErrHeld = errors.New("lease is held by another owner")
	// ErrLost is the context cause when the lease can no longer be trusted.
	ErrLost = errors.New("lease lost")
	// ErrReleased is the context cause after Lease.Release.
	ErrReleased = errors.New("lease released")
)

// HoldOptions configures Hold and WaitHold.
type HoldOptions struct {
	// TTL is how long the backend keeps the lease without a renew. Required.
	TTL time.Duration
	// RenewInterval defaults to TTL/4, so a backend outage of about TTL/4
	// passes before the holder stops. It must be shorter than TTL/2.
	RenewInterval time.Duration
	// PollInterval is how often WaitHold retries. Defaults to TTL/3.
	PollInterval time.Duration
}

func (o HoldOptions) withDefaults() (HoldOptions, error) {
	if err := checkTTL(o.TTL); err != nil {
		return o, err
	}

	if o.RenewInterval <= 0 {
		o.RenewInterval = o.TTL / 4
	}

	// The holder stops at TTL/2 without a successful renew, so renewing less
	// often than that would cancel every lease.
	if o.RenewInterval >= o.TTL/2 {
		return o, fmt.Errorf("lease renew interval %s must be shorter than half the ttl %s", o.RenewInterval, o.TTL)
	}

	if o.PollInterval <= 0 {
		o.PollInterval = o.TTL / 3
	}

	return o, nil
}

// Lease is a held lease that renews itself in the background.
//
// Context() is cancelled when the holder must stop: the lease was lost, renew
// did not succeed in time, the parent context ended, or Release was called.
// context.Cause tells which.
//
// The local stop comes no later than TTL/2 after the start of the last
// successful acquire or renew. No backend lets another owner in before TTL
// after that start, so the holder stops at least TTL/2 before anyone else can
// take the lease. That half absorbs pauses of this process and the time the
// holder needs to react to the cancellation.
type Lease struct {
	client *Client
	key    string
	owner  string
	opts   HoldOptions

	ctx    context.Context
	cancel context.CancelCauseFunc

	releaseRequested     chan struct{}
	releaseRequestedOnce sync.Once
	done                 chan struct{}
}

// Hold acquires the lease once and starts renewing it. It returns an error
// wrapping ErrHeld when another owner holds the lease.
func (c *Client) Hold(ctx context.Context, key, owner string, opts HoldOptions) (*Lease, error) {
	opts, err := opts.withDefaults()
	if err != nil {
		return nil, err
	}

	return c.hold(ctx, ctx, key, owner, opts)
}

// HoldDetached is Hold where ctx bounds only the acquire: the lease keeps
// ctx's values but not its cancellation, and lives until released or lost.
func (c *Client) HoldDetached(ctx context.Context, key, owner string, opts HoldOptions) (*Lease, error) {
	opts, err := opts.withDefaults()
	if err != nil {
		return nil, err
	}

	return c.hold(ctx, context.WithoutCancel(ctx), key, owner, opts)
}

// hold is Hold with opts already validated and defaulted. ctx bounds the
// acquire and life bounds the lease.
func (c *Client) hold(ctx, life context.Context, key, owner string, opts HoldOptions) (*Lease, error) {
	start := time.Now()

	state, err := c.backend.Acquire(ctx, key, owner, opts.TTL)
	if err != nil {
		return nil, err
	}

	if !state.Acquired {
		return nil, fmt.Errorf("%w: %s is held by %q, free at %s at the earliest",
			ErrHeld, key, state.Holder, state.ExpiresAt.Format(time.RFC3339))
	}

	leaseCtx, cancel := context.WithCancelCause(life)
	l := &Lease{
		client:           c,
		key:              key,
		owner:            owner,
		opts:             opts,
		ctx:              leaseCtx,
		cancel:           cancel,
		releaseRequested: make(chan struct{}),
		done:             make(chan struct{}),
	}

	if state.ReleaseRequested {
		l.markReleaseRequested()
	}

	go l.run(start.Add(opts.TTL / 2))

	return l, nil
}

// WaitHold retries Hold every PollInterval while another owner holds the
// lease, until it gets the lease or ctx ends. Other errors end the wait.
func (c *Client) WaitHold(ctx context.Context, key, owner string, opts HoldOptions) (*Lease, error) {
	opts, err := opts.withDefaults()
	if err != nil {
		return nil, err
	}

	ticker := time.NewTicker(opts.PollInterval)
	defer ticker.Stop()

	for {
		l, err := c.hold(ctx, ctx, key, owner, opts)
		if err == nil || !errors.Is(err, ErrHeld) {
			return l, err
		}

		select {
		case <-ctx.Done():
			return nil, errors.Wrapf(ctx.Err(), "gave up waiting: %v", err)
		case <-ticker.C:
		}
	}
}

// Context is cancelled when the holder must stop working.
func (l *Lease) Context() context.Context {
	return l.ctx
}

// ReleaseRequested is closed once some caller has asked the holder to let go.
func (l *Lease) ReleaseRequested() <-chan struct{} {
	return l.releaseRequested
}

// Release stops renewing and deletes the lease if this owner still holds it.
func (l *Lease) Release() error {
	l.cancel(ErrReleased)
	<-l.done

	// l.ctx is already cancelled here.
	ctx, cancel := context.WithTimeout(context.Background(), l.opts.TTL)
	defer cancel()

	_, err := l.client.Release(ctx, l.key, l.owner)

	return err
}

func (l *Lease) markReleaseRequested() {
	l.releaseRequestedOnce.Do(func() { close(l.releaseRequested) })
}

type renewOutcome struct {
	result RenewResult
	err    error
}

func (l *Lease) run(stopAt time.Time) {
	defer close(l.done)

	deadline := time.NewTimer(time.Until(stopAt))
	defer deadline.Stop()

	next := time.NewTimer(l.opts.RenewInterval)
	defer next.Stop()

	// After a failed renew, retry sooner so that a short outage does not use up
	// the whole TTL/2 budget.
	retryInterval := l.opts.RenewInterval / 3

	var (
		start time.Time
		// Non-nil while a renew is in flight. A backend may not honour ctx
		// promptly, so a hung request must not hold up the deadline: the
		// select waits for it alongside the deadline and abandons it if needed.
		outcome chan renewOutcome
	)

	for {
		select {
		case <-l.ctx.Done():
			return
		case <-deadline.C:
			l.cancel(errors.Wrap(ErrLost, "no successful renew in time"))
			return
		case <-next.C:
			start = time.Now()
			outcome = make(chan renewOutcome, 1)

			go func(out chan<- renewOutcome) {
				// The TTL was checked by withDefaults.
				r, err := l.client.backend.Renew(l.ctx, l.key, l.owner, l.opts.TTL)
				out <- renewOutcome{result: r, err: err}
			}(outcome)
		case o := <-outcome:
			outcome = nil

			if o.err != nil {
				klog.Warningf("Failed to renew lease %s for %s: %v", l.key, l.owner, o.err)
				next.Reset(retryInterval)

				continue
			}

			if !o.result.Renewed {
				l.cancel(errors.Wrap(ErrLost, "lease expired or taken by another owner"))
				return
			}

			if o.result.ReleaseRequested {
				l.markReleaseRequested()
			}

			deadline.Reset(time.Until(start.Add(l.opts.TTL / 2)))
			next.Reset(l.opts.RenewInterval)
		}
	}
}
