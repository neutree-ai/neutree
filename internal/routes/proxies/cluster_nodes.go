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

func validateClusterNodePolicies(acceleratorManager accelerator.CapabilityManager, currentCluster *v1.Cluster, requestedSpec *v1.ClusterSpec) error {
	if requestedSpec == nil || len(requestedSpec.Nodes) == 0 {
		return nil
	}

	if requestedSpec.Type != v1.KubernetesClusterType {
		return errors.New("scheduling policies are only supported on Kubernetes clusters")
	}

	var reservedLabelKeys sets.Set[string]
	var hasDeviceCordons bool

	nodeNames := sets.New[string]()
	for _, policy := range requestedSpec.Nodes {
		if strings.TrimSpace(policy.Name) == "" || nodeNames.Has(policy.Name) {
			return errors.New("each scheduling policy requires a unique node name")
		}

		nodeNames.Insert(policy.Name)

		if len(policy.Labels) > 0 {
			if reservedLabelKeys == nil {
				reservedLabelKeys = accelerator.ReservedNodeLabels(acceleratorManager)
			}

			if err := validateClusterNodeLabels(policy, reservedLabelKeys); err != nil {
				return err
			}
		}

		hasDeviceCordons = hasDeviceCordons || len(policy.CordonDevices) > 0
	}

	if hasDeviceCordons {
		return validateClusterCordons(acceleratorManager, currentCluster, requestedSpec)
	}

	return nil
}

func validateClusterNodeLabels(policy v1.ClusterNodeSpec, reservedLabelKeys sets.Set[string]) error {
	for key, value := range policy.Labels {
		if !strings.HasPrefix(key, v1.NodeLabelPrefix) || reservedLabelKeys.Has(key) || len(validation.IsQualifiedName(key)) > 0 {
			return fmt.Errorf("invalid or reserved node label %q on %s, use a custom %s key", key, policy.Name, v1.NodeLabelPrefix)
		}

		if len(validation.IsValidLabelValue(value)) > 0 {
			return fmt.Errorf("invalid value for node label %q on %s", key, policy.Name)
		}
	}

	return nil
}
