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

	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/internal/lease"
	"github.com/neutree-ai/neutree/internal/lease/leasetest"
	"github.com/neutree-ai/neutree/internal/model_registry/bentoml"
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

		// Kept in place until takeOver lets someone in, however late that is.
		if b.takeoverAfter > 0 {
			if _, err := b.InMemory.Renew(ctx, key, owner, time.Hour); err != nil {
				return lease.RenewResult{}, err
			}
		}

		return lease.RenewResult{}, nil
	}

	return b.InMemory.Renew(ctx, key, owner, ttl)
}

// ListHeld leaves out a dead owner's lease once takeOver would let someone in.
func (b *killableBackend) ListHeld(ctx context.Context, group string) ([]lease.Held, error) {
	held, err := b.InMemory.ListHeld(ctx, group)
	if err != nil {
		return nil, err
	}

	live := held[:0]

	for _, h := range held {
		if !b.isDead(h.Holder) || !b.takeOver(h.Key) {
			live = append(live, h)
		}
	}

	return live, nil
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

// A dead process holds a session's lease and every file's lease. lockSession
// takes the session's in about one TTL and drainFiles waits out the files' in
// about one more, as on Kubernetes, where each counts from when it is first seen.
func TestLockSession_TakesOverDeadHolder(t *testing.T) {
	backend := newKillableBackend()
	backend.takeoverAfter = testLeaseOptions.TTL
	client := lease.NewClient(backend)
	store := newUploadStore(t, v1.BentoMLModelRegistryType)
	srv, u := store.serve(t, client)

	f := newFixture()
	session := openTestSession(t, store, createSession(t, srv, f.createBody("m", "v1", false)))

	ids := []string{session.Manifest.ID}
	for i := range session.Manifest.Files {
		ids = append(ids, tusUploadID(session.Manifest.ID, i))
	}

	for _, id := range ids {
		_, err := client.Hold(context.Background(), uploadLeasePrefix+id, "dead-host/1/x", testLeaseOptions)
		require.NoError(t, err)
	}

	backend.kill("dead-host/1")

	start := time.Now()
	lock, err := u.lockSession(context.Background(), session)
	require.NoError(t, err)
	require.NoError(t, u.drainFiles(context.Background(), session))
	assert.Less(t, time.Since(start), 3*testLeaseOptions.TTL, "one TTL each")

	lock.Unlock()
	assertFree(t, client, session.Manifest.ID)
}

// A file's lock held by a live holder that ignores release requests ends the
// drain in busy, naming the file, within the lock wait.
func TestDrainFiles_GivesUpOnLiveHolder(t *testing.T) {
	client := lease.NewClient(lease.NewInMemory())
	store := newUploadStore(t, v1.BentoMLModelRegistryType)
	srv, u := store.serve(t, client)

	f := newFixture()
	session := openTestSession(t, store, createSession(t, srv, f.createBody("m", "v1", false)))

	other, err := client.Hold(context.Background(), uploadLeasePrefix+tusUploadID(session.Manifest.ID, 1),
		"live-host/1/x", testLeaseOptions)
	require.NoError(t, err)

	defer other.Release() //nolint:errcheck

	start := time.Now()
	err = u.drainFiles(context.Background(), session)
	require.Error(t, err)
	assert.ErrorIs(t, err, errUploadBusy)
	assert.Contains(t, err.Error(), "another request still holds file "+session.Manifest.Files[1].Path+"; try again")
	assert.Less(t, time.Since(start), 2*u.locker.lockTimeout())

	select {
	case <-other.ReleaseRequested():
	default:
		t.Error("the holder was not asked to let go")
	}
}

func openTestSession(t *testing.T, store *uploadStore, id string) *bentoml.UploadSession {
	t.Helper()

	session, err := bentoml.OpenUploadSession(store.home, id)
	require.NoError(t, err)

	return session
}

// assertSessionFree checks that nobody holds the session's lock or any of its
// files' locks.
func assertSessionFree(t *testing.T, client *lease.Client, id string, files int) {
	t.Helper()

	assertFree(t, client, id)

	for i := range files {
		assertFree(t, client, tusUploadID(id, i))
	}
}

// assertFree checks that nobody holds the upload lock id.
func assertFree(t *testing.T, client *lease.Client, id string) {
	t.Helper()

	state, err := client.Acquire(context.Background(), uploadLeasePrefix+id, "checker/1/x", time.Second)
	require.NoError(t, err)
	assert.True(t, state.Acquired, "%s is still held by %s", id, state.Holder)

	if state.Acquired {
		_, err = client.Release(context.Background(), uploadLeasePrefix+id, "checker/1/x")
		require.NoError(t, err)
	}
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
