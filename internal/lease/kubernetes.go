package lease

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math"
	"strings"
	"sync"
	"time"

	"github.com/pkg/errors"
	coordinationv1 "k8s.io/api/coordination/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	coordinationclient "k8s.io/client-go/kubernetes/typed/coordination/v1"
	"k8s.io/client-go/rest"
	"k8s.io/utils/clock"
	"k8s.io/utils/ptr"
)

const (
	// labelLease marks the Lease objects this package manages.
	labelLease = "neutree.ai/lease"
	// labelGroup holds a hash of the key's Group, so ListHeld is one List.
	labelGroup = "neutree.ai/lease-group"
	// annotationKey keeps the original key, since the object name is a hash.
	annotationKey = "neutree.ai/lease-key"
	// annotationReleaseRequested is set by RequestRelease and cleared on takeover.
	annotationReleaseRequested = "neutree.ai/release-requested"

	objectNamePrefix = "neutree-lease-"
	// 32 hex characters keep 128 bits of the hash.
	objectNameHashLen = 32
	// Conflicts come from concurrent writers on the same Lease; a few
	// re-reads settle them.
	maxConflictRetries = 5

	// Every held lease renews each TTL/4 through one client per process, so
	// client-go's default of 5 QPS would delay renewals once a few dozen
	// leases are held. The values are kube-scheduler's defaults.
	clientQPS   = 50
	clientBurst = 100
)

// Kubernetes keeps each lease in a coordination.k8s.io Lease object and
// changes it only with compare-and-swap on resourceVersion.
//
// Expiry does not depend on synchronized clocks, the same as client-go leader
// election: this process treats a lease as expired only after its spec has
// stayed the same for leaseDurationSeconds, counted on the local clock from when
// this process first saw that spec. Only the holder's acquire and renew write
// the spec, so a release request, which writes an annotation, does not delay
// takeover. spec.renewTime is compared for change only, never against a clock.
// The cost is takeover delay: a process that sees a dead holder's Lease for the
// first time waits a full TTL from then.
//
// The observations live in this value, so callers should keep one Kubernetes
// for the life of the process.
type Kubernetes struct {
	leases coordinationclient.LeaseInterface
	clock  clock.PassiveClock

	mu       sync.Mutex
	observed map[string]observation
}

type observation struct {
	uid  types.UID
	spec coordinationv1.LeaseSpec
	at   time.Time
}

var _ Backend = (*Kubernetes)(nil)

func NewKubernetes(client kubernetes.Interface, namespace string) *Kubernetes {
	return newKubernetes(client, namespace, clock.RealClock{})
}

func newKubernetes(client kubernetes.Interface, namespace string, clk clock.PassiveClock) *Kubernetes {
	return &Kubernetes{
		leases:   client.CoordinationV1().Leases(namespace),
		clock:    clk,
		observed: map[string]observation{},
	}
}

// NewBackend picks the backend the way neutree-core picks its leader elector:
// Kubernetes Leases in namespace when running in a pod, in-process otherwise.
// The Kubernetes backend gets a clientset of its own.
func NewBackend(inClusterConfig func() (*rest.Config, error), namespace string) (Backend, error) {
	return newBackend(inClusterConfig, namespace, func(cfg *rest.Config) (kubernetes.Interface, error) {
		return kubernetes.NewForConfig(cfg)
	})
}

func newBackend(
	inClusterConfig func() (*rest.Config, error),
	namespace string,
	newClient func(*rest.Config) (kubernetes.Interface, error),
) (Backend, error) {
	cfg, err := inClusterConfig()
	if errors.Is(err, rest.ErrNotInCluster) {
		return NewInMemory(), nil
	}

	if err != nil {
		return nil, errors.Wrap(err, "failed to load in-cluster config for leases")
	}

	if namespace == "" {
		return nil, errors.New("lease namespace unknown in Kubernetes: set POD_NAMESPACE")
	}

	cfg = rest.CopyConfig(cfg)
	cfg.QPS = clientQPS
	cfg.Burst = clientBurst

	client, err := newClient(cfg)
	if err != nil {
		return nil, errors.Wrap(err, "failed to create kubeclient for leases")
	}

	return NewKubernetes(client, namespace), nil
}

