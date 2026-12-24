package plugin

import (
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"

	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/pkg/accelerator"
)

func TestDeviceStatusReadsOnlyManagedNodeAnnotations(t *testing.T) {
	cluster := &v1.Cluster{ID: 1, Metadata: &v1.Metadata{}, Spec: &v1.ClusterSpec{Config: &v1.ClusterConfig{},
		AcceleratorVirtualization: &v1.AcceleratorVirtualizationSpec{Enabled: true}}}
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("Content-Type", "application/json")
		if request.URL.Path == "/api/v1/nodes" && request.URL.Query().Get("labelSelector") == NvidiaGPUVirtualizationLabelKey+"=true" {
			_, _ = writer.Write([]byte(`{"kind":"NodeList","apiVersion":"v1","items":[
				{"metadata":{"name":"worker","labels":{"nvidia.com/gpu.present":"true"},"annotations":{
					"neutree.ai/accelerator-devices":"[{\"uuid\":\"GPU-a\"},{\"id\":\"GPU-b\"}]",
					"hami.io/device-cordon":"  GPU-b, "}}},
				{"metadata":{"name":"empty","labels":{"nvidia.com/gpu.present":"true"}}}]}`))
			return
		}
		t.Errorf("unexpected request %s", request.URL)
		http.NotFound(writer, request)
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
	require.Equal(t, accelerator.NodeDeviceStatus{Devices: []string{"GPU-a", "GPU-b"}, Disabled: []string{"GPU-b"}}, state["worker"])
	require.Contains(t, state, "empty")
	require.Empty(t, state["empty"].Disabled)

	cluster.Spec.AcceleratorVirtualization.Enabled = false
	state, err = provider.DeviceStatus(t.Context(), cluster)
	require.NoError(t, err)
	require.Equal(t, accelerator.NodeDeviceStatus{Disabled: []string{"GPU-b"}}, state["worker"])
	cluster.Spec.AcceleratorVirtualization.Enabled = true
	cluster.Metadata.DeletionTimestamp = "2026-12-23T12:00:00Z"
	state, err = provider.DeviceStatus(t.Context(), cluster)
	require.NoError(t, err)
	require.Equal(t, accelerator.NodeDeviceStatus{Disabled: []string{"GPU-b"}}, state["worker"])
}
