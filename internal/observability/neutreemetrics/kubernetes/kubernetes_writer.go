package kubernetes

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/internal/accelerator/resourceparser"
	"github.com/neutree-ai/neutree/pkg/nodeagent/adapter"
)

type AnnotationWriter struct {
	Client   client.Client
	NodeName string
}

func (w *AnnotationWriter) Write(ctx context.Context, snapshot *v1.NodeDeviceSnapshot) error {
	if w == nil || w.Client == nil || w.NodeName == "" || snapshot == nil {
		return nil
	}

	// An empty inventory is not authoritative for either Node devices or Pod allocations.
	if len(kubernetesDeviceAnnotations(snapshot.Accelerator.Devices)) == 0 {
		return nil
	}

	if err := w.writeNodeDevices(ctx, snapshot.Accelerator.Devices); err != nil {
		return err
	}

	return w.writePodAllocations(ctx, snapshot.Allocations)
}

func (w *AnnotationWriter) writeNodeDevices(
	ctx context.Context,
	devices []v1.StaticNodeAcceleratorDeviceStatus,
) error {
	node := &corev1.Node{}
	if err := w.Client.Get(ctx, client.ObjectKey{Name: w.NodeName}, node); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}

		return fmt.Errorf("get local node %s: %w", w.NodeName, err)
	}

	original := node.DeepCopy()

	annotations := adapter.CloneStringMap(node.Annotations)
	if annotations == nil {
		annotations = map[string]string{}
	}

	value, err := json.Marshal(kubernetesDeviceAnnotations(devices))
	if err != nil {
		return err
	}

	if annotations[resourceparser.NeutreeAcceleratorDevicesAnnotation] == string(value) {
		return nil
	}

	annotations[resourceparser.NeutreeAcceleratorDevicesAnnotation] = string(value)
	node.Annotations = annotations

	return w.Client.Patch(ctx, node, client.MergeFrom(original))
}

func (w *AnnotationWriter) writePodAllocations(
	ctx context.Context,
	allocations []v1.StaticNodeAllocationStatus,
) error {
	podList := &corev1.PodList{}
	if err := w.Client.List(ctx, podList, client.MatchingFields{"spec.nodeName": w.NodeName}); err != nil {
		return fmt.Errorf("list pods for node %s: %w", w.NodeName, err)
	}

	allocationsByPod := map[client.ObjectKey][]v1.StaticNodeAllocationStatus{}

	for i := range podList.Items {
		pod := podList.Items[i]
		if pod.Spec.NodeName != w.NodeName {
			continue
		}

		key := client.ObjectKey{Namespace: pod.Namespace, Name: pod.Name}

		for _, allocation := range allocations {
			if !allocationMatchesPod(allocation, pod) {
				continue
			}

			allocationsByPod[key] = append(allocationsByPod[key], allocation)
		}
	}

	for i := range podList.Items {
		pod := podList.Items[i].DeepCopy()
		key := client.ObjectKey{Namespace: pod.Namespace, Name: pod.Name}
		original := pod.DeepCopy()

		annotations := adapter.CloneStringMap(pod.Annotations)
		if annotations == nil {
			annotations = map[string]string{}
		}

		podAllocations := allocationsByPod[key]
		if len(podAllocations) == 0 {
			if _, exists := annotations[resourceparser.NeutreeAcceleratorAllocationsAnnotation]; !exists {
				continue
			}

			delete(annotations, resourceparser.NeutreeAcceleratorAllocationsAnnotation)
		} else {
			value, err := json.Marshal(kubernetesAllocationAnnotations(podAllocations))
			if err != nil {
				return err
			}

			if annotations[resourceparser.NeutreeAcceleratorAllocationsAnnotation] == string(value) {
				continue
			}

			annotations[resourceparser.NeutreeAcceleratorAllocationsAnnotation] = string(value)
		}

		if reflect.DeepEqual(annotations, pod.Annotations) {
			continue
		}

		pod.Annotations = annotations

		if err := w.Client.Patch(ctx, pod, client.MergeFrom(original)); err != nil {
			return fmt.Errorf("patch pod %s/%s accelerator allocations: %w", key.Namespace, key.Name, err)
		}
	}

	return nil
}

func allocationMatchesPod(allocation v1.StaticNodeAllocationStatus, pod corev1.Pod) bool {
	if allocation.PodUID != "" && allocation.PodUID != string(pod.UID) {
		return false
	}

	namespacedName := pod.Namespace + "/" + pod.Name
	candidates := []string{allocation.ReplicaID, allocation.InstanceID, allocation.RuntimeID}

	for _, candidate := range candidates {
		if candidate == "" {
			continue
		}

		if candidate == namespacedName || candidate == string(pod.UID) {
			return true
		}
	}

	return false
}

type kubernetesDeviceAnnotation struct {
	ID           string `json:"id,omitempty"`
	UUID         string `json:"uuid,omitempty"`
	ProductName  string `json:"product_name,omitempty"`
	ProductModel string `json:"product_model,omitempty"`
	MinorNumber  *int   `json:"minor_number,omitempty"`
	MemoryMiB    int64  `json:"memory_mib,omitempty"`
	Healthy      bool   `json:"healthy,omitempty"`
}

type kubernetesAllocationAnnotation struct {
	PodUID        string `json:"pod_uid,omitempty"`
	ContainerID   string `json:"container_id,omitempty"`
	UUID          string `json:"uuid,omitempty"`
	Product       string `json:"product,omitempty"`
	NodeID        string `json:"node_id,omitempty"`
	VDeviceIndex  string `json:"vdevice_index,omitempty"`
	MemoryMiB     int64  `json:"memory_mib,omitempty"`
	UsedMemoryMiB int64  `json:"used_memory_mib,omitempty"`
	CoreUnits     int64  `json:"core_units,omitempty"`
}

func kubernetesDeviceAnnotations(devices []v1.StaticNodeAcceleratorDeviceStatus) []kubernetesDeviceAnnotation {
	result := make([]kubernetesDeviceAnnotation, 0, len(devices))

	for _, device := range devices {
		if device.UUID == "" {
			continue
		}

		var minorNumber *int

		if device.MinorNumber != nil {
			value := *device.MinorNumber
			minorNumber = &value
		}

		result = append(result, kubernetesDeviceAnnotation{
			ID:           device.ID,
			UUID:         device.UUID,
			ProductName:  device.ProductName,
			ProductModel: device.ProductModel,
			MinorNumber:  minorNumber,
			MemoryMiB:    device.MemoryMiB,
			Healthy:      device.Healthy,
		})
	}

	return result
}

func kubernetesAllocationAnnotations(allocations []v1.StaticNodeAllocationStatus) []kubernetesAllocationAnnotation {
	result := []kubernetesAllocationAnnotation{}

	for _, allocation := range allocations {
		for _, device := range allocation.Devices {
			if device.UUID == "" {
				continue
			}

			result = append(result, kubernetesAllocationAnnotation{
				PodUID:        allocation.PodUID,
				ContainerID:   allocation.ContainerID,
				UUID:          device.UUID,
				Product:       device.Product,
				NodeID:        device.NodeID,
				VDeviceIndex:  device.VDeviceIndex,
				MemoryMiB:     device.MemoryMiB,
				UsedMemoryMiB: device.UsedMemoryMiB,
				CoreUnits:     device.CoreUnits,
			})
		}
	}

	return result
}
