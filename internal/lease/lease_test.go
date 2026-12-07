package lease

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type row struct {
	holder           string
	expiresAt        time.Time
	releaseRequested bool
}

// fakeDB mirrors the api.lease_* semantics in memory, using the local clock as
// the database clock.
type fakeDB struct {
	mu   sync.Mutex
	rows map[string]*row

	// renewHook, if set, runs before each renew; a non-nil error fails it.
	renewHook func() error
	renews    int
}

func newFakeDB() *fakeDB {
	return &fakeDB{rows: map[string]*row{}}
}

func (f *fakeDB) expiresAt(key string) time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()

	if r, ok := f.rows[key]; ok {
		return r.expiresAt
	}

	return time.Time{}
}

func (f *fakeDB) setRenewHook(h func() error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.renewHook = h
}

func (f *fakeDB) CallDatabaseFunction(name string, params map[string]interface{}, result interface{}) error {
	if name == "lease_renew" {
		f.mu.Lock()
		hook := f.renewHook
		f.renews++
		f.mu.Unlock()

		if hook != nil {
			if err := hook(); err != nil {
				return err
			}
		}
	}

	f.mu.Lock()
	defer f.mu.Unlock()

	now := time.Now()
	key, _ := params["p_key"].(string)
	owner, _ := params["p_owner"].(string)

	var ttl time.Duration
	if ms, ok := params["p_ttl_ms"].(int64); ok {
		ttl = time.Duration(ms) * time.Millisecond
	}

	var out interface{}

	switch name {
	case "lease_acquire":
		r, ok := f.rows[key]

		switch {
		case !ok || !r.expiresAt.After(now):
			f.rows[key] = &row{holder: owner, expiresAt: now.Add(ttl)}
			out = []State{{Acquired: true, Holder: owner, ExpiresAt: now.Add(ttl)}}
		case r.holder == owner:
			r.expiresAt = now.Add(ttl)
			out = []State{{Acquired: true, Holder: owner, ExpiresAt: r.expiresAt, ReleaseRequested: r.releaseRequested}}
		default:
			out = []State{{Holder: r.holder, ExpiresAt: r.expiresAt, ReleaseRequested: r.releaseRequested}}
		}
	case "lease_renew":
		r, ok := f.rows[key]
		if !ok || r.holder != owner || !r.expiresAt.After(now) {
			out = []RenewResult{{}}
		} else {
			r.expiresAt = now.Add(ttl)
			out = []RenewResult{{Renewed: true, ExpiresAt: r.expiresAt, ReleaseRequested: r.releaseRequested}}
		}
	case "lease_release":
		r, ok := f.rows[key]
		released := ok && r.holder == owner

		if released {
			delete(f.rows, key)
		}

		out = released
	case "lease_request_release":
		r, ok := f.rows[key]
		live := ok && r.expiresAt.After(now)

		if live {
			r.releaseRequested = true
		}

		out = live
	default:
		return errors.New("unknown function " + name)
	}

	raw, err := json.Marshal(out)
	if err != nil {
		return err
	}

	return json.Unmarshal(raw, result)
}

const testTTL = 600 * time.Millisecond

func TestHoldIsExclusive(t *testing.T) {
	c := NewClient(newFakeDB())

	l, err := c.Hold(context.Background(), "k", "a", HoldOptions{TTL: testTTL})
	require.NoError(t, err)

	defer l.Release() //nolint:errcheck

	_, err = c.Hold(context.Background(), "k", "b", HoldOptions{TTL: testTTL})
	assert.ErrorIs(t, err, ErrHeld)
}

func TestHoldKeepsLeaseAliveAcrossManyTTLs(t *testing.T) {
	db := newFakeDB()
	c := NewClient(db)

	l, err := c.Hold(context.Background(), "k", "a", HoldOptions{TTL: testTTL})
	require.NoError(t, err)

	time.Sleep(3 * testTTL)
	assert.NoError(t, l.Context().Err(), "the lease should still be held")

	require.NoError(t, l.Release())
	assert.ErrorIs(t, context.Cause(l.Context()), ErrReleased)

	_, err = c.Hold(context.Background(), "k", "b", HoldOptions{TTL: testTTL})
	assert.NoError(t, err, "another owner should get the released lease")
}

