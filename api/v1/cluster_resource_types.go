package v1

import (
	"fmt"
)

// ============================================================================
// Cluster Resource Information Types
// These types are used for cluster-level resource tracking and reporting.
// They follow Kubernetes Node Status pattern for organizing resources by dimensions.
// ============================================================================

// ClusterResources represents the complete resource information of a cluster,
// organized by dimensions (Allocatable and Available).
// This follows Kubernetes Node Status pattern for consistency and clarity.
//
// Example usage:
//
//	cluster.Status.ClusterResources = &ClusterResources{
//	    Allocatable: &ResourceInfo{
//	        CPU:    96.00,
//	        Memory: 512.00,
//	        AcceleratorGroups: map[AcceleratorType]*AcceleratorGroup{
//	            "nvidia_gpu": {...},
//	        },
//	    },
//	    Available: &ResourceInfo{
//	        CPU:    80.00,
//	        Memory: 400.00,
//	        AcceleratorGroups: map[AcceleratorType]*AcceleratorGroup{
//	            "nvidia_gpu": {...},
//	        },
//	    },
//	}
type ClusterResources struct {
	ResourceStatus `json:",inline"`

	// AcceleratorMetadata contains hardware metadata that is not specific to
	// allocatable or available resource dimensions.
	AcceleratorMetadata map[AcceleratorType]*AcceleratorMetadata `json:"accelerator_metadata,omitempty"`

	// NodeResources contains per-node resource information.
	// Key: node identifier (IP address for SSH clusters, node name for Kubernetes clusters).
	// Value: NodeResourceStatus for that node.
	NodeResources   map[string]*NodeResourceStatus `json:"node_resources,omitempty"`
	NodeLabelErrors map[string]string              `json:"node_label_errors,omitempty"`
}

type ResourceStatus struct {
	// Allocatable represents the total resources that can be allocated in this resource scope.
	Allocatable *ResourceInfo `json:"allocatable,omitempty"`
	// Available represents the currently available (unallocated) resources in this resource scope.
	Available *ResourceInfo `json:"available,omitempty"`
}

type NodeResourceStatus struct {
	ResourceStatus `json:",inline"`

	UID           string            `json:"uid,omitempty"`
	Labels        map[string]string `json:"labels,omitempty"`
	Ready         *bool             `json:"ready,omitempty"`
	ControlPlane  *bool             `json:"control_plane,omitempty"`
	Unschedulable *bool             `json:"unschedulable,omitempty"`

	// Devices contains per-device resource details when the accelerator
	// plugin can expose a card-level view.
	Devices []*DeviceResource `json:"devices,omitempty"`
}

// ResourceInfo represents a complete set of resources including CPU, Memory, and Accelerators.
// All resources are organized in a flat structure for easy access and type safety.
type ResourceInfo struct {
	// CPU represents the number of CPU cores.
	// Unit: cores (e.g., 96.0 means 96 CPU cores)
	CPU float64 `json:"cpu,omitempty"`

	// Memory represents the amount of memory.
	// Unit: GiB (e.g., 512.0 means 512 GiB)
	Memory float64 `json:"memory,omitempty"`

	// AcceleratorGroups contains accelerator resources grouped by type.
	// Key: accelerator type (e.g., "nvidia_gpu", "amd_gpu", "neuron")
	// Value: AcceleratorGroup containing details for that accelerator type
	//
	// Example:
	//   {
	//     "nvidia_gpu": {...},
	//     "amd_gpu": {...}
	//   }
	AcceleratorGroups map[AcceleratorType]*AcceleratorGroup `json:"accelerator_groups,omitempty"`

	// AcceleratorMetadata is used by parsers to return product metadata along
	// with resource dimensions. Cluster aggregation lifts it to
	// ClusterResources.AcceleratorMetadata.
	AcceleratorMetadata map[AcceleratorType]*AcceleratorMetadata `json:"accelerator_metadata,omitempty"`
}

