package proxies

import (
	"errors"
	"fmt"
	"strings"

	"k8s.io/apimachinery/pkg/util/sets"

	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/internal/accelerator"
	publicaccelerator "github.com/neutree-ai/neutree/pkg/accelerator"
)

func validateNewDeviceCordons(manager accelerator.CapabilityManager, current *v1.Cluster, spec *v1.ClusterSpec) error {
	if spec == nil || len(spec.Nodes) == 0 {
		return nil
	}

	previous := make(map[string]sets.Set[string])
	target := &v1.Cluster{Spec: spec, Status: &v1.ClusterStatus{Version: spec.Version}}

	if current != nil {
		target.Status = current.Status

		if current.Spec != nil {
			for _, policy := range current.Spec.Nodes {
				previous[policy.Name] = sets.New(policy.CordonDevices...)
			}
		}
	}

	for _, policy := range spec.Nodes {
		if previous[policy.Name].HasAll(policy.CordonDevices...) {
			continue
		}

		if err := validateDeviceCordonSupport(manager, target, policy.Name); err != nil {
			return err
		}
	}

	return nil
}

func validateDeviceCordonSupport(manager accelerator.CapabilityManager, target *v1.Cluster, nodeName string) error {
	if manager == nil {
		return errors.New("accelerator capabilities are unavailable")
	}

	var node *v1.NodeResourceStatus
	if target.Status != nil && target.Status.ResourceInfo != nil {
		node = target.Status.ResourceInfo.NodeResources[nodeName]
	}

	if node != nil && node.Allocatable != nil && len(node.Allocatable.AcceleratorGroups) == 1 {
		for resource := range node.Allocatable.AcceleratorGroups {
			if !manager.SupportsFeature(string(resource), publicaccelerator.FeatureDeviceCordon, target) {
				return fmt.Errorf("device scheduling is not supported for %s on node %s", resource, nodeName)
			}
		}

		return nil
	}

	for _, capabilities := range manager.GetCapabilities() {
		if capabilities[publicaccelerator.FeatureDeviceCordon].Supports(target) {
			return nil
		}
	}

	return fmt.Errorf("no accelerator supports device scheduling on node %s for this cluster configuration", nodeName)
}

func validateClusterCordons(spec *v1.ClusterSpec) error {
	if spec == nil || len(spec.Nodes) == 0 {
		return nil
	}

	if spec.Type != v1.KubernetesClusterType {
		return errors.New("scheduling policies require a Kubernetes cluster")
	}

	names := make(map[string]bool)
	for _, node := range spec.Nodes {
		if strings.TrimSpace(node.Name) == "" || names[node.Name] {
			return errors.New("each scheduling policy requires a unique node name")
		}

		names[node.Name] = true

		if len(node.CordonDevices) > 0 && !spec.AcceleratorVirtualizationEnabled() {
			return errors.New("clear device cordons before disabling accelerator virtualization")
		}

		seen := make(map[string]bool)
		for _, id := range node.CordonDevices {
			if id == "" || strings.ContainsAny(id, ", \t\r\n") || seen[id] {
				return fmt.Errorf("invalid or duplicate device ID %q on node %s", id, node.Name)
			}

			seen[id] = true
		}
	}

	return nil
}