// ObjectName returns the name of the Lease object that stores key. Keys may
// hold any characters and be of any length, so the name is a hash.
func ObjectName(key string) string {
	return objectNamePrefix + shortHash(key)
}

func shortHash(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])[:objectNameHashLen]
}

// setGroupLabel labels l with key's group. Objects written before the label
// existed get it on their next acquire.
func setGroupLabel(l *coordinationv1.Lease, key string) {
	group := Group(key)
	if group == "" {
		return
	}

	if l.Labels == nil {
		l.Labels = map[string]string{}
	}

	l.Labels[labelGroup] = shortHash(group)
}

func durationSeconds(ttl time.Duration) int32 {
	s := math.Ceil(ttl.Seconds())
	if s < 1 {
		return 1
	}

	if s > math.MaxInt32 {
		return math.MaxInt32
	}

	return int32(s)
}

func leaseDuration(l *coordinationv1.Lease) time.Duration {
	if l.Spec.LeaseDurationSeconds == nil {
		return 0
	}

	return time.Duration(*l.Spec.LeaseDurationSeconds) * time.Second
}

func holderOf(l *coordinationv1.Lease) string {
	return ptr.Deref(l.Spec.HolderIdentity, "")
}

// extended returns a copy of l renewed at now for ttl.
func extended(l *coordinationv1.Lease, ttl time.Duration, now time.Time) *coordinationv1.Lease {
	next := l.DeepCopy()
	next.Spec.LeaseDurationSeconds = ptr.To(durationSeconds(ttl))

	// The apiserver keeps microseconds. A renew must change the spec, or
	// others would not count it and could take over while this holder runs.
	renew := now.Truncate(time.Microsecond)
	if prev := l.Spec.RenewTime; prev != nil && renew.Equal(prev.Truncate(time.Microsecond)) {
		renew = renew.Add(time.Microsecond)
	}

	next.Spec.RenewTime = ptr.To(metav1.NewMicroTime(renew))

	return next
}

// observe records l's spec if it is new to this process, and returns when the
// lease expires as seen from here.
func (k *Kubernetes) observe(l *coordinationv1.Lease) time.Time {
	k.mu.Lock()
	defer k.mu.Unlock()

	o, ok := k.observed[l.Name]
	if !ok || o.uid != l.UID || !apiequality.Semantic.DeepEqual(o.spec, l.Spec) {
		o = observation{uid: l.UID, spec: *l.Spec.DeepCopy(), at: k.clock.Now()}
		k.observed[l.Name] = o
	}

	return o.at.Add(leaseDuration(l))
}

// wrote records a Lease this process wrote. The time is when the write
// started, so the holder sees its own lease expire no later than anyone else.
func (k *Kubernetes) wrote(l *coordinationv1.Lease, start time.Time) {
	k.mu.Lock()
	defer k.mu.Unlock()

	k.observed[l.Name] = observation{uid: l.UID, spec: *l.Spec.DeepCopy(), at: start}
}

func (k *Kubernetes) forget(name string) {
	k.mu.Lock()
	defer k.mu.Unlock()

	delete(k.observed, name)
}

// get returns the Lease for key, or nil if there is none.
func (k *Kubernetes) get(ctx context.Context, key string) (*coordinationv1.Lease, error) {
	name := ObjectName(key)

	l, err := k.leases.Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		k.forget(name)
		return nil, nil
	}

	if err != nil {
		return nil, errors.Wrapf(err, "failed to get lease %s", key)
	}

	if got := l.Annotations[annotationKey]; got != key {
		return nil, fmt.Errorf("lease object %s belongs to key %q, not %q", name, got, key)
	}

	return l, nil
}

