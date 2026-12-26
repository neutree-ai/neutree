package orchestrator

import (
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/internal/accelerator"
	"github.com/neutree-ai/neutree/internal/util"
)

func TestRenderDevicePlacementWithoutInventory(t *testing.T) {
	ctx := makePauseTestCtx(nil, "chat")
	ctx.Engine = &v1.Engine{Metadata: &v1.Metadata{Name: "engine"}}
	ctx.Cluster.Spec.AcceleratorVirtualization = &v1.AcceleratorVirtualizationSpec{Enabled: true, ConfigPatch: map[string]interface{}{"schedulerName": "custom"}}
	count := "1"
	ctx.Endpoint.Spec.Resources = &v1.ResourceSpec{GPU: &count, Accelerator: map[string]string{"type": "nvidia_gpu", "product": "Tesla-T4"}}
	first, second := "GPU-11111111-1111-1111-1111-111111111111", "GPU-22222222-2222-2222-2222-222222222222"
	ctx.Endpoint.Spec.Placement = &v1.Placement{
		NodeSelector:   map[string]string{"team": "blue"},
		DeviceSelector: []v1.DeviceSelector{{Node: "worker-a", IDs: []string{first}}, {Node: "worker-b", IDs: []string{second}}},
	}
	objects := &unstructured.UnstructuredList{Items: []unstructured.Unstructured{{Object: map[string]any{
		"apiVersion": "apps/v1", "kind": "Deployment",
		"metadata": map[string]any{"name": "chat", "namespace": util.ClusterNamespace(ctx.Cluster)},
		"spec": map[string]any{"template": map[string]any{
			"metadata": map[string]any{"annotations": map[string]any{"other": "unchanged"}},
			"spec": map[string]any{
				"nodeSelector": map[string]any{"rack": "east"},
				"containers":   []any{map[string]any{"name": "engine", "resources": map[string]any{"limits": map[string]any{"nvidia.com/gpu": "1"}}}},
			},
		}},
	}}}}
	runtime := &kubernetesOrchestrator{acceleratorMgr: accelerator.NewManager()}
	require.NoError(t, runtime.applyPlacement(ctx, objects))
	template, _, err := unstructured.NestedMap(objects.Items[0].Object, "spec", "template")
	require.NoError(t, err)
	annotations, _, err := unstructured.NestedStringMap(template, "metadata", "annotations")
	require.NoError(t, err)
	require.Equal(t, map[string]string{"other": "unchanged", "nvidia.com/use-gpuuuid": first + "," + second}, annotations)
	selector, _, err := unstructured.NestedStringMap(template, "spec", "nodeSelector")
	require.NoError(t, err)
	require.Equal(t, map[string]string{"team": "blue", "rack": "east", "neutree.ai/nvidia-vgpu-enabled": "true"}, selector)
	scheduler, _, err := unstructured.NestedString(template, "spec", "schedulerName")
	require.NoError(t, err)
	require.Equal(t, "custom", scheduler)
	terms, _, err := unstructured.NestedSlice(template, "spec", "affinity", "nodeAffinity", "requiredDuringSchedulingIgnoredDuringExecution", "nodeSelectorTerms")
	require.NoError(t, err)
	require.Len(t, terms, 2)
	for index, name := range []string{"worker-a", "worker-b"} {
		require.Equal(t, []any{map[string]any{"key": "metadata.name", "operator": "In", "values": []any{name}}}, terms[index].(map[string]any)["matchFields"])
	}
}

func TestRestrictDeviceNodesPreservesTemplateTerms(t *testing.T) {
	expression := corev1.NodeSelectorRequirement{Key: "rack", Operator: corev1.NodeSelectorOpIn, Values: []string{"east"}}
	field := corev1.NodeSelectorRequirement{Key: "metadata.name", Operator: corev1.NodeSelectorOpNotIn, Values: []string{"worker-b"}}
	required := &corev1.NodeSelector{NodeSelectorTerms: []corev1.NodeSelectorTerm{
		{MatchExpressions: []corev1.NodeSelectorRequirement{expression}, MatchFields: []corev1.NodeSelectorRequirement{field}}, {},
	}}
	spec := &corev1.PodSpec{Affinity: &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{RequiredDuringSchedulingIgnoredDuringExecution: required}}}
	require.NoError(t, restrictDeviceNodes(spec, []v1.DeviceSelector{{Node: "worker-a"}, {Node: "worker-b"}}))
	terms := spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms
	require.Len(t, terms, 1)
	require.Equal(t, []corev1.NodeSelectorRequirement{expression}, terms[0].MatchExpressions)
	require.Equal(t, []string{"worker-a"}, terms[0].MatchFields[0].Values)
	require.ErrorContains(t, restrictDeviceNodes(spec, []v1.DeviceSelector{{Node: "worker-b"}}), "conflict")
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
