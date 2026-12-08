package models

import (
	"context"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tus/tusd/v2/pkg/handler"

	"github.com/neutree-ai/neutree/internal/lease"
	"github.com/neutree-ai/neutree/internal/lease/leasetest"
)

// killableBackend is an in-memory backend in which a process can die: its
// renews fail, its releases do nothing, and others take its leases at once,
// or, with takeoverAfter set, that long after a lease of a dead owner is first
// seen, as the Kubernetes backend does.
type killableBackend struct {
	*lease.InMemory

	takeoverAfter time.Duration

	mu        sync.Mutex
	dead      []string
	firstSeen map[string]time.Time
	refused   atomic.Int64
}

func newKillableBackend() *killableBackend {
	return &killableBackend{InMemory: lease.NewInMemory()}
}

// kill marks every owner under process as dead.
func (b *killableBackend) kill(process string) {
	b.mu.Lock()
	defer b.mu.Unlock()

	b.dead = append(b.dead, process+"/")
}

func (b *killableBackend) isDead(owner string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()

	for _, prefix := range b.dead {
		if strings.HasPrefix(owner, prefix) {
			return true
		}
	}

	return false
}

func (b *killableBackend) Acquire(ctx context.Context, key, owner string, ttl time.Duration) (lease.State, error) {
	state, err := b.InMemory.Acquire(ctx, key, owner, ttl)
	if err == nil && !state.Acquired && b.isDead(state.Holder) && b.takeOver(key) {
		if _, err := b.InMemory.Release(ctx, key, state.Holder); err != nil {
			return lease.State{}, err
		}

		return b.InMemory.Acquire(ctx, key, owner, ttl)
	}

	return state, err
}

// takeOver reports whether the dead holder of key may be replaced now.
func (b *killableBackend) takeOver(key string) bool {
	if b.takeoverAfter == 0 {
		return true
	}

	b.mu.Lock()
	defer b.mu.Unlock()

	if b.firstSeen == nil {
		b.firstSeen = map[string]time.Time{}
	}

	seen, ok := b.firstSeen[key]
	if !ok {
		b.firstSeen[key] = time.Now()

		return false
	}

	return time.Since(seen) >= b.takeoverAfter
}

func (b *killableBackend) Renew(ctx context.Context, key, owner string, ttl time.Duration) (lease.RenewResult, error) {
	if b.isDead(owner) {
		b.refused.Add(1)

		return lease.RenewResult{}, nil
	}

	return b.InMemory.Renew(ctx, key, owner, ttl)
}

func (b *killableBackend) Release(ctx context.Context, key, owner string) (bool, error) {
	if b.isDead(owner) {
		return false, nil
	}

	return b.InMemory.Release(ctx, key, owner)
}

func testLocker(client *lease.Client, owner string) *leaseLocker {
	l := newLeaseLocker(client, owner)
	l.opts = testLeaseOptions

	return l
}

func lockBackends() map[string]func() lease.Backend {
	return map[string]func() lease.Backend{
		"memory": func() lease.Backend { return lease.NewInMemory() },
		"kubernetes": func() lease.Backend {
			return lease.NewKubernetes(leasetest.NewCASClientset(), "neutree")
		},
	}
}

// signal returns a callback that counts its calls and a channel closed on the first.
func signal() (func(), *atomic.Int32, <-chan struct{}) {
	var (
		calls atomic.Int32
		once  sync.Once
	)

	fired := make(chan struct{})

	return func() {
		calls.Add(1)
		once.Do(func() { close(fired) })
	}, &calls, fired
}

func waitFired(t *testing.T, fired <-chan struct{}, what string) {
	t.Helper()

	select {
	case <-fired:
	case <-time.After(5 * time.Second):
		t.Fatal(what)
	}
}

// The production values: a takeover after a crash fits in the lock wait, which
// is tusd's own default, and the lease library accepts them.
func TestUploadLeaseOptions(t *testing.T) {
	opts := uploadLeaseOptions
	assert.Less(t, opts.RenewInterval, opts.TTL/2, "the lease library needs renews within TTL/2")

	locker := newLeaseLocker(lease.NewClient(lease.NewInMemory()), "host-a/1")
	assert.Equal(t, 20*time.Second, locker.lockTimeout(), "tusd's default AcquireLockTimeout")
	assert.Greater(t, locker.lockTimeout(), opts.TTL+opts.PollInterval, "a takeover after a crash fits in the wait")

	held, err := locker.client.Hold(context.Background(), "k", "o", opts)
	require.NoError(t, err)
	require.NoError(t, held.Release())
}

func TestLeaseLocker_WaiterTimesOutAndAsksHolder(t *testing.T) {
	for name, backend := range lockBackends() {
		t.Run(name, func(t *testing.T) {
			client := lease.NewClient(backend())
			a, b := testLocker(client, "host-a/1"), testLocker(client, "host-b/1")

			holder := a.newLock("s/0")
			requestRelease, calls, fired := signal()
			require.NoError(t, holder.Lock(context.Background(), requestRelease))

			ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
			defer cancel()

			waiter, err := b.NewLock("s/0")
			require.NoError(t, err)
			assert.ErrorIs(t, waiter.Lock(ctx, func() {}), handler.ErrLockTimeout, "the holder ignored the request")

			waitFired(t, fired, "the holder was not asked to let go")
			assert.Equal(t, int32(1), calls.Load(), "asked once")

			require.NoError(t, holder.Unlock())
		})
	}
}

func TestLeaseLocker_ReleaseRequestHandsOver(t *testing.T) {
	for name, backend := range lockBackends() {
		t.Run(name, func(t *testing.T) {
			client := lease.NewClient(backend())
			a, b := testLocker(client, "host-a/1"), testLocker(client, "host-b/1")

			holder := a.newLock("s/0")
			require.NoError(t, holder.Lock(context.Background(), func() {
				go holder.Unlock() //nolint:errcheck
			}))

			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()

			waiter := b.newLock("s/0")
			require.NoError(t, waiter.Lock(ctx, func() {}))

			// Locks of one process exclude each other too.
			sameProcess := b.newLock("s/0")
			short, cancelShort := context.WithTimeout(context.Background(), 100*time.Millisecond)
			defer cancelShort()
			assert.ErrorIs(t, sameProcess.Lock(short, func() {}), handler.ErrLockTimeout)

			require.NoError(t, waiter.Unlock())

			state, err := client.Acquire(context.Background(), uploadLeasePrefix+"s/0", "host-c/1/x", time.Second)
			require.NoError(t, err)
			assert.True(t, state.Acquired, "Unlock released the lease")

			_, err = client.Release(context.Background(), uploadLeasePrefix+"s/0", "host-c/1/x")
			require.NoError(t, err)
		})
	}
}

func TestLeaseLocker_LossAsksToStop(t *testing.T) {
	backend := newKillableBackend()
	locker := testLocker(lease.NewClient(backend), "host-a/1")

	lock := locker.newLock("s/0")
	requestRelease, _, fired := signal()
	require.NoError(t, lock.Lock(context.Background(), requestRelease))

	backend.kill("host-a/1")

	waitFired(t, fired, "a lost lock did not ask its user to stop")
	assert.ErrorIs(t, context.Cause(lock.Context()), lease.ErrLost)
	assert.NoError(t, lock.Unlock())
}
