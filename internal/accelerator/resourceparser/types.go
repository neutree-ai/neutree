package resourceparser

import (
	"encoding/json"
	"fmt"
	"strings"

	corev1 "k8s.io/api/core/v1"
	k8sresource "k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/util/sets"

	"github.com/neutree-ai/neutree/pkg/accelerator"
)

const (
	NeutreeAcceleratorDevicesAnnotation     = "neutree.ai/accelerator-devices"
	NeutreeAcceleratorAllocationsAnnotation = "neutree.ai/accelerator-allocations"
)

type DeviceAnnotation struct {
	ID          string `json:"id,omitempty"`
	UUID        string `json:"uuid,omitempty"`
	MemoryMiB   int64  `json:"memory_mib,omitempty"`
	Healthy     bool   `json:"healthy,omitempty"`
	MinorNumber *int   `json:"minor_number,omitempty"`
}

// ParseDeviceAnnotations rejects partial inventories so scheduling and accounting
// agree on device identities and never treat a malformed entry as a removed device.
func ParseDeviceAnnotations(annotations map[string]string) ([]DeviceAnnotation, error) {
	value := annotations[NeutreeAcceleratorDevicesAnnotation]
	if strings.TrimSpace(value) == "" {
		return nil, nil
	}

	var devices []DeviceAnnotation
	if err := json.Unmarshal([]byte(value), &devices); err != nil {
		return nil, fmt.Errorf("failed to parse %s: %w", NeutreeAcceleratorDevicesAnnotation, err)
	}

	seen := sets.New[string]()

	for index := range devices {
		device := &devices[index]
		device.UUID = strings.TrimSpace(device.UUID)

		if device.UUID == "" {
			device.UUID = strings.TrimSpace(device.ID)
		}

		if device.UUID == "" {
			return nil, fmt.Errorf("%s: missing device identity at index %d", NeutreeAcceleratorDevicesAnnotation, index)
		}

		if seen.Has(device.UUID) {
			return nil, fmt.Errorf("%s: duplicate device identity %s", NeutreeAcceleratorDevicesAnnotation, device.UUID)
		}

		seen.Insert(device.UUID)
	}

	return devices, nil
}

// ResourceParser handles standard accelerator resource semantics. Kubernetes
// Neutree node/pod annotation aggregation lives in internal/resource.
type ResourceParser = accelerator.ResourceParser

type KubernetesNodeResourceContext struct {
	NodeName             string
	AllocatableResources map[corev1.ResourceName]k8sresource.Quantity
	AvailableResources   map[corev1.ResourceName]k8sresource.Quantity
	Labels               map[string]string
	Annotations          map[string]string
	Pods                 []KubernetesPodResourceContext
}

type KubernetesPodResourceContext struct {
	Namespace   string
	Name        string
	UID         string
	NodeName    string
	Labels      map[string]string
	Requests    map[corev1.ResourceName]k8sresource.Quantity
	Limits      map[corev1.ResourceName]k8sresource.Quantity
	Annotations map[string]string
}

type KubernetesEndpointResourceContext struct {
	EndpointName string
	Namespace    string
	Pods         []KubernetesPodResourceContext
}