// AcceleratorGroup represents accelerator resources grouped by type.
// It supports heterogeneous clusters where multiple accelerator types can coexist.
//
// Example for a cluster with NVIDIA GPUs:
//
//	{
//	    Quantity: 8.0,
//	    ProductGroups: map[string]*ProductGroup{
//	        "Tesla-V100": 4,
//	        "Tesla-T4":   4,
//	    },
//	}
type AcceleratorGroup struct {
	// Quantity is the total number of accelerators of this type.
	// Unit: count (e.g., 8.0 means 8 accelerators)
	Quantity float64 `json:"quantity,omitempty"`

	// ProductGroups contains accelerators further grouped by product model.
	// This enables fine-grained resource tracking for heterogeneous accelerator types.
	// Key: product model name (e.g., "Tesla-V100", "Tesla-T4", "MI100")
	// Value: ProductGroup containing details for that product model
	//
	// Example for NVIDIA GPUs:
	//   {
	//     "Tesla-V100": 4,
	//     "Tesla-T4": 4
	//   }
	ProductGroups map[AcceleratorProduct]float64 `json:"product_groups,omitempty"`

	Products map[AcceleratorProduct]*AcceleratorProductResource `json:"products,omitempty"`
}

type AcceleratorProductResource struct {
	Quantity       float64                            `json:"quantity,omitempty"`
	Virtualization *AcceleratorVirtualizationResource `json:"virtualization,omitempty"`
}

type AcceleratorVirtualizationResource struct {
	MemoryMiB float64 `json:"memory_mib,omitempty"`
	CoreUnits float64 `json:"core_units,omitempty"`
}

type AcceleratorMetadata struct {
	Products map[AcceleratorProduct]*AcceleratorProductMetadata `json:"products,omitempty"`
}

type AcceleratorProductMetadata struct {
	MemoryTotalMiB float64 `json:"memory_total_mib,omitempty"`
	// PeakFP16TFLOPS is the nominal per-physical-device FP16 peak estimate,
	// using the existing product specification convention (not measured throughput).
	// Nil means the control-plane plugin has no specification for this product.
	PeakFP16TFLOPS *float64 `json:"peak_fp16_tflops,omitempty"`
}

type DeviceResource struct {
	UUID        string              `json:"uuid"`
	Product     string              `json:"product"`
	Health      bool                `json:"health"`
	Usable      *bool               `json:"usable,omitempty"`
	MinorNumber *int                `json:"minor_number,omitempty"`
	Order       *int                `json:"order,omitempty"`
	Allocatable *DeviceResourcePool `json:"allocatable,omitempty"`
	Available   *DeviceResourcePool `json:"available,omitempty"`
}

type DeviceResourcePool struct {
	MemoryMiB int64 `json:"memory_mib"`
	CoreUnits int64 `json:"core_units"`
}

// ============================================================================
// Helper Methods for ClusterResources
// ============================================================================

// GetTotalCPU returns the total allocatable CPU in the cluster.
func (c *ClusterResources) GetTotalCPU() float64 {
	if c == nil || c.Allocatable == nil {
		return 0
	}

	return c.Allocatable.CPU
}

// GetAvailableCPU returns the available CPU in the cluster.
func (c *ClusterResources) GetAvailableCPU() float64 {
	if c == nil || c.Available == nil {
		return 0
	}

	return c.Available.CPU
}

// GetTotalMemory returns the total allocatable memory in the cluster (in GiB).
func (c *ClusterResources) GetTotalMemory() float64 {
	if c == nil || c.Allocatable == nil {
		return 0
	}

	return c.Allocatable.Memory
}

// GetAvailableMemory returns the available memory in the cluster (in GiB).
func (c *ClusterResources) GetAvailableMemory() float64 {
	if c == nil || c.Available == nil {
		return 0
	}

	return c.Available.Memory
}

// GetTotalAccelerators returns the total number of accelerators of a specific type.
func (c *ClusterResources) GetTotalAccelerators(acceleratorType string) float64 {
	if c == nil || c.Allocatable == nil || c.Allocatable.AcceleratorGroups == nil {
		return 0
	}

	if group, ok := c.Allocatable.AcceleratorGroups[AcceleratorType(acceleratorType)]; ok {
		return group.Quantity
	}

	return 0
}

