package lease

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	coordinationv1 "k8s.io/api/coordination/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/utils/clock"
	clocktesting "k8s.io/utils/clock/testing"
	"k8s.io/utils/ptr"

	"github.com/neutree-ai/neutree/internal/lease/leasetest"
)

func TestObjectName(t *testing.T) {
	keys := []string{"", "model/qwen:7b", strings.Repeat("x/", 300), "UPPER case_and spaces"}
	names := map[string]bool{}

	for _, key := range keys {
		name := ObjectName(key)
		assert.Empty(t, validation.IsDNS1123Subdomain(name), "%q -> %q", key, name)
		assert.Empty(t, validation.IsDNS1123Label(name), "%q -> %q", key, name)
		names[name] = true
	}

	assert.Len(t, names, len(keys))
	assert.Equal(t, ObjectName("a"), ObjectName("a"))
}

func TestKubernetesLeaseObject(t *testing.T) {
	ctx := context.Background()
	cs := leasetest.NewCASClientset()
	k := NewKubernetes(cs, "ns")

	_, err := k.Acquire(ctx, "model/a b", "a", 1500*time.Millisecond)
	require.NoError(t, err)

	l, err := cs.CoordinationV1().Leases("ns").Get(ctx, ObjectName("model/a b"), metav1.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, "true", l.Labels[labelLease])
	assert.Equal(t, "model/a b", l.Annotations[annotationKey])
	assert.Equal(t, "a", *l.Spec.HolderIdentity)
	assert.Equal(t, int32(2), *l.Spec.LeaseDurationSeconds, "sub-second TTLs round up")
}

// ListHeld is one consistent List, whatever the group's size, and finds a
// Lease written before the group label existed once it is acquired again.
func TestKubernetesListHeld(t *testing.T) {
	ctx := context.Background()
	cs := leasetest.NewCASClientset()
	k := NewKubernetes(cs, "ns")

	for i := range 50 {
		_, err := k.Acquire(ctx, "up/s/"+strconv.Itoa(i), "a", time.Minute)
		require.NoError(t, err)
	}

	var lists []metav1.ListOptions

	cs.PrependReactor("list", "leases", func(action k8stesting.Action) (bool, runtime.Object, error) {
		if a, ok := action.(k8stesting.ListActionImpl); ok {
			lists = append(lists, a.ListOptions)
		}

		return false, nil, nil
	})

	held, err := k.ListHeld(ctx, "up/s")
	require.NoError(t, err)
	assert.Len(t, held, 50)
	require.Len(t, lists, 1)
	assert.Empty(t, lists[0].ResourceVersion, "a quorum read, not the watch cache")

	// An object from before the label: invisible until its next acquire.
	name := ObjectName("up/s/0")
	l, err := cs.CoordinationV1().Leases("ns").Get(ctx, name, metav1.GetOptions{})
	require.NoError(t, err)
	delete(l.Labels, labelGroup)
	_, err = cs.CoordinationV1().Leases("ns").Update(ctx, l, metav1.UpdateOptions{})
	require.NoError(t, err)

	held, err = k.ListHeld(ctx, "up/s")
	require.NoError(t, err)
	assert.Len(t, held, 49)

	_, err = k.Acquire(ctx, "up/s/0", "a", time.Minute)
	require.NoError(t, err)

	held, err = k.ListHeld(ctx, "up/s")
	require.NoError(t, err)
	assert.Len(t, held, 50)
}

func TestKubernetesRejectsHashCollision(t *testing.T) {
	ctx := context.Background()
	cs := leasetest.NewCASClientset()

	_, err := cs.CoordinationV1().Leases("ns").Create(ctx, &coordinationv1.Lease{
		ObjectMeta: metav1.ObjectMeta{Name: ObjectName("k"), Annotations: map[string]string{annotationKey: "other"}},
	}, metav1.CreateOptions{})
	require.NoError(t, err)

	_, err = NewKubernetes(cs, "ns").Acquire(ctx, "k", "a", semTTL)
	assert.ErrorContains(t, err, "belongs to key")
}

