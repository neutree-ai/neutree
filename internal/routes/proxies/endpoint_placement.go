package proxies

import (
	"fmt"
	"maps"
	"reflect"
	"slices"

	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apimachinery/pkg/util/validation"

	v1 "github.com/neutree-ai/neutree/api/v1"
	internalaccelerator "github.com/neutree-ai/neutree/internal/accelerator"
	"github.com/neutree-ai/neutree/pkg/accelerator"
)

func validatePlacementSelectors(placement *v1.Placement) error {
	for key, value := range placement.NodeSelector {
		if len(validation.IsQualifiedName(key)) > 0 || len(validation.IsValidLabelValue(value)) > 0 {
			return fmt.Errorf("spec.placement.node_selector contains invalid label %q=%q", key, value)
		}
	}

	nodes, ids := sets.New[string](), sets.New[string]()

	for index, group := range placement.DeviceSelector {
		field := fmt.Sprintf("spec.placement.device_selector[%d]", index)
		if nodes.Has(group.Node) {
			return fmt.Errorf("%s.node duplicates node %q", field, group.Node)
		}

		nodes.Insert(group.Node)

		if len(group.IDs) == 0 {
			return fmt.Errorf("%s.ids must contain at least one device ID", field)
		}

		for position, deviceID := range group.IDs {
			if ids.Has(deviceID) {
				return fmt.Errorf("%s.ids[%d] duplicates device %q", field, position, deviceID)
			}

			ids.Insert(deviceID)
		}
	}

	return nil
}

func isPlacementPreservingPauseOrResume(current, requested *v1.EndpointSpec) bool {
	if current == nil || (endpointReplicaCount(current) != 0 && endpointReplicaCount(requested) != 0) {
		return false
	}

	if !reflect.DeepEqual(current.Placement.Sorted(), requested.Placement.Sorted()) {
		return false
	}

	if len(requested.Placement.DeviceSelector) == 0 {
		return true
	}

	return current.Resources != nil && requested.Resources != nil &&
		current.Resources.GetGPUCount() == requested.Resources.GetGPUCount() &&
		maps.Equal(current.Resources.Accelerator, requested.Resources.Accelerator)
}

func validateEndpointPlacement(store endpointTargetReader, input *endpointValidationInput, manager internalaccelerator.CapabilityManager) *validationError {
	spec := input.New.Spec
	// Pausing or resuming an existing placement must not depend on current inventory.
	if input.Current != nil && isPlacementPreservingPauseOrResume(input.Current.Spec, spec) {
		return nil
	}

	if err := validatePlacementSelectors(spec.Placement); err != nil {
		return invalidEndpointPayloadError(err)
	}

	cluster, lookupErr := resolveEndpointCluster(store, input.New)
	if lookupErr != nil {
		return lookupErr
	}

	if len(spec.Placement.DeviceSelector) > 0 {
		if err := validateDeviceSelection(manager, cluster, spec); err != nil {
			return err
		}
	}

	return validatePlacementCandidates(cluster, spec)
}

func validatePlacementCandidates(cluster *v1.Cluster, spec *v1.EndpointSpec) *validationError {
	if cluster.Spec == nil || cluster.Spec.Type != v1.KubernetesClusterType {
		return invalidEndpointPayloadError(fmt.Errorf("spec.placement requires a Kubernetes cluster"))
	}

	inventory := clusterResourceInfo(cluster)
	if inventory == nil || inventory.NodeResources == nil {
		return invalidEndpointPayloadError(fmt.Errorf("cluster node inventory has not been reported"))
	}

	selector := labels.ValidatedSetSelector(spec.Placement.NodeSelector)

	if len(spec.Placement.DeviceSelector) > 0 {
		maxSelectedPerNode := 0

		for _, group := range spec.Placement.DeviceSelector {
			node := inventory.NodeResources[group.Node]
			if selector.Matches(labels.Set(node.Labels)) {
				maxSelectedPerNode = max(maxSelectedPerNode, len(group.IDs))
			}
		}

		if maxSelectedPerNode == 0 {
			return invalidEndpointPayloadError(fmt.Errorf("spec.placement.device_selector: no selected device is on a node matching spec.placement.node_selector"))
		}

		if requested := spec.Resources.GetGPUCount(); float64(maxSelectedPerNode) < requested {
			return invalidEndpointPayloadError(fmt.Errorf("spec.placement.device_selector: one replica requires %v selected devices on a single matching node", requested))
		}

		return nil
	}

	for _, node := range inventory.NodeResources {
		if selector.Matches(labels.Set(node.Labels)) {
			return nil
		}
	}

	return invalidEndpointPayloadError(fmt.Errorf("spec.placement.node_selector does not match any cluster node"))
}

func validateDeviceSelection(manager internalaccelerator.CapabilityManager, cluster *v1.Cluster, spec *v1.EndpointSpec) *validationError {
	if spec.Resources == nil || spec.Resources.GetAcceleratorType() == "" || spec.Resources.GetAcceleratorProduct() == "" {
		return invalidEndpointPayloadError(fmt.Errorf("spec.placement.device_selector requires an accelerator type and product"))
	}

	acceleratorType := spec.Resources.GetAcceleratorType()

	requirements, supported := manager.GetCapabilities()[acceleratorType][accelerator.CapabilityDevicePlacement]
	if !supported {
		return invalidEndpointPayloadError(fmt.Errorf("spec.placement.device_selector: %s does not support device selection", acceleratorType))
	}

	if cluster.Spec == nil || !requirements.Supports(cluster) {
		return invalidEndpointPayloadError(fmt.Errorf(
			"spec.placement.device_selector: %s requires a supported cluster type, version >= %s and virtualization",
			acceleratorType, requirements.MinClusterVersion,
		))
	}

	if err := validateDeviceReferences(cluster.Status.ResourceInfo, spec.Placement.DeviceSelector, spec.Resources.GetAcceleratorProduct()); err != nil {
		return invalidEndpointPayloadError(fmt.Errorf("spec.placement.device_selector: %w", err))
	}

	return nil
}

func validateDeviceReferences(inventory *v1.ClusterResources, devices []v1.DeviceSelector, requestedProduct string) error {
	if inventory == nil || inventory.NodeResources == nil {
		return fmt.Errorf("cluster device inventory has not been reported")
	}

	for _, group := range devices {
		node := inventory.NodeResources[group.Node]
		if node == nil || node.Devices == nil {
			return fmt.Errorf("device inventory has not been reported for node %q", group.Node)
		}

		for _, deviceID := range group.IDs {
			if !slices.ContainsFunc(node.Devices, func(device *v1.DeviceResource) bool {
				return device.UUID == deviceID && device.Product == requestedProduct
			}) {
				return fmt.Errorf("no %s device with ID %q on node %q", requestedProduct, deviceID, group.Node)
			}
		}
	}

	return nil
}
