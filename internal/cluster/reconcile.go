package cluster

import (
	"context"
	"fmt"
	"sync"

	"github.com/pkg/errors"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/internal/accelerator"
	acceleratoroperator "github.com/neutree-ai/neutree/internal/accelerator/operator"
	clusterversion "github.com/neutree-ai/neutree/internal/cluster/version"
	"github.com/neutree-ai/neutree/internal/ray/dashboard"
	"github.com/neutree-ai/neutree/pkg/clustercache"
	"github.com/neutree-ai/neutree/pkg/command"
	"github.com/neutree-ai/neutree/pkg/storage"
)

const (
	ImagePullSecretName = "image-pull-secret" //nolint:gosec
)

var (
	ErrorRayNodeNotFound = errors.New("ray node not found")
)

type ClusterReconcile interface {
	Reconcile(ctx context.Context, cluster *v1.Cluster) error
	ReconcileDelete(ctx context.Context, cluster *v1.Cluster) error
}

type ReconcileContext struct {
	Ctx           context.Context
	Cluster       *v1.Cluster
	ImageRegistry *v1.ImageRegistry

	// ssh cluster specific fields
	sshClusterConfig    *v1.RaySSHProvisionClusterConfig
	sshRayClusterConfig *v1.RayClusterConfig
	sshConfigGenerator  *raySSHLocalConfigGenerator
	processMessages     []string
	lock                sync.Mutex

	rayService dashboard.DashboardService

	// kubernetes cluster specific fields
	ctrClient        client.Client
	clusterNamespace string

	// native kubernetes cluster specific fields
	kubernetesClusterConfig *v1.KubernetesClusterConfig
	acceleratorOperators    map[string]acceleratoroperator.AcceleratorOperator
	clusterNodes            *corev1.NodeList
	unavailableDeviceNodes  sets.Set[string]

	logger klog.Logger
}

// WithCacheProviders installs the optional distribution cache implementation.
func WithCacheProviders(providers *clustercache.Providers) func(*NativeKubernetesClusterReconciler) {
	return func(r *NativeKubernetesClusterReconciler) { r.cacheProviders = providers }
}

func NewReconcile(cluster *v1.Cluster, acceleratorManager accelerator.Manager,
	s storage.Storage, metricsRemoteWriteURL string, options ...func(*NativeKubernetesClusterReconciler)) (ClusterReconcile, error) {
	switch cluster.Spec.Type {
	case v1.SSHClusterType:
		legacy := &sshRayClusterReconciler{
			executor:           &command.OSExecutor{},
			acceleratorManager: acceleratorManager,
			storage:            s,
		}

		useStaticFlow, err := clusterversion.IsStaticNodeClusterFlowVersion(cluster.GetVersion())
		if err != nil {
			return nil, err
		}

		if useStaticFlow {
			return &staticRayReconciler{
				storage:            s,
				acceleratorManager: acceleratorManager,
				legacy:             legacy,
			}, nil
		}

		return legacy, nil
	case v1.KubernetesClusterType:
		r := NewNativeKubernetesClusterReconciler(s, acceleratorManager, metricsRemoteWriteURL)
		for _, option := range options {
			option(r)
		}

		return r, nil
	default:
		return nil, fmt.Errorf("unsupported cluster type: %s", cluster.Spec.Type)
	}
}
