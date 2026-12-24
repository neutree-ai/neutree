package proxies

import (
	"errors"
	"fmt"
	"strings"

	"k8s.io/apimachinery/pkg/util/sets"

	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/internal/accelerator"
	clusterversion "github.com/neutree-ai/neutree/internal/cluster/version"
	publicaccelerator "github.com/neutree-ai/neutree/pkg/accelerator"
)

func validateNewDeviceCordons(manager accelerator.CapabilityManager, current *v1.Cluster, spec *v1.ClusterSpec) error {
	if spec == nil || len(spec.Nodes) == 0 || current == nil || current.Spec == nil || current.Status == nil || current.Status.ResourceInfo == nil {
		return nil
	}

	previous := make(map[string]sets.Set[string])

	for _, policy := range current.Spec.Nodes {
		previous[policy.Name] = sets.New(policy.CordonDevices...)
	}

	target := &v1.Cluster{Spec: spec, Status: current.Status}

	for _, policy := range spec.Nodes {
		if previous[policy.Name].HasAll(policy.CordonDevices...) {
			continue
		}

		node := current.Status.ResourceInfo.NodeResources[policy.Name]
		if node == nil || node.Allocatable == nil || len(node.Allocatable.AcceleratorGroups) != 1 {
			continue
		}

		for resource := range node.Allocatable.AcceleratorGroups {
			if manager == nil || !manager.SupportsFeature(string(resource), publicaccelerator.FeatureDeviceCordon, target) {
				return fmt.Errorf("device scheduling is not supported for %s on node %s", resource, policy.Name)
			}
		}
	}

	return nil
}

func validateClusterCordons(current *v1.Cluster, spec *v1.ClusterSpec) error {
	if spec == nil || len(spec.Nodes) == 0 {
		return nil
	}

	if spec.Type != v1.KubernetesClusterType {
		return errors.New("scheduling policies require a Kubernetes cluster")
	}

	version := spec.Version
	if current != nil {
		version = ""
		if current.Status != nil {
			version = current.Status.Version
		}
	}

	if !clusterversion.SchedulingPolicy.SupportsVersion(version) {
		return errors.New("scheduling policies require a cluster version greater than v1.3.0")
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
