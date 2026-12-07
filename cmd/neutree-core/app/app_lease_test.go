package app

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/neutree-ai/neutree/controllers"
	mockgateway "github.com/neutree-ai/neutree/internal/gateway/mocks"
	"github.com/neutree-ai/neutree/internal/lease"
	"github.com/neutree-ai/neutree/internal/lease/leasetest"
)

// startWithLeases runs an App whose elector leads when lead is true, with a
// Lease abandoned by a dead holder and a Lease kept alive by Hold.
func startWithLeases(t *testing.T, lead bool) (cs *fake.Clientset, stop func()) {
	t.Helper()

	leaseCleanupInterval = 50 * time.Millisecond
	leaseCleanupAge = 100 * time.Millisecond

	t.Cleanup(func() {
		leaseCleanupInterval = 10 * time.Minute
		leaseCleanupAge = time.Hour
	})

	ctx := context.Background()
	cs = leasetest.NewCASClientset()
	holders := lease.NewClient(lease.NewKubernetes(cs, "ns"))

	s, err := holders.Acquire(ctx, "dead", "gone", time.Second)
	require.NoError(t, err)
	require.True(t, s.Acquired)

	live, err := holders.Hold(ctx, "live", "alive", lease.HoldOptions{TTL: time.Second})
	require.NoError(t, err)
	t.Cleanup(func() { _ = live.Release() })

	cfg := newTestCoreConfig(t, freePort(t))
	cfg.LeaderElector = fakeElector{lead: lead}
	cfg.LeaseCleaner = lease.NewKubernetes(cs, "ns")

	gw := mockgateway.NewMockGateway(t)
	gw.EXPECT().Init().Return(nil).Maybe()
	cfg.Gateway = gw

	app := NewApp(cfg, map[string]controllers.Controller{})

	runCtx, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)

	go func() { done <- app.Run(runCtx) }()

	return cs, func() {
		cancel()
		require.NoError(t, <-done)
	}
}

func leaseExists(t *testing.T, cs *fake.Clientset, key string) bool {
	t.Helper()

	_, err := cs.CoordinationV1().Leases("ns").Get(context.Background(), lease.ObjectName(key), metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return false
	}

	require.NoError(t, err)

	return true
}

func TestLeaderCleansUpExpiredLeases(t *testing.T) {
	cs, stop := startWithLeases(t, true)
	defer stop()

	// Expired after the 1s TTL counted from the first cleanup, then 100ms more.
	require.Eventually(t, func() bool { return !leaseExists(t, cs, "dead") }, 5*time.Second, 20*time.Millisecond,
		"the leader did not delete the abandoned Lease")
	assert.True(t, leaseExists(t, cs, "live"), "the leader deleted a Lease that is being renewed")
}

func TestStandbyDoesNotCleanUpLeases(t *testing.T) {
	cs, stop := startWithLeases(t, false)
	defer stop()

	time.Sleep(2 * time.Second)

	assert.True(t, leaseExists(t, cs, "dead"), "a standby deleted a Lease")

	for _, a := range cs.Actions() {
		assert.NotEqual(t, "list", a.GetVerb(), "a standby listed Leases")
	}
}

type countingCleaner struct{ calls atomic.Int32 }

func (c *countingCleaner) CleanupExpired(context.Context, time.Duration) (int, error) {
	c.calls.Add(1)
	return 0, nil
}

func TestRunLeaseCleanupStopsWithContext(t *testing.T) {
	c := &countingCleaner{}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})

	go func() {
		defer close(done)
		runLeaseCleanup(ctx, c, 10*time.Millisecond, time.Hour)
	}()

	require.Eventually(t, func() bool { return c.calls.Load() >= 3 }, time.Second, 5*time.Millisecond,
		"cleanup did not run periodically")

	cancel()

	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("cleanup kept running after the context ended")
	}

	n := c.calls.Load()
	time.Sleep(50 * time.Millisecond)
	assert.Equal(t, n, c.calls.Load())
}
