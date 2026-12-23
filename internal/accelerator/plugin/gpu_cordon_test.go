package plugin

import (
	"context"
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
	cluster := &v1.Cluster{ID: 1, Spec: &v1.ClusterSpec{Config: &v1.ClusterConfig{}}}
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.URL.Path != "/api/v1/namespaces/"+util.ClusterNamespace(cluster)+"/services/https:hami-scheduler:http/proxy/device-cordons" {
			http.NotFound(writer, request)
			return
		}
		writer.Header().Set("Content-Type", "application/json")
		_, _ = writer.Write([]byte(`{"worker":{"uid":"uid-1","devices":["GPU-a","GPU-b"],"cordon":"GPU-a, GPU-b "}}`))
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
	state, err := provider.DeviceStatus(context.Background(), cluster)
	require.NoError(t, err)
	require.Equal(t, accelerator.NodeDeviceStatus{UID: "uid-1", Devices: []string{"GPU-a", "GPU-b"}, Disabled: []string{"GPU-a", "GPU-b"}}, state["worker"])
	_, managed := provider.ConfiguredDeviceCordons(map[string]string{NvidiaGPUVirtualizationLabelKey: "false"}, nil)
	require.False(t, managed)
}