func (k *Kubernetes) Acquire(ctx context.Context, key, owner string, ttl time.Duration) (State, error) {
	for range maxConflictRetries {
		start := k.clock.Now()

		cur, err := k.get(ctx, key)
		if err != nil {
			return State{}, err
		}

		if cur == nil {
			created, err := k.leases.Create(ctx, k.newLease(key, owner, ttl, start), metav1.CreateOptions{})
			if apierrors.IsAlreadyExists(err) {
				continue
			}

			if err != nil {
				return State{}, errors.Wrapf(err, "failed to create lease %s", key)
			}

			k.wrote(created, start)

			return State{Acquired: true, Holder: owner, ExpiresAt: start.Add(ttl)}, nil
		}

		expiresAt := k.observe(cur)
		holder := holderOf(cur)
		_, releaseRequested := cur.Annotations[annotationReleaseRequested]

		if holder != "" && holder != owner && start.Before(expiresAt) {
			return State{Holder: holder, ExpiresAt: expiresAt, ReleaseRequested: releaseRequested}, nil
		}

		next := extended(cur, ttl, start)
		setGroupLabel(next, key)

		if holder != owner {
			next.Spec.HolderIdentity = ptr.To(owner)
			next.Spec.AcquireTime = ptr.To(metav1.NewMicroTime(start))
			next.Spec.LeaseTransitions = ptr.To(ptr.Deref(cur.Spec.LeaseTransitions, 0) + 1)
			delete(next.Annotations, annotationReleaseRequested)

			releaseRequested = false
		}

		updated, err := k.leases.Update(ctx, next, metav1.UpdateOptions{})
		if apierrors.IsConflict(err) || apierrors.IsNotFound(err) {
			continue
		}

		if err != nil {
			return State{}, errors.Wrapf(err, "failed to update lease %s", key)
		}

		k.wrote(updated, start)

		return State{Acquired: true, Holder: owner, ExpiresAt: start.Add(ttl), ReleaseRequested: releaseRequested}, nil
	}

	// Others kept writing the Lease; report it as held by whoever wrote last.
	return State{}, nil
}

func (k *Kubernetes) Renew(ctx context.Context, key, owner string, ttl time.Duration) (RenewResult, error) {
	for range maxConflictRetries {
		start := k.clock.Now()

		cur, err := k.get(ctx, key)
		if err != nil || cur == nil {
			return RenewResult{}, err
		}

		expiresAt := k.observe(cur)
		if holderOf(cur) != owner || !start.Before(expiresAt) {
			return RenewResult{}, nil
		}

		updated, err := k.leases.Update(ctx, extended(cur, ttl, start), metav1.UpdateOptions{})
		if apierrors.IsNotFound(err) {
			return RenewResult{}, nil
		}

		// Usually a release request written since the Get; read again.
		if apierrors.IsConflict(err) {
			continue
		}

		if err != nil {
			return RenewResult{}, errors.Wrapf(err, "failed to renew lease %s", key)
		}

		k.wrote(updated, start)

		_, releaseRequested := updated.Annotations[annotationReleaseRequested]

		return RenewResult{Renewed: true, ReleaseRequested: releaseRequested}, nil
	}

	return RenewResult{}, fmt.Errorf("failed to renew lease %s: too many conflicting writes", key)
}

func (k *Kubernetes) Release(ctx context.Context, key, owner string) (bool, error) {
	for range maxConflictRetries {
		cur, err := k.get(ctx, key)
		if err != nil || cur == nil {
			return false, err
		}

		if holderOf(cur) != owner {
			return false, nil
		}

		deleted, err := k.deleteIfUnchanged(ctx, cur)
		if err != nil {
			return false, errors.Wrapf(err, "failed to release lease %s", key)
		}

		if deleted {
			return true, nil
		}
	}

	return false, fmt.Errorf("failed to release lease %s: too many conflicting writes", key)
}

func (k *Kubernetes) RequestRelease(ctx context.Context, key string) (bool, error) {
	for range maxConflictRetries {
		cur, err := k.get(ctx, key)
		if err != nil || cur == nil {
			return false, err
		}

		now := k.clock.Now()
		if holderOf(cur) == "" || !now.Before(k.observe(cur)) {
			return false, nil
		}

		if _, ok := cur.Annotations[annotationReleaseRequested]; ok {
			return true, nil
		}

		next := cur.DeepCopy()
		if next.Annotations == nil {
			next.Annotations = map[string]string{}
		}

		next.Annotations[annotationReleaseRequested] = now.UTC().Format(time.RFC3339)

		_, err = k.leases.Update(ctx, next, metav1.UpdateOptions{})
		if apierrors.IsConflict(err) {
			continue
		}

		if apierrors.IsNotFound(err) {
			return false, nil
		}

		if err != nil {
			return false, errors.Wrapf(err, "failed to request release of lease %s", key)
		}

		return true, nil
	}

	return false, fmt.Errorf("failed to request release of lease %s: too many conflicting writes", key)
}

