package plugin

import (
	"context"
	"fmt"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/pkg/accelerator"
)

var (
	_ accelerator.ReservedNodeLabelProvider = (*GPUAcceleratorPlugin)(nil)
	_ accelerator.DeviceCordon              = (*GPUAcceleratorPlugin)(nil)
	_ accelerator.NodeMatcher               = (*GPUAcceleratorPlugin)(nil)
	_ accelerator.CapabilityProvider        = (*GPUAcceleratorPlugin)(nil)
)

// HAMi excludes these GPU UUIDs from new allocations without evicting running workloads.
const deviceCordonAnnotation = "hami.io/device-cordon"

func (*GPUAcceleratorPlugin) Capabilities() accelerator.Capabilities {
	return accelerator.Capabilities{
		accelerator.CapabilityDeviceCordon: {
			ClusterTypes:      []string{v1.KubernetesClusterType},
			MinClusterVersion: "1.3.1-0",
			Requires:          []accelerator.Capability{accelerator.CapabilityVirtualization},
		},
	}
}

func (*GPUAcceleratorPlugin) ReservedNodeLabelKeys() []string {
	return []string{NvidiaGPUVirtualizationLabelKey}
}

// Match GPU discovery rather than the HAMi label so cordons can be cleared after HAMi is removed.
// TODO: Virtualization defaults to enabled on discovered nodes. A node that opts out
// still matches cordon policies, but HAMi cannot place vGPU workloads on it.
func (*GPUAcceleratorPlugin) MatchNode(labels map[string]string) bool {
	return labels[NvidiaGPUDiscoveryLabelKey] == NvidiaGPUDiscoveryLabelValue
}

func getDeviceCordonNode(ctx context.Context, cordonCtx *accelerator.DeviceCordonContext, nodeName string) (*corev1.Node, error) {
	node := &corev1.Node{}
	if err := cordonCtx.Client.Get(ctx, client.ObjectKey{Name: nodeName}, node); err != nil {
		return nil, fmt.Errorf("get node %s for device scheduling: %w", nodeName, err)
	}

	return node, nil
}

func (*GPUAcceleratorPlugin) DeviceCordonStatus(ctx context.Context, cordonCtx *accelerator.DeviceCordonContext, nodeName string) ([]string, error) {
	node, err := getDeviceCordonNode(ctx, cordonCtx, nodeName)
	if err != nil {
		return nil, err
	}

	return deviceCordonsFromNode(node), nil
}

func deviceCordonsFromNode(node *corev1.Node) []string {
	var cordonedDeviceIDs []string

	for deviceID := range strings.SplitSeq(node.Annotations[deviceCordonAnnotation], ",") {
		if deviceID = strings.TrimSpace(deviceID); deviceID != "" {
			cordonedDeviceIDs = append(cordonedDeviceIDs, deviceID)
		}
	}

	return cordonedDeviceIDs
}

func (*GPUAcceleratorPlugin) SetDeviceCordons(
	ctx context.Context, cordonCtx *accelerator.DeviceCordonContext, nodeName string, deviceIDs []string,
) ([]string, error) {
	node, err := getDeviceCordonNode(ctx, cordonCtx, nodeName)
	if err != nil {
		return nil, err
	}

	before := node.DeepCopy()

	if len(deviceIDs) == 0 {
		delete(node.Annotations, deviceCordonAnnotation)
	} else {
		if node.Annotations == nil {
			node.Annotations = map[string]string{}
		}

		node.Annotations[deviceCordonAnnotation] = strings.Join(deviceIDs, ",")
	}

	patch := client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{})
	if err := cordonCtx.Client.Patch(ctx, node, patch); err != nil {
		return nil, fmt.Errorf("set device cordons on %s: %w", nodeName, err)
	}

	return deviceCordonsFromNode(node), nil
}
