package v1

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"sort"
	"strconv"
	"strings"

	"k8s.io/apimachinery/pkg/util/validation"
)

func (placement *Placement) UnmarshalJSON(raw []byte) error {
	type fields Placement

	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()

	return decoder.Decode((*fields)(placement))
}

func (spec *EndpointSpec) NormalizePlacement() error {
	placement := spec.Placement
	if placement == nil || len(placement.NodeSelector)+len(placement.DeviceSelector) == 0 {
		spec.Placement = nil
		return nil
	}

	for key, value := range placement.NodeSelector {
		if len(validation.IsQualifiedName(key)) > 0 || len(validation.IsValidLabelValue(value)) > 0 {
			return fmt.Errorf("spec.placement.node_selector contains invalid label %q=%q", key, value)
		}
	}

	nodes := make(map[string]bool)
	ids := make(map[string]string)

	for index, group := range placement.DeviceSelector {
		field := fmt.Sprintf("spec.placement.device_selector[%d]", index)
		if len(validation.IsDNS1123Subdomain(group.Node)) > 0 || nodes[group.Node] {
			return fmt.Errorf("%s.node must be a valid, unique node name", field)
		}

		nodes[group.Node] = true

		if len(group.IDs) == 0 {
			return fmt.Errorf("%s.ids must contain at least one device ID", field)
		}

		for position, id := range group.IDs {
			if id == "" || strings.ContainsAny(id, ", \t\r\n") {
				return fmt.Errorf("%s.ids[%d] must be a single non-empty device ID", field, position)
			}

			if previous, exists := ids[id]; exists {
				return fmt.Errorf("%s.ids[%d] duplicates device %q on %q", field, position, id, previous)
			}

			ids[id] = group.Node
		}
	}

	for _, group := range placement.DeviceSelector {
		slices.Sort(group.IDs)
	}

	slices.SortFunc(placement.DeviceSelector, func(left, right DeviceSelector) int {
		return strings.Compare(left.Node, right.Node)
	})

	return nil
}

func (spec *EndpointSpec) ValidatePlacement(cluster *Cluster) error {
	if cluster == nil || cluster.Spec == nil || cluster.Spec.Type != KubernetesClusterType {
		return fmt.Errorf("spec.placement requires a Kubernetes cluster")
	}

	if len(spec.Placement.DeviceSelector) == 0 {
		return nil
	}

	if !cluster.Spec.AcceleratorVirtualizationEnabled() || cluster.Status == nil {
		return fmt.Errorf("device selection requires accelerator virtualization")
	}

	component := cluster.Status.ComponentStatus[ComponentStatusAcceleratorVirtualizationKey]
	if component == nil || component.Phase != ComponentPhaseReady || !component.Managed {
		return fmt.Errorf("device selection requires a ready, managed HAMi component")
	}

	return spec.ValidateDevicePool(cluster, spec.Placement.DeviceSelector, true)
}

func (cluster *Cluster) NodePolicy(name string) ClusterNodeSpec {
	if cluster.Spec != nil {
		for _, policy := range cluster.Spec.Nodes {
			if policy.Name == name {
				return policy
			}
		}
	}

	return ClusterNodeSpec{}
}

func (spec *EndpointSpec) ValidateDevicePool(cluster *Cluster, groups []DeviceSelector, checkScheduling bool) error {
	resources := spec.Resources
	if resources == nil || resources.GetAcceleratorType() == "" || resources.GetAcceleratorProduct() == "" {
		return fmt.Errorf("spec.placement.device_selector requires an accelerator type and product")
	}

	count := resources.GetGPUCount()
	if count < 1 || count > math.MaxInt32 || math.Trunc(count) != count {
		return fmt.Errorf("spec.placement.device_selector requires a positive integer card count")
	}

	if cluster.Status == nil || cluster.Status.ResourceInfo == nil || cluster.Status.ResourceInfo.NodeResources == nil {
		return fmt.Errorf("cluster device inventory has not been reported")
	}

	inventory := cluster.Status.ResourceInfo

	target := 1
	if spec.Replicas.Num != nil {
		target = max(1, *spec.Replicas.Num)
	}

	remaining := target

	for _, group := range groups {
		node := inventory.NodeResources[group.Node]
		if node == nil || node.Devices == nil {
			return fmt.Errorf("device inventory has not been reported for node %q", group.Node)
		}

		slots := make([]int, 0, len(group.IDs))
		policy := cluster.NodePolicy(group.Node)
		disabled := policy.Disable || (node.Unschedulable != nil && *node.Unschedulable)

		for _, id := range group.IDs {
			shares, err := resources.deviceShares(node, id, target, checkScheduling)
			if err != nil {
				return fmt.Errorf("node %q: %w", group.Node, err)
			}

			if checkScheduling && (disabled || slices.Contains(policy.CordonDevices, id)) {
				continue
			}

			slots = append(slots, shares)
		}

		remaining -= sort.Search(remaining, func(index int) bool {
			replicas := index + 1
			total := 0

			for _, shares := range slots {
				total += min(shares, replicas)
			}

			return total/int(count) < replicas
		})
	}

	if remaining > 0 {
		return fmt.Errorf("device pool cannot fit %d replicas with %d distinct cards per replica on a single node per replica", target, int(count))
	}

	return nil
}

func (resources *ResourceSpec) deviceShares(node *NodeResourceStatus, id string, target int, checkScheduling bool) (int, error) {
	var selected *DeviceResource

	for _, device := range node.Devices {
		if device == nil || device.UUID != id {
			continue
		}

		if selected != nil {
			return 0, fmt.Errorf("ambiguous device %q", id)
		}

		selected = device
	}

	if selected == nil || selected.Product != resources.GetAcceleratorProduct() {
		return 0, fmt.Errorf("no %s device with ID %q", resources.GetAcceleratorProduct(), id)
	}

	if checkScheduling && selected.Usable != nil && !*selected.Usable {
		return 0, nil
	}

	if !resources.HasAcceleratorVirtualization() {
		return 1, nil
	}

	requested, err := strconv.ParseInt(resources.GetAcceleratorVirtualizationMemoryMiB(), 10, 64)
	if err != nil || requested <= 0 || resources.GetAcceleratorVirtualizationMemoryPercent() != "" {
		return 0, fmt.Errorf("virtual devices require a positive memory request in MiB")
	}

	if selected.Allocatable == nil || selected.Allocatable.MemoryMiB <= 0 {
		return 0, fmt.Errorf("device %q has no reported memory capacity", id)
	}

	target = min(target, int(selected.Allocatable.MemoryMiB/requested))

	if value := resources.GetAcceleratorVirtualizationCorePercent(); value != "" {
		percent, err := strconv.Atoi(value)
		if err != nil || percent < 1 || percent > 100 {
			return 0, fmt.Errorf("invalid accelerator percentage %q", value)
		}

		target = min(target, int(selected.Allocatable.CoreUnits)/percent)
	}

	return target, nil
}
