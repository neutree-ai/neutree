package orchestrator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/internal/accelerator/resourceparser"
	"github.com/neutree-ai/neutree/internal/util"
	"github.com/neutree-ai/neutree/pkg/accelerator"
)

var (
	ErrDeviceOutsidePool = errors.New("device outside the allowed pool")
	ErrAllocationPending = errors.New("waiting for current device allocation before restoring the route")
)

func (k *kubernetesOrchestrator) checkDeviceAllocations(ctx *OrchestratorContext) error {
	spec := ctx.Endpoint.Spec
	if spec.Placement == nil || len(spec.Placement.DeviceSelector) == 0 {
		return nil
	}

	recovering := ctx.Endpoint.Status != nil && ctx.Endpoint.Status.Phase == v1.EndpointPhaseFAILED
	namespace := util.ClusterNamespace(ctx.Cluster)
	var deployment appsv1.Deployment
	key := client.ObjectKey{Namespace: namespace, Name: ctx.Endpoint.Metadata.Name}

	if err := ctx.ctrClient.Get(context.Background(), key, &deployment); err != nil {
		if recovering && apierrors.IsNotFound(err) {
			return ErrAllocationPending
		}

		return client.IgnoreNotFound(err)
	}

	if !ownsInferenceDeployment(deployment.Labels, ctx) || deployment.Spec.Selector == nil {
		return fmt.Errorf("cannot confirm ownership of deployment %s", key)
	}

	policy, err := k.devicePlacement(ctx, spec.Placement.DeviceSelector)
	if err != nil {
		return err
	}

	pods, err := k.listPods(ctx.ctrClient, namespace, deployment.Spec.Selector.MatchLabels)
	if err != nil {
		return err
	}

	observed := make(map[string]*appsv1.ReplicaSet)
	var pending, verifiedLive bool

	for index := range pods {
		pod := &pods[index]
		if pod.Status.Phase != corev1.PodRunning || pod.Annotations[resourceparser.PlacementContainerAnnotation] == "" {
			continue
		}

		owned, err := ownsInferencePod(ctx.ctrClient, &deployment, pod, observed)
		if err != nil {
			return err
		}

		if !owned {
			continue
		}

		verified, err := checkPodDeviceAllocation(pod, policy)
		if err != nil {
			return err
		}

		pending = pending || !verified
		verifiedLive = verifiedLive || (verified && pod.DeletionTimestamp == nil)
	}

	if recovering && (pending || !verifiedLive) {
		return ErrAllocationPending
	}

	return nil
}

func checkPodDeviceAllocation(pod *corev1.Pod, policy accelerator.DevicePlacement) (bool, error) {
	name := pod.Annotations[resourceparser.PlacementContainerAnnotation]
	allowed := pod.Annotations[policy.AllowKey]

	if name == "" || allowed == "" || pod.Spec.NodeName == "" || pod.UID == "" {
		return false, nil
	}

	for _, container := range pod.Spec.Containers {
		if _, usesDevice := container.Resources.Limits[policy.Resource]; usesDevice && container.Name != name {
			return false, nil
		}
	}

	var containerID string

	for _, status := range pod.Status.ContainerStatuses {
		if status.Name == name && status.State.Running != nil {
			containerID = status.ContainerID
			break
		}
	}

	if containerID == "" {
		return false, nil
	}

	var observations []struct {
		v1.DeviceAllocation
		PodUID      string `json:"pod_uid"`
		ContainerID string `json:"container_id"`
	}

	raw := pod.Annotations[resourceparser.NeutreeAcceleratorAllocationsAnnotation]
	if raw == "" || json.Unmarshal([]byte(raw), &observations) != nil || len(observations) == 0 {
		return false, nil
	}

	allocated := policy.AllocatedIDs(pod.Annotations)
	ids := strings.Split(allowed, ",")
	verified := true

	for _, device := range observations {
		if device.PodUID != string(pod.UID) || device.ContainerID != containerID || device.NodeID != pod.Spec.NodeName ||
			device.UUID == "" || !allocated[device.UUID] {
			verified = false
			continue
		}

		if !slices.Contains(ids, device.UUID) {
			return false, fmt.Errorf("%w: pod %s on %s received %s", ErrDeviceOutsidePool, pod.Name, pod.Spec.NodeName, device.UUID)
		}
	}

	return verified, nil
}
