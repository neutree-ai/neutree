package plugin

import (
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"

	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/internal/util"
	"github.com/neutree-ai/neutree/pkg/accelerator"
)

func TestDeviceCordonSchedulerSnapshot(t *testing.T) {
	cluster := &v1.Cluster{ID: 1, Metadata: &v1.Metadata{}, Spec: &v1.ClusterSpec{Config: &v1.ClusterConfig{},
		AcceleratorVirtualization: &v1.AcceleratorVirtualizationSpec{Enabled: true}}}
	var cachedReads int
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("Content-Type", "application/json")
		if request.URL.Path == "/api/v1/nodes" && request.URL.Query().Get("labelSelector") == NvidiaGPUVirtualizationLabelKey+"=true" {
			_, _ = writer.Write([]byte(`{"kind":"NodeList","apiVersion":"v1","items":[
				{"metadata":{"name":"worker","uid":"uid-1","annotations":{"hami.io/device-cordon":"GPU-a"}}},
				{"metadata":{"name":"replaced","uid":"new"}}]}`))
			return
		}
		if request.URL.Path != "/api/v1/namespaces/"+util.ClusterNamespace(cluster)+"/services/https:hami-scheduler:http/proxy/device-cordons" {
			http.NotFound(writer, request)
			return
		}
		cachedReads++
		_, _ = writer.Write([]byte(`{"worker":{"uid":"uid-1","devices":["GPU-a","GPU-b"],"cordon":"GPU-a, GPU-b "},
			"replaced":{"uid":"old","devices":["GPU-c"],"cordon":"GPU-c"},"unmanaged":{"uid":"other","devices":["GPU-d"]}}`))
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
	cluster.Spec.Config.KubernetesConfig = &v1.KubernetesClusterConfig{Kubeconfig: base64.StdEncoding.EncodeToString([]byte(config))}
	provider := &GPUAcceleratorPlugin{}
	state, err := provider.DeviceStatus(t.Context(), cluster)
	require.NoError(t, err)
	require.Equal(t, accelerator.NodeDeviceStatus{Configured: []string{"GPU-a"}, Devices: []string{"GPU-a", "GPU-b"}, Disabled: []string{"GPU-a", "GPU-b"}}, state["worker"])
	require.Contains(t, state, "replaced")
	require.Empty(t, state["replaced"].Devices)
	require.NotContains(t, state, "unmanaged")
	require.Equal(t, 1, cachedReads)

	cluster.Spec.AcceleratorVirtualization.Enabled = false
	state, err = provider.DeviceStatus(t.Context(), cluster)
	require.NoError(t, err)
	require.Equal(t, accelerator.NodeDeviceStatus{Configured: []string{"GPU-a"}}, state["worker"])
	cluster.Spec.AcceleratorVirtualization.Enabled = true
	cluster.Metadata.DeletionTimestamp = "2026-12-23T12:00:00Z"
	state, err = provider.DeviceStatus(t.Context(), cluster)
	require.NoError(t, err)
	require.Equal(t, accelerator.NodeDeviceStatus{Configured: []string{"GPU-a"}}, state["worker"])
	require.Equal(t, 1, cachedReads)
}
