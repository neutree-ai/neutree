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
	require.NoError(t, runtime.setResourceVariables(&variables, ctx.Endpoint, ctx.Cluster))
	require.Equal(t, []string{second, first}, ctx.Endpoint.Spec.Placement.DeviceIDs())
	objects, err := buildDeploymentObjects(realEmbeddedTemplate(t, "vllm-v0.32.0-p1"), variables)
	require.NoError(t, err)
	template, _, err := unstructured.NestedMap(objects.Items[0].Object, "spec", "template")
	require.NoError(t, err)
	annotations, _, err := unstructured.NestedStringMap(template, "metadata", "annotations")
	require.NoError(t, err)
	require.Equal(t, map[string]string{"nvidia.com/use-gpuuuid": first + "," + second}, annotations)
	require.NotContains(t, objects.Items[0].GetAnnotations(), "nvidia.com/use-gpuuuid")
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
}

func TestLegacyPlacementTemplate(t *testing.T) {
	const legacy = `apiVersion: apps/v1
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
        {{- end }}`

	for _, test := range []struct {
		name      string
		placement *v1.Placement
	}{
		{"no placement", nil},
		{"cleared placement", &v1.Placement{}},
		{"label placement", &v1.Placement{NodeSelector: map[string]string{"on": "001", "enabled": "true", "pool": ""}}},
	} {
		t.Run(test.name, func(t *testing.T) {
			version := &v1.EngineVersion{Version: "v1"}
			version.SetDeployTemplate("kubernetes", "default", legacy)
			engine := &v1.Engine{Spec: &v1.EngineSpec{Versions: []*v1.EngineVersion{version}}}
			endpoint := &v1.Endpoint{Spec: &v1.EndpointSpec{
				Engine: &v1.EndpointEngineSpec{Version: version.Version}, Placement: test.placement,
			}}
			template, err := (&kubernetesOrchestrator{}).getDeployTemplate(endpoint, engine)
			require.NoError(t, err)
			if test.placement.IsZero() {
				require.Equal(t, legacy, template)
				return
			}

			variables := DeploymentManifestVariables{
				NodeSelector: test.placement.NodeSelector,
				Annotations:  map[string]string{"enabled": "false", "device": "001"},
			}
			objects, err := buildDeploymentObjects(template, variables)
			require.NoError(t, err)
			pod, _, err := unstructured.NestedMap(objects.Items[0].Object, "spec", "template")
			require.NoError(t, err)
			selector, _, err := unstructured.NestedStringMap(pod, "spec", "nodeSelector")
			require.NoError(t, err)
			require.Equal(t, variables.NodeSelector, selector)
			annotations, _, err := unstructured.NestedStringMap(pod, "metadata", "annotations")
			require.NoError(t, err)
			require.Equal(t, variables.Annotations, annotations)
		})
	}
}

func TestEndpointSpecHashDeviceSelection(t *testing.T) {
	selection := &v1.Placement{DeviceSelector: []v1.DeviceSelector{{Node: "worker", IDs: []string{"b", "a"}}}}
	endpoint := &v1.Endpoint{Spec: &v1.EndpointSpec{Placement: selection}}
	initial, err := computeEndpointSpecHash(endpoint)
	require.NoError(t, err)
	require.Equal(t, []string{"b", "a"}, endpoint.Spec.Placement.DeviceIDs())

	selection.DeviceSelector[0].IDs = []string{"a", "b"}
	reordered, err := computeEndpointSpecHash(endpoint)
	require.NoError(t, err)
	require.Equal(t, initial, reordered)

	selection.DeviceSelector[0].IDs = []string{"a", "c"}
	changed, err := computeEndpointSpecHash(endpoint)
	require.NoError(t, err)
	require.NotEqual(t, initial, changed)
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
