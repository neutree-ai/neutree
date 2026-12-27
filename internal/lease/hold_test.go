package lease

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// hookBackend is an in-memory backend whose renews can be made to fail or hang.
type hookBackend struct {
	*InMemory

	hookMu    sync.Mutex
	renewHook func() error
}

func newHookBackend() *hookBackend {
	return &hookBackend{InMemory: NewInMemory()}
}

func (h *hookBackend) Renew(ctx context.Context, key, owner string, ttl time.Duration) (RenewResult, error) {
	h.hookMu.Lock()
	hook := h.renewHook
	h.hookMu.Unlock()

	if hook != nil {
		if err := hook(); err != nil {
			return RenewResult{}, err
		}
	}

	return h.InMemory.Renew(ctx, key, owner, ttl)
}

func (h *hookBackend) setRenewHook(hook func() error) {
	h.hookMu.Lock()
	defer h.hookMu.Unlock()
	h.renewHook = hook
}

func (h *hookBackend) expiresAt(key string) time.Time {
	h.mu.Lock()
	defer h.mu.Unlock()

	if l, ok := h.leases[key]; ok {
		return l.expiresAt
	}

	return time.Time{}
}

func (h *hookBackend) setHolder(key, holder string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.leases[key].holder = holder
}

func (h *hookBackend) holder(key string) string {
	h.mu.Lock()
	defer h.mu.Unlock()

	return h.leases[key].holder
}

const testTTL = 600 * time.Millisecond

func TestHoldIsExclusive(t *testing.T) {
	c := NewClient(NewInMemory())

	l, err := c.Hold(context.Background(), "k", "a", HoldOptions{TTL: testTTL})
	require.NoError(t, err)

	defer l.Release() //nolint:errcheck

	_, err = c.Hold(context.Background(), "k", "b", HoldOptions{TTL: testTTL})
	assert.ErrorIs(t, err, ErrHeld)
}

func TestHoldKeepsLeaseAliveAcrossManyTTLs(t *testing.T) {
	c := NewClient(NewInMemory())

	l, err := c.Hold(context.Background(), "k", "a", HoldOptions{TTL: testTTL})
	require.NoError(t, err)

	time.Sleep(3 * testTTL)
	assert.NoError(t, l.Context().Err(), "the lease should still be held")

	require.NoError(t, l.Release())
	assert.ErrorIs(t, context.Cause(l.Context()), ErrReleased)

	_, err = c.Hold(context.Background(), "k", "b", HoldOptions{TTL: testTTL})
	assert.NoError(t, err, "another owner should get the released lease")
}

// The holder must stop before the lease expires in the backend, whether
// renews fail fast or hang.
func TestHoldStopsBeforeBackendExpiry(t *testing.T) {
	cases := map[string]func() error{
		"renew fails": func() error { return errors.New("connection refused") },
		"renew hangs": func() error { time.Sleep(10 * testTTL); return nil },
	}

	for name, hook := range cases {
		t.Run(name, func(t *testing.T) {
			b := newHookBackend()
			c := NewClient(b)

			l, err := c.Hold(context.Background(), "k", "a", HoldOptions{TTL: testTTL})
			require.NoError(t, err)

			// Let one renew succeed first, then break every later one.
			time.Sleep(testTTL / 2)
			b.setRenewHook(hook)

			expiry := b.expiresAt("k")

			select {
			case <-l.Context().Done():
			case <-time.After(2 * testTTL):
				t.Fatal("the lease context was not cancelled")
			}

			stoppedAt := time.Now()

			assert.ErrorIs(t, context.Cause(l.Context()), ErrLost)
			assert.True(t, stoppedAt.Before(expiry),
				"stopped at %s, backend expiry %s", stoppedAt.Format(time.StampMilli), expiry.Format(time.StampMilli))
			// TTL/2 budget: there should be most of TTL/2 left over.
			assert.Greater(t, expiry.Sub(stoppedAt), testTTL/4)
		})
	}
}

func TestHoldRetriesTransientRenewFailure(t *testing.T) {
	b := newHookBackend()
	c := NewClient(b)

	l, err := c.Hold(context.Background(), "k", "a", HoldOptions{TTL: testTTL})
	require.NoError(t, err)

	defer l.Release() //nolint:errcheck

	var mu sync.Mutex

	failures := 1

	b.setRenewHook(func() error {
		mu.Lock()
		defer mu.Unlock()

		if failures > 0 {
			failures--
			return errors.New("transient")
		}

		return nil
	})

	time.Sleep(2 * testTTL)
	assert.NoError(t, l.Context().Err(), "one failed renew should be retried, not lose the lease")
}

