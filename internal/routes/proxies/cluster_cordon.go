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

func validateClusterCordons(manager accelerator.CapabilityManager, current *v1.Cluster, spec *v1.ClusterSpec) error {
	if spec.Type != v1.KubernetesClusterType {
		return errors.New("scheduling policies are only supported on Kubernetes clusters")
	}

	previous := make(map[string]sets.Set[string])

	if current != nil {
		for _, policy := range current.Spec.Nodes {
			previous[policy.Name] = sets.New(policy.CordonDevices...)
		}
	}

	var added []string

	names := sets.New[string]()
	for _, policy := range spec.Nodes {
		if strings.TrimSpace(policy.Name) == "" || names.Has(policy.Name) {
			return errors.New("each scheduling policy requires a unique node name")
		}

		names.Insert(policy.Name)

		seen := sets.New[string]()
		for _, id := range policy.CordonDevices {
			if id == "" || strings.ContainsAny(id, ", \t\r\n") || seen.Has(id) {
				return fmt.Errorf("invalid or duplicate device ID %q on node %s", id, policy.Name)
			}

			seen.Insert(id)
		}

		if !previous[policy.Name].IsSuperset(seen) {
			added = append(added, policy.Name)
		}
	}

	// Restoring devices must remain possible even if a plugin is no longer available.
	if len(added) == 0 {
		return nil
	}

	target := &v1.Cluster{Spec: spec, Status: &v1.ClusterStatus{Version: spec.Version}}
	if current != nil {
		target.Status = current.Status
	}

	return validateDeviceCordonSupport(manager, target, added)
}

func validateDeviceCordonSupport(manager accelerator.CapabilityManager, target *v1.Cluster, added []string) error {
	supported := sets.New[string]()

	for name, capabilities := range manager.GetCapabilities() {
		if capabilities[publicaccelerator.FeatureDeviceCordon].Supports(target) {
			supported.Insert(name)
		}
	}

	if len(supported) == 0 {
		return errors.New("no accelerator supports device scheduling with the current cluster version and virtualization settings")
	}

	// Before discovery the controller resolves the plugin from the actual node.
	if target.Status.ResourceInfo == nil {
		return nil
	}

	for _, name := range added {
		node := target.Status.ResourceInfo.NodeResources[name]
		if node == nil || node.Allocatable == nil || len(node.Allocatable.AcceleratorGroups) != 1 {
			continue
		}

		for resource := range node.Allocatable.AcceleratorGroups {
			if !supported.Has(string(resource)) {
				return fmt.Errorf("device scheduling is not supported for %s on node %s", resource, name)
			}
		}
	}

	return nil
}

// Check the requested policies against the stored status. Removed devices and
// cordons cleared in this PATCH must not block virtualization teardown.
func validateRemainingDeviceCordons(status *v1.ClusterStatus, next *v1.ClusterSpec) error {
	if status == nil || status.ResourceInfo == nil {
		return nil
	}

	for _, policy := range next.Nodes {
		node := status.ResourceInfo.NodeResources[policy.Name]
		if node == nil || len(policy.CordonDevices) == 0 {
			continue
		}

		remaining := sets.New(policy.CordonDevices...)

		for _, device := range node.Devices {
			if device.Usable != nil && !*device.Usable && remaining.Has(device.UUID) {
				return fmt.Errorf("clear the cordon on device %s on node %s before disabling accelerator virtualization", device.UUID, policy.Name)
			}
		}
	}

	return nil
}
