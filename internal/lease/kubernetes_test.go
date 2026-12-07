package lease

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	coordinationv1 "k8s.io/api/coordination/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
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
	assert.Equal(t, "true", l.Labels[LabelLease])
	assert.Equal(t, "model/a b", l.Annotations[AnnotationKey])
	assert.Equal(t, "a", *l.Spec.HolderIdentity)
	assert.Equal(t, int32(2), *l.Spec.LeaseDurationSeconds, "sub-second TTLs round up")
}

func TestKubernetesRejectsHashCollision(t *testing.T) {
	ctx := context.Background()
	cs := leasetest.NewCASClientset()

	_, err := cs.CoordinationV1().Leases("ns").Create(ctx, &coordinationv1.Lease{
		ObjectMeta: metav1.ObjectMeta{Name: ObjectName("k"), Annotations: map[string]string{AnnotationKey: "other"}},
	}, metav1.CreateOptions{})
	require.NoError(t, err)

	_, err = NewKubernetes(cs, "ns").Acquire(ctx, "k", "a", semTTL)
	assert.ErrorContains(t, err, "belongs to key")
}

// Expiry is measured from when this process first sees a version of the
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

func TestKubernetesCleanupSkipsForeignLeases(t *testing.T) {
	ctx := context.Background()
	clk := clocktesting.NewFakeClock(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	cs := leasetest.NewCASClientset()
	leases := cs.CoordinationV1().Leases("ns")

	// The core leader Lease has no label; one with the label but another name
	// is not ours either.
	for _, l := range []*coordinationv1.Lease{
		{ObjectMeta: metav1.ObjectMeta{Name: "neutree-core-leader"}, Spec: coordinationv1.LeaseSpec{LeaseDurationSeconds: ptr.To[int32](1)}},
		{ObjectMeta: metav1.ObjectMeta{Name: "other", Labels: map[string]string{LabelLease: "true"}}},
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
