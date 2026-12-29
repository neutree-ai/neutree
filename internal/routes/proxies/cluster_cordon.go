package proxies

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/util/sets"

	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/internal/accelerator"
	publicaccelerator "github.com/neutree-ai/neutree/pkg/accelerator"
)

func validateClusterCordons(manager accelerator.CapabilityManager, currentCluster *v1.Cluster, newSpec *v1.ClusterSpec) error {
	if newSpec == nil || len(newSpec.Nodes) == 0 {
		return nil
	}

	if newSpec.Type != v1.KubernetesClusterType {
		return errors.New("scheduling policies are only supported on Kubernetes clusters")
	}

	currentCordons := make(map[string]sets.Set[string])

	if currentCluster != nil {
		for _, nodeSpec := range currentCluster.Spec.Nodes {
			currentCordons[nodeSpec.Name] = sets.New(nodeSpec.CordonDevices...)
		}
	}

	var nodesWithNewCordons []string

	nodeNames := sets.New[string]()

	for _, nodeSpec := range newSpec.Nodes {
		nodeName := nodeSpec.Name
		if strings.TrimSpace(nodeName) == "" || nodeNames.Has(nodeName) {
			return errors.New("each scheduling policy requires a unique node name")
		}

		nodeNames.Insert(nodeName)

		deviceIDs := sets.New[string]()
		for _, deviceID := range nodeSpec.CordonDevices {
			if deviceID == "" || strings.ContainsAny(deviceID, ", \t\r\n") || deviceIDs.Has(deviceID) {
				return fmt.Errorf("invalid or duplicate device ID %q on node %s", deviceID, nodeName)
			}

			deviceIDs.Insert(deviceID)
		}

		if !currentCordons[nodeName].IsSuperset(deviceIDs) {
			nodesWithNewCordons = append(nodesWithNewCordons, nodeName)
		}
	}

	// Only newly requested cordons need a capability check.
	if len(nodesWithNewCordons) == 0 {
		return nil
	}

	if currentCluster == nil || currentCluster.Status == nil || currentCluster.Status.ResourceInfo == nil {
		return errors.New("wait for node discovery before disabling device scheduling")
	}

	targetCluster := &v1.Cluster{Spec: newSpec, Status: currentCluster.Status}

	return validateDeviceCordonSupport(manager, targetCluster, nodesWithNewCordons)
}

func validateDeviceCordonSupport(manager accelerator.CapabilityManager, targetCluster *v1.Cluster, nodesWithNewCordons []string) error {
	capabilities := manager.GetCapabilities()

	for _, nodeName := range nodesWithNewCordons {
		nodeResource := targetCluster.Status.ResourceInfo.NodeResources[nodeName]
		if nodeResource == nil || nodeResource.Allocatable == nil || len(nodeResource.Allocatable.AcceleratorGroups) != 1 {
			return fmt.Errorf("cannot identify a single accelerator type on node %s", nodeName)
		}

		for acceleratorType := range nodeResource.Allocatable.AcceleratorGroups {
			if !capabilities[string(acceleratorType)][publicaccelerator.CapabilityDeviceCordon].Supports(targetCluster) {
				return fmt.Errorf("device scheduling is not supported for %s on node %s with the current cluster version and virtualization settings", acceleratorType, nodeName)
			}
		}

		// A reported state confirms the parser can read cordons, not that workloads can run on this node.
		if !slices.ContainsFunc(nodeResource.Devices, func(device *v1.DeviceResource) bool { return device.Unschedulable != nil }) {
			return fmt.Errorf("device scheduling is unavailable on node %s", nodeName)
		}
	}

	return nil
}

func validateRemainingDeviceCordons(currentCluster *v1.Cluster) error {
	if currentCluster.Status == nil || currentCluster.Status.ResourceInfo == nil {
		return nil
	}

	// Restoring device scheduling requires virtualization to stay enabled.
	// Check the saved configuration so users must lift restrictions in a separate update.
	configuredCordons := make(map[string][]string, len(currentCluster.Spec.Nodes))
	for _, nodeSpec := range currentCluster.Spec.Nodes {
		configuredCordons[nodeSpec.Name] = nodeSpec.CordonDevices
	}

	// Removed devices no longer receive workloads, so their restrictions can be ignored.
	for nodeName, nodeResource := range currentCluster.Status.ResourceInfo.NodeResources {
		for _, device := range nodeResource.Devices {
			if slices.Contains(configuredCordons[nodeName], device.UUID) {
				return fmt.Errorf("clear the cordon on device %s on node %s before disabling accelerator virtualization", device.UUID, nodeName)
			}

			if device.Unschedulable != nil && *device.Unschedulable {
				return fmt.Errorf("wait for device %s on node %s to resume scheduling before disabling accelerator virtualization", device.UUID, nodeName)
			}
		}
	}

	return nil
}
