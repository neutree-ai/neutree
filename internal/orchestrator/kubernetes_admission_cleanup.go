package orchestrator

import (
	"context"
	"fmt"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/neutree-ai/neutree/internal/util"
)

func ownsInferencePod(reader client.Reader, deployment *appsv1.Deployment, pod *corev1.Pod, observed map[string]*appsv1.ReplicaSet) (bool, error) {
	owner := metav1.GetControllerOf(pod)
	if owner == nil || owner.Kind != "ReplicaSet" || owner.UID == "" {
		return false, nil
	}

	replicaSet := observed[owner.Name]
	if replicaSet == nil {
		replicaSet = &appsv1.ReplicaSet{}
		key := client.ObjectKey{Namespace: pod.Namespace, Name: owner.Name}

		if err := reader.Get(context.Background(), key, replicaSet); err != nil {
			if apierrors.IsNotFound(err) {
				return false, nil
			}

			return false, fmt.Errorf("read replica set %s: %w", key, err)
		}

		observed[owner.Name] = replicaSet
	}

	return owner.UID == replicaSet.UID && metav1.IsControlledBy(replicaSet, deployment), nil
}

func cleanupUnexpectedAdmissionPods(ctx *OrchestratorContext) {
	callCtx := context.Background()
	namespace := util.ClusterNamespace(ctx.Cluster)
	deployment := &appsv1.Deployment{}

	if err := ctx.ctrClient.Get(callCtx, client.ObjectKey{Namespace: namespace, Name: ctx.Endpoint.Metadata.Name}, deployment); err != nil {
		if client.IgnoreNotFound(err) != nil {
			ctx.logger.Error(err, "Failed to find deployment for admission Pod cleanup")
		}

		return
	}

	guarded := ctx.Endpoint.Spec != nil && ctx.Endpoint.Spec.Placement != nil
	if guarded && !ownsInferenceDeployment(deployment.Labels, ctx) {
		return
	}

	selector, err := metav1.LabelSelectorAsSelector(deployment.Spec.Selector)
	if err != nil {
		ctx.logger.Error(err, "Failed to read deployment selector for admission Pod cleanup")
		return
	}

	pods := &corev1.PodList{}
	if err := ctx.ctrClient.List(callCtx, pods, client.InNamespace(namespace), client.MatchingLabelsSelector{Selector: selector}); err != nil {
		ctx.logger.Error(err, "Failed to list Pods for admission Pod cleanup")
		return
	}

	observed := make(map[string]*appsv1.ReplicaSet)

	for index := range pods.Items {
		pod := &pods.Items[index]
		if pod.Status.Phase != corev1.PodFailed || pod.Status.Reason != "UnexpectedAdmissionError" {
			continue
		}

		if guarded {
			owned, err := ownsInferencePod(ctx.ctrClient, deployment, pod, observed)
			if err != nil {
				ctx.logger.Error(err, "Failed to check admission Pod ownership", "pod", pod.Name)
			}

			if !owned {
				continue
			}
		}

		// The Pod name may have been reused since the list; delete only the observed UID.
		if err := ctx.ctrClient.Delete(callCtx, pod, &client.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &pod.UID}}); err != nil {
			if client.IgnoreNotFound(err) != nil {
				ctx.logger.Error(err, "Failed to delete admission-failed Pod", "pod", pod.Name)
			}
		}
	}
}