// The holder must stop before the lease expires in the database, whether
// renews fail fast or hang.
func TestHoldStopsBeforeDatabaseExpiry(t *testing.T) {
	cases := map[string]func() error{
		"renew fails": func() error { return errors.New("connection refused") },
		"renew hangs": func() error { time.Sleep(10 * testTTL); return nil },
	}

	for name, hook := range cases {
		t.Run(name, func(t *testing.T) {
			db := newFakeDB()
			c := NewClient(db)

			l, err := c.Hold(context.Background(), "k", "a", HoldOptions{TTL: testTTL})
			require.NoError(t, err)

			// Let one renew succeed first, then break every later one.
			time.Sleep(testTTL / 2)
			db.setRenewHook(hook)

			expiry := db.expiresAt("k")

			select {
			case <-l.Context().Done():
			case <-time.After(2 * testTTL):
				t.Fatal("the lease context was not cancelled")
			}

			stoppedAt := time.Now()

			assert.ErrorIs(t, context.Cause(l.Context()), ErrLost)
			assert.True(t, stoppedAt.Before(expiry),
				"stopped at %s, database expiry %s", stoppedAt.Format(time.StampMilli), expiry.Format(time.StampMilli))
			// TTL/2 budget: there should be most of TTL/2 left over.
			assert.Greater(t, expiry.Sub(stoppedAt), testTTL/4)
		})
	}
}

func TestHoldRetriesTransientRenewFailure(t *testing.T) {
	db := newFakeDB()
	c := NewClient(db)

	l, err := c.Hold(context.Background(), "k", "a", HoldOptions{TTL: testTTL})
	require.NoError(t, err)

	defer l.Release() //nolint:errcheck

	var mu sync.Mutex

	failures := 1

	db.setRenewHook(func() error {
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
	db := newFakeDB()
	c := NewClient(db)

	l, err := c.Hold(context.Background(), "k", "a", HoldOptions{TTL: testTTL})
	require.NoError(t, err)

	// Someone else owns the row now, as after an expiry and takeover.
	db.mu.Lock()
	db.rows["k"].holder = "b"
	db.mu.Unlock()

	select {
	case <-l.Context().Done():
	case <-time.After(testTTL):
		t.Fatal("the lease context was not cancelled")
	}

	assert.ErrorIs(t, context.Cause(l.Context()), ErrLost)

	require.NoError(t, l.Release())
	assert.Equal(t, "b", db.rows["k"].holder, "Release must not delete another owner's lease")
}

func TestHoldNotifiesReleaseRequest(t *testing.T) {
	c := NewClient(newFakeDB())

	l, err := c.Hold(context.Background(), "k", "a", HoldOptions{TTL: testTTL})
	require.NoError(t, err)

	defer l.Release() //nolint:errcheck

	select {
	case <-l.ReleaseRequested():
		t.Fatal("no release was requested yet")
	default:
	}

	requested, err := c.RequestRelease("k")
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
	c := NewClient(newFakeDB())
	ctx, cancel := context.WithCancel(context.Background())

	l, err := c.Hold(ctx, "k", "a", HoldOptions{TTL: testTTL})
	require.NoError(t, err)

	cancel()
	<-l.done
	assert.ErrorIs(t, l.Context().Err(), context.Canceled)
}

func TestWaitHold(t *testing.T) {
	t.Run("times out while another owner holds the lease", func(t *testing.T) {
		c := NewClient(newFakeDB())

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
		c := NewClient(newFakeDB())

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
	c := NewClient(newFakeDB())

	_, err := c.Hold(context.Background(), "k", "a", HoldOptions{})
	assert.Error(t, err, "a zero ttl is rejected")

	_, err = c.Hold(context.Background(), "k", "a", HoldOptions{TTL: time.Second, RenewInterval: time.Second / 2})
	assert.Error(t, err, "a renew interval of TTL/2 or more is rejected")
}