func (k *Kubernetes) ListHeld(ctx context.Context, group string) ([]Held, error) {
	// No ResourceVersion: a quorum read, so a lease created before the call is
	// listed.
	list, err := k.leases.List(ctx, metav1.ListOptions{
		LabelSelector: labelLease + "=true," + labelGroup + "=" + shortHash(group),
	})
	if err != nil {
		return nil, errors.Wrapf(err, "failed to list leases of %s", group)
	}

	now := k.clock.Now()

	var out []Held

	for i := range list.Items {
		l := &list.Items[i]

		key := l.Annotations[annotationKey]
		if !strings.HasPrefix(l.Name, objectNamePrefix) || Group(key) != group || holderOf(l) == "" {
			continue
		}

		if expiresAt := k.observe(l); now.Before(expiresAt) {
			out = append(out, Held{Key: key, Holder: holderOf(l), ExpiresAt: expiresAt})
		}
	}

	return out, nil
}

// CleanupExpired deletes Lease objects left by holders that stopped without
// releasing, once they have been expired for olderThan, and returns how many
// it deleted.
//
// Expiry is judged by local observation, so the first call on a Kubernetes
// value only records what it sees; call it periodically on the same value.
func (k *Kubernetes) CleanupExpired(ctx context.Context, olderThan time.Duration) (int, error) {
	// Served from the apiserver cache. A stale list only delays cleanup: the
	// delete is conditional on the UID and resourceVersion seen here.
	list, err := k.leases.List(ctx, metav1.ListOptions{LabelSelector: labelLease + "=true", ResourceVersion: "0"})
	if err != nil {
		return 0, errors.Wrap(err, "failed to list leases")
	}

	seen := make(map[string]bool, len(list.Items))
	deleted := 0

	var errs []string

	for i := range list.Items {
		l := &list.Items[i]
		if !strings.HasPrefix(l.Name, objectNamePrefix) {
			continue
		}

		seen[l.Name] = true

		if k.clock.Now().Before(k.observe(l).Add(olderThan)) {
			continue
		}

		ok, err := k.deleteIfUnchanged(ctx, l)
		if err != nil {
			errs = append(errs, err.Error())
			continue
		}

		if ok {
			deleted++
		}
	}

	k.mu.Lock()
	for name := range k.observed {
		if !seen[name] {
			delete(k.observed, name)
		}
	}
	k.mu.Unlock()

	if len(errs) > 0 {
		return deleted, fmt.Errorf("failed to delete %d expired leases: %s", len(errs), strings.Join(errs, "; "))
	}

	return deleted, nil
}

// deleteIfUnchanged deletes l unless someone wrote it since it was read. It
// returns false without error when the Lease changed or is already gone.
func (k *Kubernetes) deleteIfUnchanged(ctx context.Context, l *coordinationv1.Lease) (bool, error) {
	err := k.leases.Delete(ctx, l.Name, metav1.DeleteOptions{
		Preconditions: &metav1.Preconditions{UID: &l.UID, ResourceVersion: &l.ResourceVersion},
	})

	switch {
	case err == nil:
		k.forget(l.Name)
		return true, nil
	case apierrors.IsNotFound(err):
		k.forget(l.Name)
		return false, nil
	case apierrors.IsConflict(err):
		return false, nil
	default:
		return false, err
	}
}

func (k *Kubernetes) newLease(key, owner string, ttl time.Duration, now time.Time) *coordinationv1.Lease {
	l := &coordinationv1.Lease{
		ObjectMeta: metav1.ObjectMeta{
			Name:        ObjectName(key),
			Labels:      map[string]string{labelLease: "true"},
			Annotations: map[string]string{annotationKey: key},
		},
		Spec: coordinationv1.LeaseSpec{
			HolderIdentity:       ptr.To(owner),
			LeaseDurationSeconds: ptr.To(durationSeconds(ttl)),
			AcquireTime:          ptr.To(metav1.NewMicroTime(now)),
			RenewTime:            ptr.To(metav1.NewMicroTime(now)),
			LeaseTransitions:     ptr.To[int32](0),
		},
	}
	setGroupLabel(l, key)

	return l
}