// Expiry is measured from when this process first sees a new spec of the
// Lease, so neither renewTime nor the holder's clock matters, and a replica
// that starts late waits a full TTL.
func TestKubernetesExpiryIgnoresRenewTime(t *testing.T) {
	ctx := context.Background()
	clk := clocktesting.NewFakeClock(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	cs := leasetest.NewCASClientset()
	a := newKubernetes(cs, "ns", clk)

	mustAcquire(t, a, "k", "a")

	// A holder whose clock is far behind.
	leases := cs.CoordinationV1().Leases("ns")
	l, err := leases.Get(ctx, ObjectName("k"), metav1.GetOptions{})
	require.NoError(t, err)

	l.Spec.RenewTime = ptr.To(metav1.NewMicroTime(time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)))
	_, err = leases.Update(ctx, l, metav1.UpdateOptions{})
	require.NoError(t, err)

	clk.Step(semTTL)

	late := newKubernetes(cs, "ns", clk)
	s, err := late.Acquire(ctx, "k", "late", semTTL)
	require.NoError(t, err)
	assert.False(t, s.Acquired, "a replica that just saw the lease must wait")
	assert.Equal(t, clk.Now().Add(semTTL), s.ExpiresAt)

	clk.Step(semTTL - time.Second)
	assertHeld(t, late, "k")

	clk.Step(time.Second)
	mustAcquire(t, late, "k", "late")
}

