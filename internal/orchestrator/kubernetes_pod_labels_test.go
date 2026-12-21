package orchestrator

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"

	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/internal/util"
)

func TestApplyPodTemplateLabels(t *testing.T) {
	obj := &unstructured.Unstructured{Object: map[string]interface{}{}}
	require.NoError(t, unstructured.SetNestedStringMap(obj.Object, map[string]string{
		"app": "inference", "tier": "old",
	}, "spec", "template", "metadata", "labels"))

	require.NoError(t, applyPodTemplateLabels(obj, map[string]string{"tier": "new", "example.com/group": "batch"}))
	labels, _, err := unstructured.NestedStringMap(obj.Object, "spec", "template", "metadata", "labels")
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"app": "inference", "tier": "new", "example.com/group": "batch"}, labels)
}

func TestConfigureEndpointPodLabels(t *testing.T) {
	cases := []struct {
		name            string
		virtualization  *v1.AcceleratorVirtualizationSpec
		acceleratorType string
		containerIndex  int
		initContainer   bool
		resourceField   string
		resourceName    string
		resourceClaim   bool
		wantBypass      bool
	}{
		{name: "CPU with virtualization enabled", virtualization: &v1.AcceleratorVirtualizationSpec{Enabled: true}, wantBypass: true},
		{name: "CPU without virtualization configuration"},
		{name: "CPU with virtualization disabled", virtualization: &v1.AcceleratorVirtualizationSpec{Enabled: false}},
		{name: "accelerator endpoint", virtualization: &v1.AcceleratorVirtualizationSpec{Enabled: true}, acceleratorType: "nvidia_gpu"},
		{
			name: "device request in custom template", virtualization: &v1.AcceleratorVirtualizationSpec{Enabled: true},
			resourceField: "requests", resourceName: "nvidia.com/gpu",
		},
		{
			name: "device limit in sidecar", virtualization: &v1.AcceleratorVirtualizationSpec{Enabled: true},
			containerIndex: 1, resourceField: "limits", resourceName: "example.com/device",
		},
		{
			name: "device request in init container", virtualization: &v1.AcceleratorVirtualizationSpec{Enabled: true},
			initContainer: true, resourceField: "requests", resourceName: "nvidia.com/gpumem",
		},
		{
			name: "hugepages are CPU resources", virtualization: &v1.AcceleratorVirtualizationSpec{Enabled: true},
			resourceField: "limits", resourceName: "hugepages-2Mi", wantBypass: true,
		},
		{
			name: "device claim in custom template", virtualization: &v1.AcceleratorVirtualizationSpec{Enabled: true}, resourceClaim: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cluster := &v1.Cluster{
				Metadata: &v1.Metadata{Name: "test-cluster", Workspace: "default"},
				Spec:     &v1.ClusterSpec{AcceleratorVirtualization: tc.virtualization},
			}
			endpoint := &v1.Endpoint{
				Metadata: &v1.Metadata{Name: "test-endpoint"},
				Spec:     &v1.EndpointSpec{Resources: &v1.ResourceSpec{}},
			}
			if tc.acceleratorType != "" {
				endpoint.Spec.Resources.SetAcceleratorType(tc.acceleratorType)
			}
			deployment := &appsv1.Deployment{
				ObjectMeta: metav1.ObjectMeta{Name: endpoint.Metadata.Name, Namespace: util.ClusterNamespace(cluster)},
				Spec: appsv1.DeploymentSpec{
					Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"endpoint": endpoint.Metadata.Name}},
					Template: corev1.PodTemplateSpec{
						ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"endpoint": endpoint.Metadata.Name}},
						Spec: corev1.PodSpec{
							Containers:     []corev1.Container{{Name: "engine"}, {Name: "sidecar"}},
							InitContainers: []corev1.Container{{Name: "model-downloader"}},
						},
					},
				},
			}
			if tc.resourceClaim {
				claimName := "device-claim"
				deployment.Spec.Template.Spec.ResourceClaims = []corev1.PodResourceClaim{{Name: "device", ResourceClaimName: &claimName}}
			}
			obj, err := runtime.DefaultUnstructuredConverter.ToUnstructured(deployment)
			require.NoError(t, err)
			obj["apiVersion"] = "apps/v1"
			obj["kind"] = deploymentKind
			containerField := "containers"
			if tc.initContainer {
				containerField = "initContainers"
			}
			if tc.resourceName != "" {
				containers, _, err := unstructured.NestedSlice(obj, "spec", "template", "spec", containerField)
				require.NoError(t, err)
				container, ok := containers[tc.containerIndex].(map[string]interface{})
				require.True(t, ok)
				quantity := "1"
				if tc.resourceName == "hugepages-2Mi" {
					quantity = "2Mi"
				}
				require.NoError(t, unstructured.SetNestedField(container, quantity, "resources", tc.resourceField, tc.resourceName))
				require.NoError(t, unstructured.SetNestedSlice(obj, containers, "spec", "template", "spec", containerField))
			}
			objects := &unstructured.UnstructuredList{Items: []unstructured.Unstructured{{Object: obj}}}
			otherDeployment := objects.Items[0].DeepCopy()
			otherDeployment.SetName("another-endpoint")
			objects.Items = append(objects.Items, *otherDeployment)
			before := objects.DeepCopy()
			require.NoError(t, configureEndpointPodLabels(objects, endpoint, cluster))
			if tc.wantBypass {
				labels, _, err := unstructured.NestedStringMap(objects.Items[0].Object, "spec", "template", "metadata", "labels")
				require.NoError(t, err)
				assert.Equal(t, "ignore", labels["hami.io/webhook"])
				unstructured.RemoveNestedField(objects.Items[0].Object, "spec", "template", "metadata", "labels", "hami.io/webhook")
			}
			assert.Equal(t, before, objects, "only the CPU Pod template webhook label may change")
		})
	}
}

