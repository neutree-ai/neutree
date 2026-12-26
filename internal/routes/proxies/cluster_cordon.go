package proxies

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apimachinery/pkg/util/validation"

	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/internal/accelerator"
	publicaccelerator "github.com/neutree-ai/neutree/pkg/accelerator"
)

func validateClusterCordons(manager accelerator.CapabilityManager, current *v1.Cluster, spec *v1.ClusterSpec) error {
	if spec == nil || len(spec.Nodes) == 0 {
		return nil
	}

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
	var reserved sets.Set[string]

	names := sets.New[string]()
	for _, policy := range spec.Nodes {
		if strings.TrimSpace(policy.Name) == "" || names.Has(policy.Name) {
			return errors.New("each scheduling policy requires a unique node name")
		}

		names.Insert(policy.Name)

		if len(policy.Labels) > 0 && reserved == nil {
			reserved = accelerator.ReservedNodeLabels(manager)
		}

		for key, value := range policy.Labels {
			if !strings.HasPrefix(key, v1.NodeLabelPrefix) || reserved.Has(key) || len(validation.IsQualifiedName(key)) > 0 {
				return fmt.Errorf("invalid or reserved node label %q on %s, use a custom %s key", key, policy.Name, v1.NodeLabelPrefix)
			}

			if len(validation.IsValidLabelValue(value)) > 0 {
				return fmt.Errorf("invalid value for node label %q on %s", key, policy.Name)
			}
		}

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

	// Only newly requested cordons need a capability check.
	if len(added) == 0 {
		return nil
	}

	if current == nil || current.Status == nil || current.Status.ResourceInfo == nil {
		return errors.New("wait for node discovery before disabling device scheduling")
	}

	target := &v1.Cluster{Spec: spec, Status: current.Status}

	return validateDeviceCordonSupport(manager, target, added)
}

func validateDeviceCordonSupport(manager accelerator.CapabilityManager, target *v1.Cluster, added []string) error {
	capabilities := manager.GetCapabilities()

	for _, name := range added {
		node := target.Status.ResourceInfo.NodeResources[name]
		if node == nil || node.Allocatable == nil || len(node.Allocatable.AcceleratorGroups) != 1 {
			return fmt.Errorf("cannot identify a single accelerator type on node %s", name)
		}

		for resource := range node.Allocatable.AcceleratorGroups {
			if !capabilities[string(resource)][publicaccelerator.FeatureDeviceCordon].Supports(target) {
				return fmt.Errorf("device scheduling is not supported for %s on node %s with the current cluster version and virtualization settings", resource, name)
			}
		}

		// Only matched nodes report a scheduling state, including when all devices are disabled.
		if !slices.ContainsFunc(node.Devices, func(device *v1.DeviceResource) bool { return device.Unschedulable != nil }) {
			return fmt.Errorf("device scheduling is unavailable on node %s", name)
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
			if device.Unschedulable != nil && *device.Unschedulable && remaining.Has(device.UUID) {
				return fmt.Errorf("clear the cordon on device %s on node %s before disabling accelerator virtualization", device.UUID, policy.Name)
			}
		}
	}

	return nil
}