// GetAvailableAccelerators returns the available number of accelerators of a specific type.
func (c *ClusterResources) GetAvailableAccelerators(acceleratorType string) float64 {
	if c == nil || c.Available == nil || c.Available.AcceleratorGroups == nil {
		return 0
	}

	if group, ok := c.Available.AcceleratorGroups[AcceleratorType(acceleratorType)]; ok {
		return group.Quantity
	}

	return 0
}

// HasAcceleratorType checks if the cluster has a specific accelerator type.
func (c *ClusterResources) HasAcceleratorType(acceleratorType string) bool {
	if c == nil || c.Allocatable == nil || c.Allocatable.AcceleratorGroups == nil {
		return false
	}

	_, ok := c.Allocatable.AcceleratorGroups[AcceleratorType(acceleratorType)]

	return ok
}

// GetAcceleratorTypes returns all accelerator types available in the cluster.
func (c *ClusterResources) GetAcceleratorTypes() []string {
	if c == nil || c.Allocatable == nil || c.Allocatable.AcceleratorGroups == nil {
		return nil
	}

	types := make([]string, 0, len(c.Allocatable.AcceleratorGroups))
	for t := range c.Allocatable.AcceleratorGroups {
		types = append(types, string(t))
	}

	return types
}

// GetProductModels returns all product models for a specific accelerator type.
func (c *ClusterResources) GetProductModels(acceleratorType string) []string {
	if c == nil || c.Allocatable == nil || c.Allocatable.AcceleratorGroups == nil {
		return nil
	}

	group, ok := c.Allocatable.AcceleratorGroups[AcceleratorType(acceleratorType)]
	if !ok {
		return nil
	}

	if len(group.ProductGroups) > 0 {
		models := make([]string, 0, len(group.ProductGroups))
		for m := range group.ProductGroups {
			models = append(models, string(m))
		}

		return models
	}

	if len(group.Products) == 0 {
		return nil
	}

	models := make([]string, 0, len(group.Products))
	for m := range group.Products {
		models = append(models, string(m))
	}

	return models
}

func (c *ClusterResources) String() string {
	if c == nil {
		return "ClusterResources: <nil>"
	}

	output := "ClusterResources:\n"
	if c.Allocatable != nil {
		output += fmt.Sprintf("  Allocatable: CPU=%.2f, Memory=%.2f GiB\n",
			c.GetTotalCPU(), c.GetTotalMemory())
		for accType, group := range c.Allocatable.AcceleratorGroups {
			output += fmt.Sprintf("    %s: Quantity=%.2f\n", accType, group.Quantity)
			for product, quantity := range group.ProductGroups {
				output += fmt.Sprintf("      %s: Quantity=%.2f\n", product, quantity)
			}
		}
	} else {
		output += "  Allocatable: <nil>\n"
	}

	if c.Available != nil {
		output += fmt.Sprintf("  Available:   CPU=%.2f, Memory=%.2f GiB\n",
			c.GetAvailableCPU(), c.GetAvailableMemory())
		for accType, group := range c.Available.AcceleratorGroups {
			output += fmt.Sprintf("    %s: Quantity=%.2f\n", accType, group.Quantity)
			for product, quantity := range group.ProductGroups {
				output += fmt.Sprintf("      %s: Quantity=%.2f\n", product, quantity)
			}
		}
	} else {
		output += "  Available: <nil>\n"
	}

	return output
}

// Merge fills missing product metadata from the owning control-plane plugin.
func (m *AcceleratorProductMetadata) Merge(other *AcceleratorProductMetadata) {
	if other == nil {
		return
	}

	if m.MemoryTotalMiB == 0 {
		m.MemoryTotalMiB = other.MemoryTotalMiB
	}

	if m.PeakFP16TFLOPS == nil && other.PeakFP16TFLOPS != nil {
		value := *other.PeakFP16TFLOPS
		m.PeakFP16TFLOPS = &value
	}
}
