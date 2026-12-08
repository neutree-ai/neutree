// Package leasetest provides test helpers for code that uses Kubernetes Leases.
package leasetest

import (
	"fmt"
	"strconv"
	"sync"

	coordinationv1 "k8s.io/api/coordination/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

// NewCASClientset returns a fake clientset that, for Leases, bumps
// resourceVersion on every write, rejects updates with a stale one, and honours
// delete preconditions, as the API server does. The stock fake does none of it.
func NewCASClientset() *fake.Clientset {
	cs := fake.NewClientset()
	tracker := cs.Tracker()
	gvr := coordinationv1.SchemeGroupVersion.WithResource("leases")

	var (
		mu  sync.Mutex
		seq int
	)

	stored := func(ns, name string) (*coordinationv1.Lease, error) {
		obj, err := tracker.Get(gvr, ns, name)
		if err != nil {
			return nil, err
		}

		l, ok := obj.(*coordinationv1.Lease)
		if !ok {
			return nil, fmt.Errorf("unexpected object %T", obj)
		}

		return l, nil
	}

	cs.PrependReactor("*", "leases", func(action k8stesting.Action) (bool, runtime.Object, error) {
		mu.Lock()
		defer mu.Unlock()

		ns := action.GetNamespace()

		switch action.GetVerb() {
		case "create":
			a, _ := action.(k8stesting.CreateAction)

			l, ok := a.GetObject().(*coordinationv1.Lease)
			if !ok {
				return true, nil, fmt.Errorf("unexpected object %T", a.GetObject())
			}

			l = l.DeepCopy()
			seq++
			l.ResourceVersion = strconv.Itoa(seq)
			l.UID = types.UID("uid-" + strconv.Itoa(seq))

			return true, l, tracker.Create(gvr, l, ns)
		case "update":
			a, _ := action.(k8stesting.UpdateAction)

			l, ok := a.GetObject().(*coordinationv1.Lease)
			if !ok {
				return true, nil, fmt.Errorf("unexpected object %T", a.GetObject())
			}

			cur, err := stored(ns, l.Name)
			if err != nil {
				return true, nil, err
			}

			if l.ResourceVersion != cur.ResourceVersion {
				return true, nil, apierrors.NewConflict(gvr.GroupResource(), l.Name, fmt.Errorf("stale resourceVersion"))
			}

			l = l.DeepCopy()
			seq++
			l.ResourceVersion = strconv.Itoa(seq)

			return true, l, tracker.Update(gvr, l, ns)
		case "delete":
			a, _ := action.(k8stesting.DeleteAction)

			cur, err := stored(ns, a.GetName())
			if err != nil {
				return true, nil, err
			}

			if p := a.GetDeleteOptions().Preconditions; p != nil {
				if (p.ResourceVersion != nil && *p.ResourceVersion != cur.ResourceVersion) || (p.UID != nil && *p.UID != cur.UID) {
					return true, nil, apierrors.NewConflict(gvr.GroupResource(), a.GetName(), fmt.Errorf("precondition failed"))
				}
			}

			return true, nil, tracker.Delete(gvr, ns, a.GetName())
		default:
			return false, nil, nil
		}
	})

	return cs
}
