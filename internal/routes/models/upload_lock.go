package models

import (
	"context"
	stderrors "errors"
	"time"

	"github.com/google/uuid"
	"github.com/tus/tusd/v2/pkg/handler"
	"k8s.io/klog/v2"

	"github.com/neutree-ai/neutree/internal/lease"
)

const uploadLeasePrefix = "model-upload/"

// TTL bounds how long a resumed PATCH waits for the lock of a replica that
// crashed; a live holder lets go within RenewInterval of being asked.
var uploadLeaseOptions = lease.HoldOptions{
	TTL:           15 * time.Second,
	RenewInterval: 3 * time.Second,
	PollInterval:  time.Second,
}

// leaseLocker is a tusd Locker whose locks are leases shared by every replica.
type leaseLocker struct {
	client *lease.Client
	// owner names this process; each lock adds a suffix of its own.
	owner string
	opts  lease.HoldOptions
}

var _ handler.Locker = (*leaseLocker)(nil)

func newLeaseLocker(client *lease.Client, owner string) *leaseLocker {
	return &leaseLocker{client: client, owner: owner, opts: uploadLeaseOptions}
}

// lockTimeout bounds every wait for an upload lock: a takeover of one TTL and
// a third of it again for polls and API latency, 20s with uploadLeaseOptions.
func (l *leaseLocker) lockTimeout() time.Duration {
	return l.opts.TTL + l.opts.TTL/3
}

func (l *leaseLocker) UseIn(composer *handler.StoreComposer) {
	composer.UseLocker(l)
}

func (l *leaseLocker) NewLock(id string) (handler.Lock, error) {
	return l.newLock(id), nil
}

func (l *leaseLocker) newLock(id string) *leaseLock {
	return &leaseLock{locker: l, key: uploadLeasePrefix + id}
}

// uniqueOwner names one hold; two holds by this process never share an owner.
func (l *leaseLocker) uniqueOwner() string {
	return l.owner + "/" + uuid.NewString()
}

// held reports whether someone holds the lock id, by taking it and letting it
// go at once.
func (l *leaseLocker) held(id string) bool {
	key := uploadLeasePrefix + id
	owner := l.uniqueOwner()

	ctx, cancel := context.WithTimeout(context.Background(), l.opts.TTL)
	defer cancel()

	state, err := l.client.Acquire(ctx, key, owner, l.opts.TTL)
	if err != nil {
		// Reporting a free lock as held only delays a retry; the reverse would
		// let a second complete or a delete race the first.
		klog.Warningf("upload %s: failed to check whether its lock is held: %v", id, err)

		return true
	}

	// Not acquired also when the lease vanished meanwhile; its holder then
	// just let go.
	if !state.Acquired {
		return true
	}

	if _, err := l.client.Release(ctx, key, owner); err != nil {
		klog.Warningf("upload %s: failed to release a lease taken to check it: %v", id, err)
	}

	return false
}

type leaseLock struct {
	locker *leaseLocker
	key    string

	held *lease.Lease
	stop chan struct{}
	done chan struct{}
}

var _ handler.Lock = (*leaseLock)(nil)

// Lock asks the current holder to let go while it waits, as tusd's in-memory
// locker does, so a resumed upload interrupts a PATCH that is still running.
// requestRelease is called once when another process asks for the lock or the
// lease is lost.
func (l *leaseLock) Lock(ctx context.Context, requestRelease func()) error {
	client, owner, opts := l.locker.client, l.locker.uniqueOwner(), l.locker.opts

	for {
		// ctx only bounds the wait and the acquire: the lease must outlive the
		// request that took it, e.g. for a complete that runs in the background.
		held, err := client.HoldDetached(ctx, l.key, owner, opts)
		if err == nil {
			l.watch(held, requestRelease)

			return nil
		}

		if !stderrors.Is(err, lease.ErrHeld) {
			return err
		}

		// Asked on every attempt, so a holder that took over meanwhile is asked too.
		if _, err := client.RequestRelease(ctx, l.key); err != nil && ctx.Err() == nil {
			return err
		}

		timer := time.NewTimer(opts.PollInterval)

		select {
		case <-ctx.Done():
			timer.Stop()

			if stderrors.Is(ctx.Err(), context.DeadlineExceeded) {
				return handler.ErrLockTimeout
			}

			return ctx.Err()
		case <-timer.C:
		}
	}
}

func (l *leaseLock) watch(held *lease.Lease, requestRelease func()) {
	l.held = held
	l.stop = make(chan struct{})
	l.done = make(chan struct{})

	go func() {
		defer close(l.done)

		select {
		case <-l.stop:
			return
		case <-held.ReleaseRequested():
		case <-held.Context().Done():
		}

		requestRelease()
	}()
}

// Context is cancelled when the lease ends; context.Cause tells whether it
// was lost (lease.ErrLost) or released.
func (l *leaseLock) Context() context.Context {
	return l.held.Context()
}

func (l *leaseLock) Unlock() error {
	if l.held == nil {
		return nil
	}

	close(l.stop)
	<-l.done

	err := l.held.Release()
	l.held = nil

	return err
}
