package orchestrator

import (
	"strings"

	"github.com/pkg/errors"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"

	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/internal/util"
)

func configureEndpointPodLabels(objects *unstructured.UnstructuredList, endpoint *v1.Endpoint, cluster *v1.Cluster) error {
	namespace := util.ClusterNamespace(cluster)

	for i := range objects.Items {
		obj := &objects.Items[i]
		if obj.GetAPIVersion() != appsv1.SchemeGroupVersion.String() || obj.GetKind() != deploymentKind ||
			obj.GetNamespace() != namespace || obj.GetName() != endpoint.Metadata.Name {
			continue
		}

		labels, err := endpointPodLabels(obj, endpoint, cluster)
		if err != nil {
			return errors.Wrapf(err, "failed to determine Pod labels for endpoint %s", endpoint.Metadata.WorkspaceName())
		}

		if err := applyPodTemplateLabels(obj, labels); err != nil {
			return errors.Wrapf(err, "failed to apply Pod labels for endpoint %s", endpoint.Metadata.WorkspaceName())
		}
	}

	return nil
}

func applyPodTemplateLabels(obj *unstructured.Unstructured, labels map[string]string) error {
	for key, value := range labels {
		if err := unstructured.SetNestedField(obj.Object, value, "spec", "template", "metadata", "labels", key); err != nil {
			return errors.Wrapf(err, "failed to set Pod template label %q", key)
		}
	}

	return nil
}

func endpointPodLabels(obj *unstructured.Unstructured, endpoint *v1.Endpoint, cluster *v1.Cluster) (map[string]string, error) {
	if !cluster.Spec.AcceleratorVirtualizationEnabled() || endpoint.Spec.Resources.GetAcceleratorType() != "" {
		return nil, nil
	}

	podSpec, _, err := unstructured.NestedMap(obj.Object, "spec", "template", "spec")
	if err != nil {
		return nil, errors.Wrap(err, "failed to read Pod spec")
	}

	var spec corev1.PodSpec
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(podSpec, &spec); err != nil {
		return nil, errors.Wrap(err, "failed to decode Pod spec")
	}

	// Custom templates and cache providers can add devices beyond the Endpoint resource spec.
	if !podUsesOnlyCPUResources(spec) {
		return nil, nil
	}

	return map[string]string{"hami.io/webhook": "ignore"}, nil
}

func podUsesOnlyCPUResources(spec corev1.PodSpec) bool {
	if len(spec.ResourceClaims) > 0 {
		return false
	}

	for _, containers := range [][]corev1.Container{spec.Containers, spec.InitContainers} {
		for _, container := range containers {
			for _, resources := range []corev1.ResourceList{container.Resources.Requests, container.Resources.Limits} {
				for name := range resources {
					if name != corev1.ResourceCPU && name != corev1.ResourceMemory && name != corev1.ResourceEphemeralStorage &&
						!strings.HasPrefix(string(name), corev1.ResourceHugePagesPrefix) {
						return false
					}
				}
			}
		}
	}

	return true
}