func TestHoldStopsWhenLeaseIsTaken(t *testing.T) {
	b := newHookBackend()
	c := NewClient(b)

	l, err := c.Hold(context.Background(), "k", "a", HoldOptions{TTL: testTTL})
	require.NoError(t, err)

	// Someone else owns the lease now, as after an expiry and takeover.
	b.setHolder("k", "b")

	select {
	case <-l.Context().Done():
	case <-time.After(testTTL):
		t.Fatal("the lease context was not cancelled")
	}

	assert.ErrorIs(t, context.Cause(l.Context()), ErrLost)

	require.NoError(t, l.Release())
	assert.Equal(t, "b", b.holder("k"), "Release must not delete another owner's lease")
}

func TestHoldNotifiesReleaseRequest(t *testing.T) {
	c := NewClient(NewInMemory())

	l, err := c.Hold(context.Background(), "k", "a", HoldOptions{TTL: testTTL})
	require.NoError(t, err)

	defer l.Release() //nolint:errcheck

	select {
	case <-l.ReleaseRequested():
		t.Fatal("no release was requested yet")
	default:
	}

	requested, err := c.RequestRelease(context.Background(), "k")
	require.NoError(t, err)
	assert.True(t, requested)

	select {
	case <-l.ReleaseRequested():
	case <-time.After(testTTL):
		t.Fatal("the holder was not told about the release request")
	}

	assert.NoError(t, l.Context().Err(), "a release request alone does not cancel the lease")
}

func TestHoldStopsWithParentContext(t *testing.T) {
	c := NewClient(NewInMemory())
	ctx, cancel := context.WithCancel(context.Background())

	l, err := c.Hold(ctx, "k", "a", HoldOptions{TTL: testTTL})
	require.NoError(t, err)

	cancel()
	<-l.done
	assert.ErrorIs(t, l.Context().Err(), context.Canceled)
}

func TestWaitHold(t *testing.T) {
	t.Run("times out while another owner holds the lease", func(t *testing.T) {
		c := NewClient(NewInMemory())

		l, err := c.Hold(context.Background(), "k", "a", HoldOptions{TTL: testTTL})
		require.NoError(t, err)

		defer l.Release() //nolint:errcheck

		ctx, cancel := context.WithTimeout(context.Background(), testTTL/2)
		defer cancel()

		start := time.Now()
		_, err = c.WaitHold(ctx, "k", "b", HoldOptions{TTL: testTTL, PollInterval: 50 * time.Millisecond})

		assert.ErrorIs(t, err, context.DeadlineExceeded)
		assert.Less(t, time.Since(start), testTTL)
	})

	t.Run("gets the lease once the holder releases it", func(t *testing.T) {
		c := NewClient(NewInMemory())

		l, err := c.Hold(context.Background(), "k", "a", HoldOptions{TTL: testTTL})
		require.NoError(t, err)

		go func() {
			time.Sleep(100 * time.Millisecond)
			_ = l.Release()
		}()

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		got, err := c.WaitHold(ctx, "k", "b", HoldOptions{TTL: testTTL, PollInterval: 20 * time.Millisecond})
		require.NoError(t, err)
		require.NoError(t, got.Release())
	})
}

func TestHoldOptionsValidation(t *testing.T) {
	c := NewClient(NewInMemory())

	_, err := c.Hold(context.Background(), "k", "a", HoldOptions{})
	assert.Error(t, err, "a zero ttl is rejected")

	_, err = c.Hold(context.Background(), "k", "a", HoldOptions{TTL: time.Second, RenewInterval: time.Second / 2})
	assert.Error(t, err, "a renew interval of TTL/2 or more is rejected")
}

func TestHoldDetachedOutlivesParentContext(t *testing.T) {
	c := NewClient(NewInMemory())
	ctx, cancel := context.WithCancel(context.Background())

	l, err := c.HoldDetached(ctx, "k", "a", HoldOptions{TTL: testTTL})
	require.NoError(t, err)

	cancel()
	time.Sleep(testTTL)
	assert.NoError(t, l.Context().Err(), "the lease keeps renewing after its parent ends")

	require.NoError(t, l.Release())
	assert.ErrorIs(t, context.Cause(l.Context()), ErrReleased)
}
