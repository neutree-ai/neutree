package orchestrator

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	v1 "github.com/neutree-ai/neutree/api/v1"
	acceleratormgr "github.com/neutree-ai/neutree/internal/accelerator"
	"github.com/neutree-ai/neutree/internal/accelerator/resourceparser"
	"github.com/neutree-ai/neutree/internal/util"
	"github.com/neutree-ai/neutree/pkg/accelerator"
)

func TestFailedPlacementWaitsForReplacementAllocation(t *testing.T) {
	store := NewFakeK8sClient(t)
	ctx := makePauseTestCtx(store, "chat")
	ctx.Cluster.Metadata.Workspace = "default"
	ctx.Cluster.Spec.AcceleratorVirtualization = &v1.AcceleratorVirtualizationSpec{Enabled: true}
	*ctx.Endpoint.Spec.Replicas.Num = 1
	count := "1"
	ctx.Endpoint.Spec.Resources = &v1.ResourceSpec{GPU: &count, Accelerator: map[string]string{"type": "nvidia_gpu", "product": "Tesla-T4"}}
	ctx.Endpoint.Spec.Placement = &v1.Placement{DeviceSelector: []v1.DeviceSelector{{Node: "worker", IDs: []string{"GPU-11111111-1111-1111-1111-111111111111"}}}}
	runtime := &kubernetesOrchestrator{acceleratorMgr: acceleratormgr.NewManager()}
	require.NoError(t, runtime.checkDeviceAllocations(ctx))
	ctx.Endpoint.Status = &v1.EndpointStatus{Phase: v1.EndpointPhaseFAILED}
	require.ErrorIs(t, runtime.checkDeviceAllocations(ctx), ErrAllocationPending)

	deployment := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "chat", Namespace: util.ClusterNamespace(ctx.Cluster), Labels: inferenceDeploymentLabels(ctx)},
		Spec:       appsv1.DeploymentSpec{Replicas: int32Ptr(1), Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"endpoint": "chat"}}},
	}
	require.NoError(t, store.Create(context.Background(), deployment))
	require.ErrorIs(t, runtime.checkDeviceAllocations(ctx), ErrAllocationPending)
	ctx.Endpoint.Status.Phase = v1.EndpointPhaseDEPLOYING
	require.NoError(t, runtime.checkDeviceAllocations(ctx))
}

func TestPodDeviceAllocationIdentity(t *testing.T) {
	policy := accelerator.DevicePlacement{AllowKey: "allowed", AllocationKey: "assigned"}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "old-replica", UID: "uid-a", Annotations: map[string]string{
			resourceparser.PlacementContainerAnnotation:            "engine",
			resourceparser.NeutreeAcceleratorAllocationsAnnotation: `[{"pod_uid":"uid-a","container_id":"runtime://a","node_id":"worker","uuid":"GPU-a"}]`,
			"allowed": "GPU-a", "assigned": "GPU-a,NVIDIA,4096,50:;",
		}},
		Spec: corev1.PodSpec{NodeName: "worker"},
		Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{
			{Name: "engine", ContainerID: "runtime://a", State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}},
		}},
	}
	verified, err := checkPodDeviceAllocation(pod, policy)
	require.NoError(t, err)
	require.True(t, verified)
	pod.Annotations["allowed"] = "GPU-b"
	_, err = checkPodDeviceAllocation(pod, policy)
	require.ErrorIs(t, err, ErrDeviceOutsidePool)

	for name, change := range map[string]func(*corev1.Pod){
		"replaced":  func(current *corev1.Pod) { current.UID = "uid-b" },
		"restarted": func(current *corev1.Pod) { current.Status.ContainerStatuses[0].ContainerID = "runtime://b" },
		"other node": func(current *corev1.Pod) {
			current.Spec.NodeName = "other"
		},
		"missing agent": func(current *corev1.Pod) {
			delete(current.Annotations, resourceparser.NeutreeAcceleratorAllocationsAnnotation)
		},
		"stale agent": func(current *corev1.Pod) { current.Annotations["assigned"] = "GPU-b,NVIDIA,4096,50:;" },
	} {
		t.Run(name, func(t *testing.T) {
			current := pod.DeepCopy()
			change(current)
			verified, err := checkPodDeviceAllocation(current, policy)
			require.NoError(t, err)
			require.False(t, verified)
		})
	}
}
