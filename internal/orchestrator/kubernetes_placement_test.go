package orchestrator

import (
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/internal/accelerator"
	"github.com/neutree-ai/neutree/internal/accelerator/plugin"
)

func TestRenderDevicePlacementWithoutInventory(t *testing.T) {
	ctx := makePauseTestCtx(nil, "chat")
	ctx.Engine = &v1.Engine{Metadata: &v1.Metadata{Name: "engine"}}
	ctx.Cluster.Spec.AcceleratorVirtualization = &v1.AcceleratorVirtualizationSpec{Enabled: true}
	count := "1"
	ctx.Endpoint.Spec.Resources = &v1.ResourceSpec{GPU: &count, Accelerator: map[string]string{"type": "nvidia_gpu", "product": "Tesla-T4"}}
	first, second := "GPU-11111111-1111-1111-1111-111111111111", "GPU-22222222-2222-2222-2222-222222222222"
	ctx.Endpoint.Spec.Placement = &v1.Placement{
		NodeSelector:   map[string]string{"team": "blue"},
		DeviceSelector: []v1.DeviceSelector{{Node: "worker-a", IDs: []string{first}}, {Node: "worker-b", IDs: []string{second}}},
	}
	runtime := &kubernetesOrchestrator{acceleratorMgr: accelerator.NewManager()}
	variables := newDeploymentManifestVariables()
	ctx.Endpoint.Spec.Engine = &v1.EndpointEngineSpec{Version: "v0.32.0-p1"}
	*ctx.Endpoint.Spec.Replicas.Num = 1
	ctx.Cluster.Spec.Version = "v1.3.0"
	runtime.setBasicVariables(&variables, ctx.Endpoint, ctx.Cluster, ctx.Engine)
	variables.ImagePrefix = "registry.example.com"
	variables.ImageRepo = "engine"
	variables.ImageTag = variables.EngineVersion
	variables.ModelArgs["task"] = "text-generation"
	variables.ModelArgs["path"] = "/models/chat"
	variables.ModelArgs["serve_name"] = "chat"
	variables.Annotations["other"] = "unchanged"
	require.NoError(t, runtime.setResourceVariables(&variables, ctx.Endpoint, ctx.Cluster))
	objects, err := buildDeploymentObjects(realEmbeddedTemplate(t, "vllm-v0.32.0-p1"), variables)
	require.NoError(t, err)
	require.NoError(t, applyEndpointPlacement(ctx, objects))
	template, _, err := unstructured.NestedMap(objects.Items[0].Object, "spec", "template")
	require.NoError(t, err)
	annotations, _, err := unstructured.NestedStringMap(template, "metadata", "annotations")
	require.NoError(t, err)
	require.Equal(t, map[string]string{"other": "unchanged", "nvidia.com/use-gpuuuid": first + "," + second}, annotations)
	selector, _, err := unstructured.NestedStringMap(template, "spec", "nodeSelector")
	require.NoError(t, err)
	require.Equal(t, map[string]string{
		"team": "blue", plugin.NvidiaGPUKubernetesNodeSelectorKey: "Tesla-T4", plugin.NvidiaGPUVirtualizationLabelKey: "true",
	}, selector)
	_, hasScheduler, err := unstructured.NestedString(template, "spec", "schedulerName")
	require.NoError(t, err)
	require.False(t, hasScheduler)
	terms, _, err := unstructured.NestedSlice(template, "spec", "affinity", "nodeAffinity", "requiredDuringSchedulingIgnoredDuringExecution", "nodeSelectorTerms")
	require.NoError(t, err)
	require.Len(t, terms, 2)
	for index, name := range []string{"worker-a", "worker-b"} {
		require.Equal(t, []any{map[string]any{"key": "metadata.name", "operator": "In", "values": []any{name}}}, terms[index].(map[string]any)["matchFields"])
	}
}

func TestSelectedNodesPreserveTemplateAffinity(t *testing.T) {
	expression := corev1.NodeSelectorRequirement{Key: "rack", Operator: corev1.NodeSelectorOpIn, Values: []string{"east"}}
	field := corev1.NodeSelectorRequirement{Key: "metadata.name", Operator: corev1.NodeSelectorOpNotIn, Values: []string{"worker-b"}}
	required := &corev1.NodeSelector{NodeSelectorTerms: []corev1.NodeSelectorTerm{
		{MatchExpressions: []corev1.NodeSelectorRequirement{expression}, MatchFields: []corev1.NodeSelectorRequirement{field}}, {},
	}}
	spec := &corev1.PodSpec{Affinity: &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{RequiredDuringSchedulingIgnoredDuringExecution: required}}}
	require.NoError(t, restrictToSelectedNodes(spec, []v1.DeviceSelector{{Node: "worker-a"}, {Node: "worker-b"}}))
	terms := spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms
	require.Len(t, terms, 1)
	require.Equal(t, []corev1.NodeSelectorRequirement{expression}, terms[0].MatchExpressions)
	require.Equal(t, []string{"worker-a"}, terms[0].MatchFields[0].Values)
	require.ErrorContains(t, restrictToSelectedNodes(spec, []v1.DeviceSelector{{Node: "worker-b"}}), "conflict")
}

func TestPlacementTargetsOnlyMainDeployment(t *testing.T) {
	deployment := func(name string) unstructured.Unstructured {
		return unstructured.Unstructured{Object: map[string]any{
			"kind": "Deployment", "apiVersion": "apps/v1", "metadata": map[string]any{"namespace": "ns", "name": name},
		}}
	}
	objects := &unstructured.UnstructuredList{Items: []unstructured.Unstructured{deployment("sidecar"), deployment("chat")}}
	target, err := findEndpointDeployment(objects, "ns", "chat")
	require.NoError(t, err)
	require.Same(t, &objects.Items[1], target)
	objects.Items = append(objects.Items, deployment("chat"))
	_, err = findEndpointDeployment(objects, "ns", "chat")
	require.ErrorContains(t, err, "exactly one")
}
