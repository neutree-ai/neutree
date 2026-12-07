package options

import (
	"k8s.io/client-go/rest"

	"github.com/neutree-ai/neutree/internal/lease"
)

// newLeaseClient follows neutree-core: Kubernetes Leases when running in a pod,
// in-process leases otherwise. In a pod an unknown namespace or a broken
// in-cluster config fails startup, as it does for core's leader election.
func newLeaseClient(inClusterConfig func() (*rest.Config, error)) (*lease.Client, error) {
	backend, err := lease.NewBackend(inClusterConfig, lease.ResolveNamespace(""))
	if err != nil {
		return nil, err
	}

	return lease.NewClient(backend), nil
}
