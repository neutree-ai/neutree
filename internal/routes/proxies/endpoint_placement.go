package proxies

import (
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apimachinery/pkg/util/validation"

	v1 "github.com/neutree-ai/neutree/api/v1"
	internalaccelerator "github.com/neutree-ai/neutree/internal/accelerator"
	"github.com/neutree-ai/neutree/pkg/accelerator"
)

func clearEmptyPlacement(input *endpointValidationInput) error {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(input.RawPayload["spec"], &fields); err != nil {
		return err
	}

	// PostgREST stores an empty JSON object as a configured placement.
	input.Patch.Spec.Placement = nil
	fields["placement"] = json.RawMessage("null")

	spec, err := json.Marshal(fields)
	if err != nil {
		return err
	}

	input.RawPayload["spec"] = spec
	input.Body, err = json.Marshal(input.RawPayload)

	return err
}

func validatePlacementSelectors(placement *v1.Placement) error {
	for key, value := range placement.NodeSelector {
		if len(validation.IsQualifiedName(key)) > 0 || len(validation.IsValidLabelValue(value)) > 0 {
			return fmt.Errorf("spec.placement.node_selector contains invalid label %q=%q", key, value)
		}
	}

	nodes, ids := sets.New[string](), sets.New[string]()

	for index, group := range placement.DeviceSelector {
		field := fmt.Sprintf("spec.placement.device_selector[%d]", index)
		if len(validation.IsDNS1123Subdomain(group.Node)) > 0 || nodes.Has(group.Node) {
			return fmt.Errorf("%s.node must be a valid, unique node name", field)
		}

		nodes.Insert(group.Node)

		if len(group.IDs) == 0 {
			return fmt.Errorf("%s.ids must contain at least one device ID", field)
		}

		for position, id := range group.IDs {
			if id == "" || strings.ContainsAny(id, ", \t\r\n") || ids.Has(id) {
				return fmt.Errorf("%s.ids[%d] must be a single non-empty, unique device ID", field, position)
			}

			ids.Insert(id)
		}
	}

	return nil
}

func validateEndpointPlacement(store endpointTargetReader, input *endpointValidationInput, manager internalaccelerator.CapabilityManager) *validationError {
	spec := input.New.Spec
	if err := validatePlacementSelectors(spec.Placement); err != nil {
		return invalidEndpointPayloadError(err)
	}

	// A user must still be able to pause the endpoint when device discovery is unavailable.
	if input.Current != nil && input.Current.Spec != nil && endpointReplicaCount(spec) == 0 {
		previous, requested := *input.Current.Spec, *spec
		previous.Replicas = requested.Replicas
		previous.Placement = previous.Placement.Sorted()
		requested.Placement = requested.Placement.Sorted()

		if reflect.DeepEqual(previous, requested) {
			return nil
		}
	}

	cluster, lookupErr := resolveEndpointCluster(store, input.New)
	if lookupErr != nil {
		return lookupErr
	}

	if cluster.Spec == nil || cluster.Spec.Type != v1.KubernetesClusterType {
		return invalidEndpointPayloadError(fmt.Errorf("spec.placement requires a Kubernetes cluster"))
	}

	if len(spec.Placement.DeviceSelector) == 0 {
		return nil
	}

	if spec.Resources == nil || spec.Resources.Accelerator == nil {
		return invalidEndpointPayloadError(fmt.Errorf("spec.placement.device_selector requires an accelerator type and product"))
	}

	if endpointReplicaCount(spec) == 0 {
		if validationErr := validateAcceleratorResources(store, input.New); validationErr != nil {
			return validationErr
		}
	}

	if err := validateDeviceSelection(manager, cluster, spec); err != nil {
		return invalidEndpointPayloadError(fmt.Errorf("spec.placement.device_selector: %w", err))
	}

	return nil
}

func validateDeviceSelection(manager internalaccelerator.CapabilityManager, cluster *v1.Cluster, spec *v1.EndpointSpec) error {
	acceleratorType := spec.Resources.GetAcceleratorType()

	rule, supported := manager.GetCapabilities()[acceleratorType][accelerator.FeatureDevicePlacement]
	if !supported {
		return fmt.Errorf("%s does not support device selection", acceleratorType)
	}

	if !rule.Supports(cluster) {
		return fmt.Errorf("%s requires cluster version >= %s with virtualization", acceleratorType, rule.MinClusterVersion)
	}

	component := cluster.Status.ComponentStatus[v1.ComponentStatusAcceleratorVirtualizationKey]
	if component == nil || !component.Managed {
		return fmt.Errorf("device selection requires a managed HAMi component")
	}

	if err := validateDeviceReferences(cluster.Status.ResourceInfo, spec.Placement.DeviceSelector, spec.Resources.GetAcceleratorProduct()); err != nil {
		return err
	}

	registered, _ := manager.GetPlugin(acceleratorType)
	if validator, ok := registered.(accelerator.DevicePlacementValidator); ok {
		return validator.ValidateDevicePlacement(cluster, spec.Resources, spec.Placement.DeviceIDs())
	}

	return nil
}

func validateDeviceReferences(inventory *v1.ClusterResources, selectors []v1.DeviceSelector, requestedProduct string) error {
	if inventory == nil || inventory.NodeResources == nil {
		return fmt.Errorf("cluster device inventory has not been reported")
	}

	for _, group := range selectors {
		node := inventory.NodeResources[group.Node]
		if node == nil || node.Devices == nil {
			return fmt.Errorf("device inventory has not been reported for node %q", group.Node)
		}

		// Inventory collection guarantees unique IDs. Scheduling and capacity are decided per Pod.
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