// A holder whose clock does not move still makes progress on every renew, so
// others do not take over while it holds the lease.
func TestKubernetesRenewWithStoppedClockCounts(t *testing.T) {
	ctx := context.Background()
	stopped := clocktesting.NewFakeClock(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	clk := clocktesting.NewFakeClock(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	cs := leasetest.NewCASClientset()
	a := newKubernetes(cs, "ns", stopped)
	b := newKubernetes(cs, "ns", clk)

	mustAcquire(t, a, "k", "a")
	assertHeld(t, b, "k")

	for range 4 {
		clk.Step(semTTL / 2)

		r, err := a.Renew(ctx, "k", "a", semTTL)
		require.NoError(t, err)
		require.True(t, r.Renewed)

		assertHeld(t, b, "k")
	}
}

// Hold over the Kubernetes backend with real time: renews keep the lease,
// another replica's release request reaches the holder, Release deletes it.
func TestKubernetesHold(t *testing.T) {
	ctx := context.Background()
	cs := leasetest.NewCASClientset()
	a := NewClient(newKubernetes(cs, "ns", clock.RealClock{}))
	b := NewClient(newKubernetes(cs, "ns", clock.RealClock{}))

	l, err := a.Hold(ctx, "k", "a", HoldOptions{TTL: time.Second})
	require.NoError(t, err)

	_, err = b.Hold(ctx, "k", "b", HoldOptions{TTL: time.Second})
	require.ErrorIs(t, err, ErrHeld)

	time.Sleep(1500 * time.Millisecond)
	require.NoError(t, l.Context().Err())

	_, err = b.Hold(ctx, "k", "b", HoldOptions{TTL: time.Second})
	require.ErrorIs(t, err, ErrHeld, "renewed past one TTL")

	requested, err := b.RequestRelease(ctx, "k")
	require.NoError(t, err)
	require.True(t, requested)

	select {
	case <-l.ReleaseRequested():
	case <-time.After(time.Second):
		t.Fatal("the holder was not told about the release request")
	}

	require.NoError(t, l.Release())

	_, err = cs.CoordinationV1().Leases("ns").Get(ctx, ObjectName("k"), metav1.GetOptions{})
	assert.True(t, apierrors.IsNotFound(err), "Release deletes the Lease: %v", err)

	got, err := b.Hold(ctx, "k", "b", HoldOptions{TTL: time.Second})
	require.NoError(t, err)
	require.NoError(t, got.Release())
}

func TestKubernetesCleanupExpired(t *testing.T) {
	ctx := context.Background()
	clk := clocktesting.NewFakeClock(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	cs := leasetest.NewCASClientset()
	a := newKubernetes(cs, "ns", clk)
	c := newKubernetes(cs, "ns", clk)

	mustAcquire(t, a, "dead", "a")
	mustAcquire(t, a, "live", "a")

	// Expiry is judged by local observation, so the first call only records.
	n, err := c.CleanupExpired(ctx, semTTL/5)
	require.NoError(t, err)
	assert.Zero(t, n)

	clk.Step(semTTL / 2)

	r, err := a.Renew(ctx, "live", "a", semTTL)
	require.NoError(t, err)
	require.True(t, r.Renewed)

	clk.Step(semTTL / 2)

	n, err = c.CleanupExpired(ctx, semTTL/5)
	require.NoError(t, err)
	assert.Zero(t, n, "dead has expired but not for long enough")

	clk.Step(semTTL / 5)

	n, err = c.CleanupExpired(ctx, semTTL/5)
	require.NoError(t, err)
	assert.Equal(t, 1, n)

	assertHeld(t, c, "live")
	mustAcquire(t, c, "dead", "c")
}

func TestKubernetesCleanupSkipsForeignLeases(t *testing.T) {
	ctx := context.Background()
	clk := clocktesting.NewFakeClock(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	cs := leasetest.NewCASClientset()
	leases := cs.CoordinationV1().Leases("ns")

	// The core leader Lease has no label; one with the label but another name
	// is not ours either.
	for _, l := range []*coordinationv1.Lease{
		{ObjectMeta: metav1.ObjectMeta{Name: "neutree-core-leader"}, Spec: coordinationv1.LeaseSpec{LeaseDurationSeconds: ptr.To[int32](1)}},
		{ObjectMeta: metav1.ObjectMeta{Name: "other", Labels: map[string]string{labelLease: "true"}}},
	} {
		_, err := leases.Create(ctx, l, metav1.CreateOptions{})
		require.NoError(t, err)
	}

	k := newKubernetes(cs, "ns", clk)

	for range 2 {
		n, err := k.CleanupExpired(ctx, 0)
		require.NoError(t, err)
		assert.Zero(t, n)
		clk.Step(time.Hour)
	}

	list, err := leases.List(ctx, metav1.ListOptions{})
	require.NoError(t, err)
	assert.Len(t, list.Items, 2)
}

func TestNewBackend(t *testing.T) {
	inCluster := func() (*rest.Config, error) { return &rest.Config{Host: "https://127.0.0.1:6443"}, nil }

	var got *rest.Config

	newClient := func(cfg *rest.Config) (kubernetes.Interface, error) {
		got = cfg
		return leasetest.NewCASClientset(), nil
	}

	t.Run("outside kubernetes is in-process", func(t *testing.T) {
		b, err := newBackend(func() (*rest.Config, error) { return nil, rest.ErrNotInCluster }, "", newClient)
		require.NoError(t, err)
		require.IsType(t, &InMemory{}, b)
	})

	t.Run("in-cluster config error is fatal", func(t *testing.T) {
		_, err := newBackend(func() (*rest.Config, error) { return nil, errors.New("bad token") }, "ns", newClient)
		require.ErrorContains(t, err, "bad token")
	})

	t.Run("in kubernetes without namespace is fatal", func(t *testing.T) {
		_, err := newBackend(inCluster, "", newClient)
		require.ErrorContains(t, err, "namespace")
	})

	t.Run("in kubernetes uses its own rate limits", func(t *testing.T) {
		b, err := newBackend(inCluster, "ns", newClient)
		require.NoError(t, err)
		require.IsType(t, &Kubernetes{}, b)
		require.Equal(t, float32(clientQPS), got.QPS)
		require.Equal(t, clientBurst, got.Burst)
	})

	t.Run("the clientset applies the rate limits", func(t *testing.T) {
		var qps float32

		_, err := newBackend(inCluster, "ns", func(cfg *rest.Config) (kubernetes.Interface, error) {
			cs, err := kubernetes.NewForConfig(cfg)
			if err == nil {
				qps = cs.CoordinationV1().RESTClient().(*rest.RESTClient).GetRateLimiter().QPS()
			}

			return cs, err
		})
		require.NoError(t, err)
		require.Equal(t, float32(clientQPS), qps)

		b, err := NewBackend(inCluster, "ns")
		require.NoError(t, err)
		require.IsType(t, &Kubernetes{}, b)
	})
}
