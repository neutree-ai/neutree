package hami

import (
	"context"
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/internal/accelerator/plugin"
	"github.com/neutree-ai/neutree/internal/util"
)

func TestDeviceCordonSchedulerSnapshot(t *testing.T) {
	cluster := newTestCluster()
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		assert.Equal(t, "/api/v1/namespaces/"+util.ClusterNamespace(cluster)+"/services/https:hami-scheduler:http/proxy/device-cordons", request.URL.Path)
		writer.Header().Set("Content-Type", "application/json")
		_, _ = writer.Write([]byte(`{"worker":{"uid":"uid-1","devices":["GPU-a","GPU-b"],"cordon":"GPU-a"}}`))
	}))
	defer server.Close()
	config := fmt.Sprintf(`apiVersion: v1
kind: Config
clusters:
- name: cluster
  cluster:
    server: %s
contexts:
- name: cluster
  context:
    cluster: cluster
current-context: cluster
`, server.URL)
	cluster.Spec.Config = &v1.ClusterConfig{KubernetesConfig: &v1.KubernetesClusterConfig{Kubeconfig: base64.StdEncoding.EncodeToString([]byte(config))}}
	state, err := readDeviceCordons(context.Background(), cluster)
	require.NoError(t, err)
	require.Equal(t, schedulerNode{UID: "uid-1", Devices: []string{"GPU-a", "GPU-b"}, Cordon: "GPU-a"}, state["worker"])
}

func TestDeviceCordonProjectionAndRestore(t *testing.T) {
	ctx := context.Background()
	cluster := newTestCluster()
	cluster.Spec.Version = "v1.3.1"
	cluster.Spec.Nodes = &[]v1.ClusterNodeSpec{{Name: "worker", CordonDevices: []string{"GPU-b", "GPU-a"}}}
	node := newHAMiNode("worker", map[string]string{plugin.NvidiaGPUDiscoveryLabelKey: "true", plugin.NvidiaGPUVirtualizationLabelKey: "true"})
	node.UID = "uid-1"
	node.Annotations = map[string]string{"other": "keep"}
	cache := map[string]schedulerNode{node.Name: {UID: "uid-1", Devices: []string{"GPU-a", "GPU-b"}}}
	card := &v1.DeviceResource{UUID: "GPU-a", Health: true, Available: &v1.DeviceResourcePool{CoreUnits: 50}}
	resources := &v1.ClusterResources{NodeResources: map[string]*v1.NodeResourceStatus{"worker": {Devices: []*v1.DeviceResource{card}}}}
	writer := newHAMiFakeClient(t, node)
	require.NoError(t, syncDeviceCordons(ctx, cluster, writer, cache, resources, false))
	got := &corev1.Node{}
	require.NoError(t, writer.Get(ctx, client.ObjectKeyFromObject(node), got))
	require.Equal(t, "GPU-a,GPU-b", got.Annotations[deviceCordonAnnotation])
	require.NotNil(t, card.Usable)
	require.True(t, *card.Usable)

	cache[node.Name] = schedulerNode{UID: "uid-1", Devices: []string{"GPU-a", "GPU-b"}, Cordon: "GPU-a,GPU-b"}
	cluster.Spec.Nodes = &[]v1.ClusterNodeSpec{{Name: "worker", CordonDevices: []string{"GPU-b"}}}
	require.NoError(t, syncDeviceCordons(ctx, cluster, writer, cache, resources, false))
	require.NoError(t, writer.Get(ctx, client.ObjectKeyFromObject(node), got))
	require.Equal(t, "GPU-b", got.Annotations[deviceCordonAnnotation])
	require.False(t, *card.Usable)
	require.True(t, card.Health)
	require.EqualValues(t, 50, card.Available.CoreUnits)
	cluster.Spec.Nodes = &[]v1.ClusterNodeSpec{}
	require.NoError(t, syncDeviceCordons(ctx, cluster, writer, nil, nil, false))
	require.NoError(t, writer.Get(ctx, client.ObjectKeyFromObject(node), got))
	require.NotContains(t, got.Annotations, deviceCordonAnnotation)
	require.Equal(t, "keep", got.Annotations["other"])
}

func TestDeviceCordonScopeAndReplacement(t *testing.T) {
	ctx := context.Background()
	cluster := newTestCluster()
	cluster.Spec.Version = "v1.3.1"
	cluster.Spec.Nodes = &[]v1.ClusterNodeSpec{{Name: "worker", CordonDevices: []string{"GPU-a"}}}
	worker := newHAMiNode("worker", map[string]string{plugin.NvidiaGPUDiscoveryLabelKey: "true", plugin.NvidiaGPUVirtualizationLabelKey: "true"})
	worker.UID = "replacement"
	worker.Annotations = map[string]string{deviceCordonAnnotation: "GPU-b"}
	outside := newHAMiNode("outside", map[string]string{plugin.NvidiaGPUVirtualizationLabelKey: "false"})
	outside.Annotations = map[string]string{deviceCordonAnnotation: "GPU-c"}
	writer := newHAMiFakeClient(t, worker, outside)
	cache := map[string]schedulerNode{"worker": {UID: "old-uid", Devices: []string{"GPU-a"}}}
	require.ErrorContains(t, syncDeviceCordons(ctx, cluster, writer, cache, nil, false), "not registered")
	got := &corev1.Node{}
	require.NoError(t, writer.Get(ctx, client.ObjectKeyFromObject(worker), got))
	require.Equal(t, "GPU-b", got.Annotations[deviceCordonAnnotation])
	require.NoError(t, ClearDeviceCordons(ctx, cluster, writer))
	require.NoError(t, writer.Get(ctx, client.ObjectKeyFromObject(worker), got))
	require.NotContains(t, got.Annotations, deviceCordonAnnotation)
	require.NoError(t, writer.Get(ctx, client.ObjectKeyFromObject(outside), got))
	require.Equal(t, "GPU-c", got.Annotations[deviceCordonAnnotation])
}

func TestDeviceCordonProjectionMatchesSchedulerParsing(t *testing.T) {
	card := &v1.DeviceResource{UUID: "GPU-b"}
	unregistered := &v1.DeviceResource{UUID: "GPU-missing"}
	resources := &v1.NodeResourceStatus{Devices: []*v1.DeviceResource{card, unregistered}}
	projectDeviceCordons(resources, schedulerNode{Devices: []string{"GPU-a", "GPU-b"}, Cordon: "GPU-a, GPU-b "})
	require.NotNil(t, card.Usable)
	require.False(t, *card.Usable)
	require.Nil(t, unregistered.Usable)
}

func TestCordonExtenderImage(t *testing.T) {
	cluster := newTestCluster()
	cluster.Spec.Version = "v1.3.1"
	component := NewHAMiComponent(cluster, "neutree-system", "docker.io", "", v1.KubernetesClusterConfig{}, newHAMiFakeClient(t))
	values := component.protectedChartValues("v2.10.0")
	require.Equal(t, "v2.10.0-p2", nestedMap(t, values, "scheduler", "extender", "image")["tag"])
	require.Equal(t, "v2.10.0", nestedMap(t, values, "devicePlugin", "image")["tag"])
}