func TestCPUWebhookBypassWithEmbeddedTemplate(t *testing.T) {
	cluster := &v1.Cluster{
		Metadata: &v1.Metadata{Name: "test-cluster", Workspace: "default"},
		Spec:     &v1.ClusterSpec{AcceleratorVirtualization: &v1.AcceleratorVirtualizationSpec{Enabled: true}},
	}
	endpoint := &v1.Endpoint{
		Metadata: &v1.Metadata{Name: "test-endpoint"},
		Spec:     &v1.EndpointSpec{Resources: &v1.ResourceSpec{}},
	}
	data := newDeploymentManifestVariables()
	data.EndpointName = endpoint.Metadata.Name
	data.Namespace = util.ClusterNamespace(cluster)
	data.ClusterName = cluster.Metadata.Name
	data.Workspace = cluster.Metadata.Workspace
	data.EngineName = "llama-cpp"
	data.EngineVersion = "v0.3.7"
	data.ImagePrefix = "registry.example.com"
	data.ImageRepo = "llama-cpp"
	data.ImageTag = "v0.3.7"
	data.NeutreeVersion = "v1.3.0"
	data.RoutingLogic = "roundrobin"
	data.Replicas = 1
	data.Resources = map[string]string{"cpu": "1", "memory": "1Gi", "ephemeral-storage": "1Gi"}
	tmpl := realEmbeddedTemplate(t, "llama-cpp-v0.3.7-p2")

	cases := []struct {
		name string
		gpu  bool
	}{{name: "CPU"}, {name: "GPU", gpu: true}}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Each render starts from the template, so a previous CPU bypass cannot leak into a GPU update.
			vars := data
			ep := &v1.Endpoint{Metadata: endpoint.Metadata, Spec: &v1.EndpointSpec{Resources: &v1.ResourceSpec{}}}
			if tc.gpu {
				vars.Resources = map[string]string{"cpu": "1", "memory": "1Gi", "nvidia.com/gpu": "1"}
				ep.Spec.Resources.SetAcceleratorType("nvidia_gpu")
			}
			objects, err := buildDeploymentObjects(tmpl, vars)
			require.NoError(t, err)
			require.NoError(t, configureEndpointPodLabels(objects, ep, cluster))
			labels, _, err := unstructured.NestedStringMap(objects.Items[0].Object, "spec", "template", "metadata", "labels")
			require.NoError(t, err)
			if tc.gpu {
				assert.NotContains(t, labels, "hami.io/webhook")
			} else {
				assert.Equal(t, "ignore", labels["hami.io/webhook"])
			}
		})
	}
}
