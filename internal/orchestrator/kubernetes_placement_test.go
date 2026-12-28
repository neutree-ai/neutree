package orchestrator

import (
	"testing"

	"github.com/stretchr/testify/require"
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
		DeviceSelector: []v1.DeviceSelector{{Node: "worker-b", IDs: []string{second}}, {Node: "worker-a", IDs: []string{first}}},
	}
	original := ctx.Endpoint
	ctx.Endpoint = endpointForDeployment(original)
	require.Equal(t, []string{second, first}, original.Spec.Placement.DeviceIDs())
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
	affinity, _, err := unstructured.NestedMap(template, "spec", "affinity")
	require.NoError(t, err)
	require.NotContains(t, affinity, "nodeAffinity")
	require.Contains(t, affinity, "podAntiAffinity")

	ctx.Endpoint.Spec.Placement.NodeSelector[plugin.NvidiaGPUKubernetesNodeSelectorKey] = "Tesla-V100"
	conflicting := newDeploymentManifestVariables()
	require.ErrorContains(t, runtime.setResourceVariables(&conflicting, ctx.Endpoint, ctx.Cluster), "conflicts")
}

func TestPlacementWithStoredEngineTemplate(t *testing.T) {
	ctx := makePauseTestCtx(nil, "chat")
	ctx.Endpoint.Spec.Engine = &v1.EndpointEngineSpec{Version: "v0.32.0"}
	ctx.Endpoint.Spec.Resources = &v1.ResourceSpec{}
	ctx.Endpoint.Spec.Placement = &v1.Placement{NodeSelector: map[string]string{"on": "true", "rack": "001", "team": ""}}
	version := &v1.EngineVersion{Version: ctx.Endpoint.Spec.Engine.Version}
	const stored = `apiVersion: apps/v1
kind: Deployment
spec:
  template:
    metadata:
      annotations:
        {{- range $key, $value := .Annotations }}
        {{ $key }}: {{ $value }}
        {{- end }}
    spec:
      nodeSelector:
        {{- range $key, $value := .NodeSelector }}
        {{ $key }}: {{ $value }}
        {{- end }}
      affinity:
        nodeAffinity:
          requiredDuringSchedulingIgnoredDuringExecution:
            nodeSelectorTerms:
              - matchExpressions: [{key: zone, operator: In, values: [west]}]`
	version.SetDeployTemplate("kubernetes", "default", stored)
	engine := &v1.Engine{Spec: &v1.EngineSpec{Versions: []*v1.EngineVersion{version}}}
	renderer := &kubernetesOrchestrator{}
	variables := newDeploymentManifestVariables()
	variables.Annotations["example.com/code"] = "001"
	require.NoError(t, renderer.setResourceVariables(&variables, ctx.Endpoint, ctx.Cluster))
	template, err := renderer.getDeployTemplate(ctx.Endpoint, engine)
	require.NoError(t, err)
	objects, err := buildDeploymentObjects(template, variables)
	require.NoError(t, err)
	pod, _, err := unstructured.NestedMap(objects.Items[0].Object, "spec", "template")
	require.NoError(t, err)
	labels, _, err := unstructured.NestedStringMap(pod, "spec", "nodeSelector")
	require.NoError(t, err)
	require.Equal(t, ctx.Endpoint.Spec.Placement.NodeSelector, labels)
	annotations, _, err := unstructured.NestedStringMap(pod, "metadata", "annotations")
	require.NoError(t, err)
	require.Equal(t, variables.Annotations, annotations)
	terms, _, err := unstructured.NestedSlice(pod, "spec", "affinity", "nodeAffinity", "requiredDuringSchedulingIgnoredDuringExecution", "nodeSelectorTerms")
	require.NoError(t, err)
	require.Equal(t, []any{map[string]any{"matchExpressions": []any{map[string]any{
		"key": "zone", "operator": "In", "values": []any{"west"},
	}}}}, terms)

	ctx.Endpoint.Spec.Placement = nil
	unchanged, err := renderer.getDeployTemplate(ctx.Endpoint, engine)
	require.NoError(t, err)
	require.Equal(t, stored, unchanged)
}

func TestFindEndpointDeployment(t *testing.T) {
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
