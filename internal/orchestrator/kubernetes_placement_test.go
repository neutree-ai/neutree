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
		"node.neutree.ai/team": "blue", plugin.NvidiaGPUKubernetesNodeSelectorKey: "Tesla-T4", plugin.NvidiaGPUVirtualizationLabelKey: "true",
	}, selector)
	_, hasScheduler, err := unstructured.NestedString(template, "spec", "schedulerName")
	require.NoError(t, err)
	require.False(t, hasScheduler)
	affinity, _, err := unstructured.NestedMap(template, "spec", "affinity")
	require.NoError(t, err)
	require.NotContains(t, affinity, "nodeAffinity")
	require.Contains(t, affinity, "podAntiAffinity")
}

func TestPodTemplateResourceFields(t *testing.T) {
	const customTemplate = `apiVersion: apps/v1
kind: Deployment
metadata:
  name: chat
  namespace: serving
spec:
  template:
    metadata:
      annotations:
        owner: team
        retained: original
    spec:
      nodeSelector:
        node.neutree.ai/zone: west
        rack: rack-a`

	for _, test := range []struct {
		name        string
		selector    map[string]string
		annotations map[string]string
		conflict    string
	}{
		{
			name:        "merge static fields without template variables",
			selector:    map[string]string{"node.neutree.ai/zone": "west", "on": "true", "pool": ""},
			annotations: map[string]string{"owner": "team", "example.com/code": "001"},
		},
		{
			name:     "selector conflicts with template",
			selector: map[string]string{"node.neutree.ai/zone": "east"},
			conflict: "zone",
		},
		{
			name:        "annotation conflicts with template",
			annotations: map[string]string{"owner": "other"},
			conflict:    "owner",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			variables := DeploymentManifestVariables{
				Namespace: "serving", EndpointName: "chat",
				NodeSelector: test.selector, Annotations: test.annotations,
			}
			objects, err := buildDeploymentObjects(customTemplate, variables)
			if test.conflict != "" {
				require.ErrorContains(t, err, test.conflict)
				require.NotContains(t, err.Error(), "node.neutree.ai/")
				return
			}

			require.NoError(t, err)
			pod, _, err := unstructured.NestedMap(objects.Items[0].Object, "spec", "template")
			require.NoError(t, err)
			selector, _, err := unstructured.NestedStringMap(pod, "spec", "nodeSelector")
			require.NoError(t, err)
			require.Equal(t, map[string]string{"node.neutree.ai/zone": "west", "rack": "rack-a", "on": "true", "pool": ""}, selector)
			annotations, _, err := unstructured.NestedStringMap(pod, "metadata", "annotations")
			require.NoError(t, err)
			require.Equal(t, map[string]string{"owner": "team", "retained": "original", "example.com/code": "001"}, annotations)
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
