package orchestrator

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/pkg/accelerator"
)

func TestEffectiveDevicePool(t *testing.T) {
	reader := NewFakeK8sClient(t)
	policy := accelerator.DevicePlacement{ScopeLabel: "managed", RegistrationKey: "register", AllowKey: "allow", ExcludeKey: "exclude"}
	for _, node := range []corev1.Node{
		{ObjectMeta: metav1.ObjectMeta{Name: "gpu-a", Labels: map[string]string{"managed": "true", "pool": "blue", "rack": "3"},
			Annotations: map[string]string{"register": `[{"id":"GPU-a"},{"id":"GPU-b"},{"id":"GPU-c"}]`}}},
		{ObjectMeta: metav1.ObjectMeta{Name: "gpu-b", Labels: map[string]string{"managed": "true", "pool": "red"},
			Annotations: map[string]string{"register": `[{"id":"GPU-d"}]`}}},
	} {
		require.NoError(t, reader.Create(context.Background(), &node))
	}
	requested := []v1.DeviceSelector{{Node: "gpu-a", IDs: []string{"GPU-a", "GPU-b", "GPU-c"}}, {Node: "gpu-b", IDs: []string{"GPU-d"}}}
	pod := corev1.PodTemplateSpec{
		ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{"allow": "GPU-a,GPU-b,GPU-d", "exclude": "GPU-a"}},
		Spec: corev1.PodSpec{
			NodeSelector: map[string]string{"pool": "blue"},
			Affinity: &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{
				NodeSelectorTerms: []corev1.NodeSelectorTerm{
					{MatchFields: []corev1.NodeSelectorRequirement{{Key: "metadata.name", Operator: corev1.NodeSelectorOpIn, Values: []string{"gpu-b"}}}},
					{MatchExpressions: []corev1.NodeSelectorRequirement{{Key: "rack", Operator: corev1.NodeSelectorOpGt, Values: []string{"2"}}}},
				},
			}}},
		},
	}
	original := pod.DeepCopy()
	groups, err := effectiveDevicePool(reader, &pod, requested, policy)
	require.NoError(t, err)
	require.Equal(t, []v1.DeviceSelector{{Node: "gpu-a", IDs: []string{"GPU-b"}}}, groups)
	require.Equal(t, []string{"GPU-a", "GPU-b", "GPU-c"}, requested[0].IDs)
	terms := pod.Spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms
	require.Len(t, terms, 1)
	require.Equal(t, []string{"gpu-a"}, terms[0].MatchFields[0].Values)
	require.Equal(t, "rack", terms[0].MatchExpressions[0].Key)
	delete(original.Spec.NodeSelector, "pool")
	groups, err = effectiveDevicePool(reader, original, requested, policy)
	require.NoError(t, err)
	require.Equal(t, []v1.DeviceSelector{{Node: "gpu-a", IDs: []string{"GPU-b"}}, {Node: "gpu-b", IDs: []string{"GPU-d"}}}, groups)
	original.Annotations["exclude"] = "GPU-a,GPU-b,GPU-d"
	_, err = effectiveDevicePool(reader, original, requested, policy)
	require.ErrorContains(t, err, "no selected device")
	delete(original.Annotations, "allow")
	_, err = effectiveDevicePool(reader, original, []v1.DeviceSelector{{Node: "gpu-a", IDs: []string{"GPU-C"}}}, policy)
	require.ErrorContains(t, err, "not registered")
}

func TestPlacementTargetsOnlyMainDeployment(t *testing.T) {
	deployment := func(name string) unstructured.Unstructured {
		return unstructured.Unstructured{Object: map[string]any{
			"kind": "Deployment", "apiVersion": "apps/v1", "metadata": map[string]any{"namespace": "ns", "name": name},
		}}
	}
	objects := &unstructured.UnstructuredList{Items: []unstructured.Unstructured{deployment("sidecar"), deployment("chat")}}
	target, err := inferenceDeployment(objects, "ns", "chat")
	require.NoError(t, err)
	require.Same(t, &objects.Items[1], target)
	objects.Items = append(objects.Items, deployment("chat"))
	_, err = inferenceDeployment(objects, "ns", "chat")
	require.ErrorContains(t, err, "exactly one")
}
