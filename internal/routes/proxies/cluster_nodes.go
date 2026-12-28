package proxies

import (
	"errors"
	"fmt"
	"strings"

	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apimachinery/pkg/util/validation"

	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/internal/accelerator"
)

func validateClusterNodeConfigurations(acceleratorManager accelerator.CapabilityManager, currentCluster *v1.Cluster, requestedSpec *v1.ClusterSpec) error {
	if requestedSpec == nil || len(requestedSpec.Nodes) == 0 {
		return nil
	}

	if requestedSpec.Type != v1.KubernetesClusterType {
		return errors.New("node configurations are only supported on Kubernetes clusters")
	}

	var reservedLabelKeys sets.Set[string]
	var hasDeviceCordons bool

	nodeNames := sets.New[string]()
	for _, nodeSpec := range requestedSpec.Nodes {
		if strings.TrimSpace(nodeSpec.Name) == "" || nodeNames.Has(nodeSpec.Name) {
			return errors.New("each node configuration requires a unique node name")
		}

		nodeNames.Insert(nodeSpec.Name)

		if len(nodeSpec.Labels) > 0 && reservedLabelKeys == nil {
			reservedLabelKeys = acceleratorManager.GetReservedNodeLabelKeys()
		}

		if err := validateNodeLabels(nodeSpec.Name, nodeSpec.Labels, reservedLabelKeys); err != nil {
			return err
		}

		hasDeviceCordons = hasDeviceCordons || len(nodeSpec.CordonDevices) > 0
	}

	if hasDeviceCordons {
		return validateClusterCordons(acceleratorManager, currentCluster, requestedSpec)
	}

	return nil
}

func validateNodeLabels(nodeName string, labels map[string]string, reservedLabelKeys sets.Set[string]) error {
	for key, value := range labels {
		if !strings.HasPrefix(key, v1.ManagedNodeLabelPrefix) || reservedLabelKeys.Has(key) || len(validation.IsQualifiedName(key)) > 0 {
			return fmt.Errorf("invalid or reserved node label %q on %s, use a custom %s key", key, nodeName, v1.ManagedNodeLabelPrefix)
		}

		if len(validation.IsValidLabelValue(value)) > 0 {
			return fmt.Errorf("invalid value for node label %q on %s", key, nodeName)
		}
	}

	return nil
}
