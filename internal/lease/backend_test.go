package lease

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	clocktesting "k8s.io/utils/clock/testing"

	"github.com/neutree-ai/neutree/internal/lease/leasetest"
)

const semTTL = 10 * time.Second

// replicas returns n backends that share one store, as n replicas would. They
// share clk.
type replicas func(clk *clocktesting.FakeClock, n int) []Backend

func backendKinds() map[string]replicas {
	return map[string]replicas{
		"in-memory": func(clk *clocktesting.FakeClock, n int) []Backend {
			// One process, so every caller shares one value.
			m := newInMemory(clk)
			out := make([]Backend, n)

			for i := range out {
				out[i] = m
			}

			return out
		},
		"kubernetes": func(clk *clocktesting.FakeClock, n int) []Backend {
			cs := leasetest.NewCASClientset()
			out := make([]Backend, n)

			for i := range out {
				out[i] = newKubernetes(cs, "ns", clk)
			}

			return out
		},
	}
}

func TestBackendSemantics(t *testing.T) {
	ctx := context.Background()

	cases := []struct {
		name string
		run  func(t *testing.T, clk *clocktesting.FakeClock, a, b Backend)
	}{
		{
			name: "another owner cannot acquire a live lease",
			run: func(t *testing.T, _ *clocktesting.FakeClock, a, b Backend) {
				mustAcquire(t, a, "k", "a")

				s, err := b.Acquire(ctx, "k", "b", semTTL)
				require.NoError(t, err)
				assert.False(t, s.Acquired)
				assert.Equal(t, "a", s.Holder)
			},
		},
		{
			name: "acquire by the holder extends the lease",
			run: func(t *testing.T, clk *clocktesting.FakeClock, a, b Backend) {
				mustAcquire(t, a, "k", "a")
				assertHeld(t, b, "k")

				clk.Step(semTTL * 3 / 4)
				mustAcquire(t, a, "k", "a")

				clk.Step(semTTL * 3 / 4)
				assertHeld(t, b, "k")
			},
		},
		{
			name: "another owner takes over after expiry and the old holder cannot renew",
			run: func(t *testing.T, clk *clocktesting.FakeClock, a, b Backend) {
				mustAcquire(t, a, "k", "a")
				assertHeld(t, b, "k")

				clk.Step(semTTL)
				mustAcquire(t, b, "k", "b")

				r, err := a.Renew(ctx, "k", "a", semTTL)
				require.NoError(t, err)
				assert.False(t, r.Renewed)
			},
		},
		{
			name: "an expired lease cannot be renewed",
			run: func(t *testing.T, clk *clocktesting.FakeClock, a, _ Backend) {
				mustAcquire(t, a, "k", "a")

				clk.Step(semTTL)

				r, err := a.Renew(ctx, "k", "a", semTTL)
				require.NoError(t, err)
				assert.False(t, r.Renewed)
			},
		},
		{
			name: "renew keeps the lease past its first ttl",
			run: func(t *testing.T, clk *clocktesting.FakeClock, a, b Backend) {
				mustAcquire(t, a, "k", "a")
				assertHeld(t, b, "k")

				for range 4 {
					clk.Step(semTTL / 2)

					r, err := a.Renew(ctx, "k", "a", semTTL)
					require.NoError(t, err)
					require.True(t, r.Renewed)
					assertHeld(t, b, "k")
				}
			},
		},
		{
			name: "release request reaches the holder and is cleared on takeover",
			run: func(t *testing.T, clk *clocktesting.FakeClock, a, b Backend) {
				requested, err := b.RequestRelease(ctx, "k")
				require.NoError(t, err)
				assert.False(t, requested, "nobody holds the lease yet")

				mustAcquire(t, a, "k", "a")

				requested, err = b.RequestRelease(ctx, "k")
				require.NoError(t, err)
				assert.True(t, requested)

				r, err := a.Renew(ctx, "k", "a", semTTL)
				require.NoError(t, err)
				assert.True(t, r.Renewed)
				assert.True(t, r.ReleaseRequested)

				s := mustAcquire(t, a, "k", "a")
				assert.True(t, s.ReleaseRequested, "acquire by the holder reports the request too")

				assertHeld(t, b, "k")
				clk.Step(semTTL)

				s = mustAcquire(t, b, "k", "b")
				assert.False(t, s.ReleaseRequested)

				r, err = b.Renew(ctx, "k", "b", semTTL)
				require.NoError(t, err)
				assert.False(t, r.ReleaseRequested)
			},
		},
		{
			name: "release request on an expired lease reports nobody to ask",
			run: func(t *testing.T, clk *clocktesting.FakeClock, a, b Backend) {
				mustAcquire(t, a, "k", "a")
				assertHeld(t, b, "k")

				clk.Step(semTTL)

				requested, err := b.RequestRelease(ctx, "k")
				require.NoError(t, err)
				assert.False(t, requested)
			},
		},
		{
			name: "release requests do not delay takeover of a dead holder",
			run: func(t *testing.T, clk *clocktesting.FakeClock, a, b Backend) {
				mustAcquire(t, a, "k", "a")
				assertHeld(t, b, "k")

				// The waiter asks again on every poll, as callers do.
				for range 3 {
					clk.Step(semTTL / 4)

					requested, err := b.RequestRelease(ctx, "k")
					require.NoError(t, err)
					require.True(t, requested)
					assertHeld(t, b, "k")
				}

				clk.Step(semTTL / 4)
				mustAcquire(t, b, "k", "b")
			},
		},
		{
			name: "a renewing holder keeps the lease while others request release",
			run: func(t *testing.T, clk *clocktesting.FakeClock, a, b Backend) {
				mustAcquire(t, a, "k", "a")

				for range 8 {
					requested, err := b.RequestRelease(ctx, "k")
					require.NoError(t, err)
					require.True(t, requested)
					assertHeld(t, b, "k")

					clk.Step(semTTL / 4)

					r, err := a.Renew(ctx, "k", "a", semTTL)
					require.NoError(t, err)
					require.True(t, r.Renewed)
					assert.True(t, r.ReleaseRequested)

					clk.Step(semTTL / 4)
					assertHeld(t, b, "k")
				}
			},
		},
		{
			name: "release deletes only the caller's own lease",
			run: func(t *testing.T, _ *clocktesting.FakeClock, a, b Backend) {
				mustAcquire(t, a, "k", "a")

				released, err := b.Release(ctx, "k", "b")
				require.NoError(t, err)
				assert.False(t, released)
				assertHeld(t, b, "k")

				released, err = a.Release(ctx, "k", "a")
				require.NoError(t, err)
				assert.True(t, released)

				mustAcquire(t, b, "k", "b")

				released, err = a.Release(ctx, "missing", "a")
				require.NoError(t, err)
				assert.False(t, released)
			},
		},
	}

	for kind, newReplicas := range backendKinds() {
		for _, tc := range append(cases, listHeldCases...) {
			t.Run(kind+"/"+tc.name, func(t *testing.T) {
				clk := clocktesting.NewFakeClock(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
				r := newReplicas(clk, 2)
				tc.run(t, clk, r[0], r[1])
			})
		}
	}
}

// Many replicas racing for one lease, free or expired: exactly one wins.
func TestBackendConcurrentAcquire(t *testing.T) {
	ctx := context.Background()

	for kind, newReplicas := range backendKinds() {
		t.Run(kind, func(t *testing.T) {
			clk := clocktesting.NewFakeClock(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
			const n = 16
			r := newReplicas(clk, n+1)

			race := func(key string) int32 {
				var (
					wg  sync.WaitGroup
					won atomic.Int32
				)

				start := make(chan struct{})

				for i := range n {
					wg.Add(1)

					go func() {
						defer wg.Done()
						<-start

						s, err := r[i].Acquire(ctx, key, string(rune('a'+i)), semTTL)
						assert.NoError(t, err)

						if s.Acquired {
							won.Add(1)
						}
					}()
				}

				close(start)
				wg.Wait()

				return won.Load()
			}

			assert.EqualValues(t, 1, race("free"))

			mustAcquire(t, r[n], "expired", "old")

			for i := range n {
				assertHeld(t, r[i], "expired")
			}

			clk.Step(semTTL)
			assert.EqualValues(t, 1, race("expired"))
		})
	}
}

var listHeldCases = []struct {
	name string
	run  func(t *testing.T, clk *clocktesting.FakeClock, a, b Backend)
}{
	{
		name: "list held returns the live leases of one group",
		run: func(t *testing.T, _ *clocktesting.FakeClock, a, b Backend) {
			mustAcquire(t, a, "up/s1/0", "a")
			mustAcquire(t, a, "up/s1/1", "b")
			mustAcquire(t, a, "up/s1", "a")
			mustAcquire(t, a, "up/s2/0", "a")
			mustAcquire(t, a, "up/s1/0/x", "a")

			assert.ElementsMatch(t, []string{"up/s1/0", "up/s1/1"}, heldKeys(t, b, "up/s1"))
			assert.Equal(t, []string{"up/s1"}, heldKeys(t, b, "up"))
			assert.Empty(t, heldKeys(t, b, "other"))
		},
	},
	{
		name: "list held leaves out released and expired leases",
		run: func(t *testing.T, clk *clocktesting.FakeClock, a, b Backend) {
			mustAcquire(t, a, "g/released", "a")
			mustAcquire(t, a, "g/expires", "a")
			mustAcquire(t, a, "g/renewed", "a")
			assert.Len(t, heldKeys(t, b, "g"), 3, "also starts the observer's expiry clock")

			released, err := a.Release(context.Background(), "g/released", "a")
			require.NoError(t, err)
			require.True(t, released)

			clk.Step(semTTL / 2)

			r, err := a.Renew(context.Background(), "g/renewed", "a", semTTL)
			require.NoError(t, err)
			require.True(t, r.Renewed)
			assert.ElementsMatch(t, []string{"g/expires", "g/renewed"}, heldKeys(t, b, "g"))

			clk.Step(semTTL / 2)
			assert.Equal(t, []string{"g/renewed"}, heldKeys(t, b, "g"))
		},
	},
}

func heldKeys(t *testing.T, b Backend, group string) []string {
	t.Helper()

	held, err := b.ListHeld(context.Background(), group)
	require.NoError(t, err)

	keys := []string{}
	for _, h := range held {
		keys = append(keys, h.Key)
	}

	return keys
}

func mustAcquire(t *testing.T, b Backend, key, owner string) State {
	t.Helper()

	s, err := b.Acquire(context.Background(), key, owner, semTTL)
	require.NoError(t, err)
	require.True(t, s.Acquired, "%s should get %s, held by %q", owner, key, s.Holder)

	return s
}

// assertHeld checks that an outsider cannot take key. It also makes a
// Kubernetes backend record what it sees, which starts its expiry clock.
func assertHeld(t *testing.T, b Backend, key string) {
	t.Helper()

	s, err := b.Acquire(context.Background(), key, "outsider", semTTL)
	require.NoError(t, err)
	assert.False(t, s.Acquired, "%s should still be held", key)
}
