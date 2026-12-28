package proxies

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/internal/accelerator"
	"github.com/neutree-ai/neutree/pkg/callerlookup"
	"github.com/neutree-ai/neutree/pkg/storage"
	storagemocks "github.com/neutree-ai/neutree/pkg/storage/mocks"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestEndpointPlacementRequest(t *testing.T) {
	t.Run("preserves device order and request bytes", func(t *testing.T) {
		raw := `{"spec": {"placement":{"device_selector":[{"node":"worker-b","ids":["b","a"]},{"node":"worker-a","ids":["c"]}]},"variables":{"value":9007199254740993}}}`
		ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
		ctx.Request = httptest.NewRequest(http.MethodPatch, "/endpoints", strings.NewReader(raw))
		input, validationErr := readEndpointValidationInput(ctx)
		require.Nil(t, validationErr)
		require.Equal(t, []string{"b", "a", "c"}, input.Patch.Spec.Placement.DeviceIDs())
		body, err := io.ReadAll(ctx.Request.Body)
		require.NoError(t, err)
		require.Equal(t, raw, string(body))
		require.Equal(t, input.Body, body)
	})

	for _, raw := range []string{`null`, `{}`, `{"device_selector":[]}`, `{"node_selector":null}`} {
		ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
		payload := `{"spec": {"cluster":"gpu","placement":` + raw + `,"variables":{"value":9007199254740993}}}`
		ctx.Request = httptest.NewRequest(http.MethodPatch, "/endpoints", strings.NewReader(payload))
		input, validationErr := readEndpointValidationInput(ctx)
		require.Nil(t, validationErr)
		require.True(t, input.Patch.Spec.Placement.IsZero())
		body, err := io.ReadAll(ctx.Request.Body)
		require.NoError(t, err)
		require.Equal(t, payload, string(body))
		require.Equal(t, input.Body, body)
		require.Equal(t, int64(len(body)), ctx.Request.ContentLength)
	}

	cluster := &v1.Cluster{Metadata: &v1.Metadata{Name: "ray", Workspace: "default"}, Spec: &v1.ClusterSpec{Type: v1.SSHClusterType}}
	store := &fakeClusterStorage{clusters: []v1.Cluster{*cluster}}
	spec := &v1.EndpointSpec{Cluster: "ray", Placement: &v1.Placement{NodeSelector: map[string]string{"pool": "inference"}}}
	input := &endpointValidationInput{New: &v1.Endpoint{Spec: spec}}
	validationErr := validateEndpointPlacement(store, input, nil)
	require.NotNil(t, validationErr)
	require.Contains(t, validationErr.Hint, "Kubernetes")

	spec.Resources = vgpuResources("1", "Tesla-T4", nil)
	spec.Placement.DeviceSelector = []v1.DeviceSelector{{Node: "worker", IDs: []string{"card-a"}}}
	validationErr = validateEndpointPlacement(store, input, accelerator.NewManager())
	require.NotNil(t, validationErr)
	require.Contains(t, validationErr.Hint, "cluster type")
}

func TestValidatePlacementSelectors(t *testing.T) {
	for _, raw := range []string{
		`{"node_selector":{"bad key":"pool"}}`,
		`{"device_selector":[{"node":"node-a"}]}`,
		`{"device_selector":[{"node":"node-a","ids":["a","a"]}]}`,
		`{"device_selector":[{"node":"node-a","ids":["a"]},{"node":"node-b","ids":["a"]}]}`,
		`{"device_selector":[{"node":"node-a","ids":["a"]},{"node":"node-a","ids":["b"]}]}`,
	} {
		var placement v1.Placement
		require.NoError(t, json.Unmarshal([]byte(raw), &placement))
		require.Error(t, validatePlacementSelectors(&placement), raw)
	}
}

func TestSelectedDeviceIdentity(t *testing.T) {
	inventory := &v1.ClusterResources{NodeResources: map[string]*v1.NodeResourceStatus{
		"worker-a": {Devices: []*v1.DeviceResource{{UUID: "first", Product: "Tesla-T4"}}},
		"worker-b": {Devices: []*v1.DeviceResource{{UUID: "second", Product: "Tesla-T4"}}},
	}}
	placement := &v1.Placement{DeviceSelector: []v1.DeviceSelector{{Node: "worker-a", IDs: []string{"first"}}}}
	require.NoError(t, validateDeviceReferences(inventory, placement, "Tesla-T4"))
	require.ErrorContains(t, validateDeviceReferences(inventory, placement, "L20"), "no L20")
	placement.DeviceSelector[0].Node = "worker-b"
	require.ErrorContains(t, validateDeviceReferences(inventory, placement, "Tesla-T4"), "worker-b")

	placement.DeviceSelector[0].Node = "missing"
	require.ErrorContains(t, validateDeviceReferences(inventory, placement, "Tesla-T4"), "inventory")
}

func TestEndpointPlacementAdmission(t *testing.T) {
	id := "GPU-11111111-1111-1111-1111-111111111111"
	cluster := clusterWithNVIDIAGPUProduct("Tesla-T4", 16384, []*v1.DeviceResource{healthyDevice(id, "Tesla-T4", 16384, 100)})
	cluster.Status.ResourceInfo.NodeResources["node-0"].Labels = map[string]string{"pool": "inference"}
	markClusterVGPUReady(cluster, "cluster-a", "team-a")
	cluster.Status.Version = "v1.3.0"
	store := &fakeClusterStorage{clusters: []v1.Cluster{*cluster}}
	endpoint := endpointWithVGPU("cluster-a", "team-a")
	endpoint.Spec.Engine = &v1.EndpointEngineSpec{Engine: testEngineName, Version: testEngineVersion}
	count := 1
	endpoint.Spec.Replicas.Num = &count
	endpoint.Spec.Placement = &v1.Placement{
		NodeSelector:   map[string]string{"pool": "inference"},
		DeviceSelector: []v1.DeviceSelector{{Node: "node-0", IDs: []string{id}}},
	}
	body, err := json.Marshal(endpoint)
	require.NoError(t, err)
	store.clusters[0].Status.Version = "v1.3.0-rc.1"
	rejected, forwarded := runEndpointVGPUValidationWithHandler(http.MethodPost, string(body), store)
	require.Equal(t, http.StatusBadRequest, rejected.Code)
	require.Contains(t, rejected.Body.String(), "v1.3.0")
	require.False(t, forwarded)
	store.clusters[0].Status.Version = "v1.3.0"
	count = 10
	body, err = json.Marshal(endpoint)
	require.NoError(t, err)
	response, called := runEndpointVGPUValidationWithHandler(http.MethodPost, string(body), store)
	require.Equal(t, http.StatusNoContent, response.Code, response.Body.String())
	require.True(t, called)

	disabled := true
	cluster.Status.ResourceInfo.NodeResources["node-0"].Devices[0].Unschedulable = &disabled
	cluster.Spec.Nodes = []v1.ClusterNodeSpec{{Name: "node-0", CordonDevices: []string{id}}}
	response, called = runEndpointVGPUValidationWithHandler(http.MethodPost, string(body), store)
	require.Equal(t, http.StatusNoContent, response.Code, response.Body.String())
	require.True(t, called)

	second := "GPU-22222222-2222-2222-2222-222222222222"
	endpoint.Spec.Placement.DeviceSelector[0].IDs = []string{second, id}
	store.endpoints = []v1.Endpoint{*endpoint}
	cluster.Status.ResourceInfo.NodeResources = nil
	replace := func(replicas int, ids ...string) (*httptest.ResponseRecorder, bool) {
		spec := *endpoint.Spec
		spec.Replicas.Num = &replicas
		spec.Env = map[string]string{"LANG": "C"}
		spec.Placement = &v1.Placement{
			NodeSelector:   endpoint.Spec.Placement.NodeSelector,
			DeviceSelector: []v1.DeviceSelector{{Node: "node-0", IDs: ids}},
		}
		body, err := json.Marshal(&v1.Endpoint{Spec: &spec})
		require.NoError(t, err)
		return runEndpointVGPUValidationWithPath(http.MethodPatch, "/endpoints?id=eq.1", string(body), store)
	}
	response, called = replace(2, id, second)
	require.Equal(t, http.StatusBadRequest, response.Code)
	require.False(t, called)
	require.Contains(t, response.Body.String(), "inventory")

	response, called = replace(0, id, second)
	require.Equal(t, http.StatusNoContent, response.Code, response.Body.String())
	require.True(t, called)
	count = 0
	response, called = replace(0, id)
	require.Equal(t, http.StatusBadRequest, response.Code)
	require.False(t, called)
	require.Contains(t, response.Body.String(), "inventory")
	response, called = replace(1, id, second)
	require.Equal(t, http.StatusNoContent, response.Code, response.Body.String())
	require.True(t, called)
	response, called = replace(1, id)
	require.Equal(t, http.StatusBadRequest, response.Code)
	require.False(t, called)
	require.Contains(t, response.Body.String(), "inventory")
}

func TestEndpointLabelPlacementWithoutInventory(t *testing.T) {
	cluster := v1.Cluster{
		Metadata: &v1.Metadata{Name: "cluster-a", Workspace: "team-a"},
		Spec:     &v1.ClusterSpec{Type: v1.KubernetesClusterType},
	}
	store := &fakeClusterStorage{clusters: []v1.Cluster{cluster}}
	endpoint := endpointWithVGPU("cluster-a", "team-a")
	endpoint.Spec.Resources = nil
	endpoint.Spec.Placement = &v1.Placement{NodeSelector: map[string]string{"pool": "inference"}}
	paused := *endpoint.Spec
	zero := 0
	paused.Replicas.Num = &zero
	input := &endpointValidationInput{Current: endpoint, New: &v1.Endpoint{Spec: &paused}}
	require.Nil(t, validateEndpointPlacement(store, input, nil))
	input.Current, input.New = input.New, input.Current
	require.Nil(t, validateEndpointPlacement(store, input, nil))
	require.Zero(t, store.listCalls)

	input.Current = nil
	err := validateEndpointPlacement(store, input, nil)
	require.NotNil(t, err)
	require.Contains(t, err.Hint, "inventory")
}

func TestEndpointPlacementNodeLabels(t *testing.T) {
	cluster := clusterWithNVIDIAGPUProduct("Tesla-T4", 16384, nil)
	markClusterVGPUReady(cluster, "cluster-a", "team-a")
	cluster.Status.Version = "v1.3.0"
	disabled := true
	cluster.Status.ResourceInfo.NodeResources = map[string]*v1.NodeResourceStatus{
		"worker-a": {
			Labels:  map[string]string{"team": "nlp", "zone": "west"},
			Devices: []*v1.DeviceResource{{UUID: "card-a", Product: "Tesla-T4"}},
		},
		"worker-b": {
			Labels:        map[string]string{"team": "vision", "zone": "east", "dedicated": ""},
			Unschedulable: &disabled,
			Devices:       []*v1.DeviceResource{{UUID: "card-b", Product: "Tesla-T4", Unschedulable: &disabled}},
		},
	}
	store := &fakeClusterStorage{clusters: []v1.Cluster{*cluster}}
	manager := accelerator.NewManager()
	first := v1.DeviceSelector{Node: "worker-a", IDs: []string{"card-a"}}
	second := v1.DeviceSelector{Node: "worker-b", IDs: []string{"card-b"}}
	for _, test := range []struct {
		name     string
		selector map[string]string
		devices  []v1.DeviceSelector
		wantErr  string
	}{
		{
			name:     "labels must match the same node",
			selector: map[string]string{"team": "nlp", "zone": "east"},
			wantErr:  "node_selector",
		},
		{
			name:     "missing key does not match an empty value",
			selector: map[string]string{"team": "nlp", "dedicated": ""},
			wantErr:  "node_selector",
		},
		{
			name:     "labels match a cordoned node",
			selector: map[string]string{"team": "vision", "dedicated": ""},
		},
		{
			name:     "matching node is outside the device pool",
			selector: map[string]string{"team": "vision"},
			devices:  []v1.DeviceSelector{first},
			wantErr:  "node_selector",
		},
		{
			name:     "one matching device node suffices even when cordoned",
			selector: map[string]string{"team": "vision", "zone": "east"},
			devices:  []v1.DeviceSelector{first, second},
		},
		{
			name:     "a match does not bypass remaining device checks",
			selector: map[string]string{"team": "nlp"},
			devices:  []v1.DeviceSelector{first, {Node: "worker-b", IDs: []string{"missing"}}},
			wantErr:  "missing",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			endpoint := endpointWithVGPU("cluster-a", "team-a")
			endpoint.Spec.Resources = nil
			if len(test.devices) > 0 {
				endpoint.Spec.Resources = vgpuResources("1", "Tesla-T4", nil)
			}
			endpoint.Spec.Placement = &v1.Placement{NodeSelector: test.selector, DeviceSelector: test.devices}
			err := validateEndpointPlacement(store, &endpointValidationInput{New: endpoint}, manager)
			if test.wantErr == "" {
				require.Nil(t, err)
				return
			}

			require.NotNil(t, err)
			require.Contains(t, err.Hint, test.wantErr)
		})
	}
}

func TestWholeDevicePlacementAdmission(t *testing.T) {
	cluster := clusterWithNVIDIAGPUProduct("Tesla-T4", 16384, []*v1.DeviceResource{healthyDevice("card-a", "Tesla-T4", 16384, 100)})
	markClusterVGPUReady(cluster, "cluster-a", "team-a")
	cluster.Status.Version = "v1.3.0"
	cluster.Status.ComponentStatus = nil
	store := &fakeClusterStorage{clusters: []v1.Cluster{*cluster}}
	endpoint := endpointWithVGPU("cluster-a", "team-a")
	endpoint.Spec.Resources = vgpuResources("1", "Tesla-T4", nil)
	endpoint.Spec.Placement = &v1.Placement{DeviceSelector: []v1.DeviceSelector{{Node: "node-0", IDs: []string{"card-a"}}}}
	input := &endpointValidationInput{New: endpoint}
	manager := accelerator.NewManager()
	require.Nil(t, validateEndpointPlacement(store, input, manager))

	endpoint.Spec.Placement.DeviceSelector[0].Node = "not a node"
	validationErr := validateEndpointPlacement(store, input, manager)
	require.NotNil(t, validationErr)
	require.Contains(t, validationErr.Hint, "inventory")
	endpoint.Spec.Placement.DeviceSelector[0].Node = "node-0"

	paused := 0
	endpoint.Spec.Replicas.Num = &paused
	endpoint.Spec.Resources.Accelerator[v1.AcceleratorVirtualizationMemoryMiBKey] = "4096"
	require.Nil(t, validateEndpointPlacement(store, input, manager))

	cluster.Spec.AcceleratorVirtualization.Enabled = false
	require.NotNil(t, validateEndpointPlacement(store, input, manager))
}

func TestValidateEndpointVGPUResourceShape(t *testing.T) {
	t.Run("allows non vGPU endpoint resources", func(t *testing.T) {
		resources := vgpuResources("1", "Tesla-T4", nil)

		err := validateEndpointVGPUResourceShape(resources)

		assert.Nil(t, err)
	})

	t.Run("allows raw accelerator keys without virtualization fields", func(t *testing.T) {
		gpu := "1"
		resources := &v1.ResourceSpec{
			GPU: &gpu,
			Accelerator: map[string]string{
				v1.AcceleratorTypeKey:    string(v1.AcceleratorTypeNVIDIAGPU),
				v1.AcceleratorProductKey: "Tesla-T4",
				"nvidia.com/gpucores":    "50",
			},
		}

		err := validateEndpointVGPUResourceShape(resources)

		assert.Nil(t, err)
	})

	t.Run("rejects unsupported memory percent", func(t *testing.T) {
		resources := vgpuResources("1", "Tesla-T4", map[string]string{
			v1.AcceleratorVirtualizationMemoryPercentKey: "50",
			v1.AcceleratorVirtualizationCorePercentKey:   "50",
		})

		err := validateEndpointVGPUResourceShape(resources)

		assert.NotNil(t, err)
		assert.Equal(t, "10219", err.Code)
		assert.Contains(t, err.Hint, "virtualization.memory_mib")
	})

	t.Run("rejects memory percent even when memory mib is set", func(t *testing.T) {
		resources := vgpuResources("1", "Tesla-T4", map[string]string{
			v1.AcceleratorVirtualizationMemoryMiBKey:     "8192",
			v1.AcceleratorVirtualizationMemoryPercentKey: "50",
			v1.AcceleratorVirtualizationCorePercentKey:   "50",
		})

		err := validateEndpointVGPUResourceShape(resources)

		assert.NotNil(t, err)
		assert.Equal(t, "10219", err.Code)
	})

	t.Run("rejects missing vGPU memory mib", func(t *testing.T) {
		resources := vgpuResources("1", "Tesla-T4", map[string]string{
			v1.AcceleratorVirtualizationCorePercentKey: "50",
		})

		err := validateEndpointVGPUResourceShape(resources)

		assert.NotNil(t, err)
		assert.Equal(t, "10216", err.Code)
		assert.Contains(t, err.Hint, "virtualization.memory_mib")
	})

	t.Run("rejects invalid vGPU numeric resources", func(t *testing.T) {
		resources := vgpuResources("1", "Tesla-T4", map[string]string{
			v1.AcceleratorVirtualizationMemoryMiBKey:   "8192",
			v1.AcceleratorVirtualizationCorePercentKey: "101",
		})

		err := validateEndpointVGPUResourceShape(resources)

		assert.NotNil(t, err)
		assert.Equal(t, "10216", err.Code)
		assert.Contains(t, err.Hint, "virtualization.core_percent")
	})

	t.Run("rejects fractional vGPU memory resource", func(t *testing.T) {
		resources := vgpuResources("1", "Tesla-T4", map[string]string{
			v1.AcceleratorVirtualizationMemoryMiBKey:   "8192.5",
			v1.AcceleratorVirtualizationCorePercentKey: "50",
		})

		err := validateEndpointVGPUResourceShape(resources)

		assert.NotNil(t, err)
		assert.Equal(t, "10216", err.Code)
		assert.Contains(t, err.Hint, "virtualization.memory_mib")
		assert.Contains(t, err.Hint, "positive integer")
	})

	t.Run("rejects fractional vGPU core resource", func(t *testing.T) {
		resources := vgpuResources("1", "Tesla-T4", map[string]string{
			v1.AcceleratorVirtualizationMemoryMiBKey:   "8192",
			v1.AcceleratorVirtualizationCorePercentKey: "50.5",
		})

		err := validateEndpointVGPUResourceShape(resources)

		assert.NotNil(t, err)
		assert.Equal(t, "10216", err.Code)
		assert.Contains(t, err.Hint, "virtualization.core_percent")
		assert.Contains(t, err.Hint, "between 1 and 100")
	})

	t.Run("rejects negative vGPU core resource", func(t *testing.T) {
		resources := vgpuResources("1", "Tesla-T4", map[string]string{
			v1.AcceleratorVirtualizationMemoryMiBKey:   "8192",
			v1.AcceleratorVirtualizationCorePercentKey: "-1",
		})

		err := validateEndpointVGPUResourceShape(resources)

		if assert.NotNil(t, err) {
			assert.Equal(t, "10216", err.Code)
			assert.Contains(t, err.Hint, "virtualization.core_percent")
			assert.Contains(t, err.Hint, "between 1 and 100")
		}
	})

	t.Run("rejects zero vGPU core resource", func(t *testing.T) {
		resources := vgpuResources("1", "Tesla-T4", map[string]string{
			v1.AcceleratorVirtualizationMemoryMiBKey:   "8192",
			v1.AcceleratorVirtualizationCorePercentKey: "0",
		})

		err := validateEndpointVGPUResourceShape(resources)

		if assert.NotNil(t, err) {
			assert.Equal(t, "10216", err.Code)
			assert.Contains(t, err.Hint, "virtualization.core_percent")
			assert.Contains(t, err.Hint, "between 1 and 100")
		}
	})

	for _, corePercent := range []string{"1", "100"} {
		corePercent := corePercent
		t.Run("allows vGPU core resource "+corePercent, func(t *testing.T) {
			resources := vgpuResources("1", "Tesla-T4", map[string]string{
				v1.AcceleratorVirtualizationMemoryMiBKey:   "8192",
				v1.AcceleratorVirtualizationCorePercentKey: corePercent,
			})

			err := validateEndpointVGPUResourceShape(resources)

			assert.Nil(t, err)
		})
	}

	t.Run("allows omitted vGPU core resource", func(t *testing.T) {
		resources := vgpuResources("1", "Tesla-T4", map[string]string{
			v1.AcceleratorVirtualizationMemoryMiBKey: "8192",
		})

		err := validateEndpointVGPUResourceShape(resources)

		assert.Nil(t, err)
	})

	t.Run("allows vGPU endpoint resource shape without cluster availability lookup", func(t *testing.T) {
		resources := vgpuResources("1", "Tesla-T4", map[string]string{
			v1.AcceleratorVirtualizationMemoryMiBKey:   "8192",
			v1.AcceleratorVirtualizationCorePercentKey: "50",
		})

		err := validateEndpointVGPUResourceShape(resources)

		assert.Nil(t, err)
	})

	t.Run("allows a custom accelerator type", func(t *testing.T) {
		resources := virtualizationResources("custom_accelerator", "1", "example-product", map[string]string{
			v1.AcceleratorVirtualizationMemoryMiBKey:   "32768",
			v1.AcceleratorVirtualizationCorePercentKey: "50",
		})

		err := validateEndpointVGPUResourceShape(resources)

		assert.Nil(t, err)
	})
}

func TestValidateEndpointVGPUMemorySpec(t *testing.T) {
	t.Run("rejects a known maximum for the requested accelerator type", func(t *testing.T) {
		acceleratorType := v1.AcceleratorType("custom_accelerator")
		product := "example-product"
		cluster := clusterWithAcceleratorProduct(acceleratorType, product, 32768, nil)
		resources := virtualizationResources(string(acceleratorType), "1", product, map[string]string{
			v1.AcceleratorVirtualizationMemoryMiBKey: "32769",
		})

		err := validateEndpointVGPUMemorySpec(resources, cluster)

		if assert.NotNil(t, err) {
			assert.Equal(t, "10216", err.Code)
			assert.Contains(t, err.Hint, "physical accelerator memory_mib 32768")
			assert.NotContains(t, err.Hint, "physical GPU")
		}
	})

	t.Run("does not use metadata from another accelerator type", func(t *testing.T) {
		product := "shared-product-name"
		cluster := clusterWithAcceleratorProduct(v1.AcceleratorTypeNVIDIAGPU, product, 1024, nil)
		resources := virtualizationResources("custom_accelerator", "1", product, map[string]string{
			v1.AcceleratorVirtualizationMemoryMiBKey: "2048",
		})

		err := validateEndpointVGPUMemorySpec(resources, cluster)

		assert.Nil(t, err)
	})

	t.Run("allows an unknown physical memory maximum", func(t *testing.T) {
		resources := virtualizationResources("custom_accelerator", "1", "unknown-product", map[string]string{
			v1.AcceleratorVirtualizationMemoryMiBKey: "32768",
		})

		err := validateEndpointVGPUMemorySpec(resources, clusterWithoutNVIDIAGPUProducts())

		assert.Nil(t, err)
	})

	t.Run("allows a zero physical memory maximum", func(t *testing.T) {
		acceleratorType := v1.AcceleratorType("custom_accelerator")
		product := "example-product"
		cluster := clusterWithAcceleratorProduct(acceleratorType, product, 0, nil)
		resources := virtualizationResources(string(acceleratorType), "1", product, map[string]string{
			v1.AcceleratorVirtualizationMemoryMiBKey: "32768",
		})

		err := validateEndpointVGPUMemorySpec(resources, cluster)

		assert.Nil(t, err)
	})
}

func TestEndpointVGPUValidationAllowsPostWithoutCapacityPrecheck(t *testing.T) {
	cluster := clusterWithNVIDIAGPUProduct("Tesla-T4", 16384, []*v1.DeviceResource{
		healthyDevice("gpu-0", "Tesla-T4", 1024, 100),
	})
	markClusterVGPUReady(cluster, "cluster-a", "team-a")
	clusterStorage := &fakeClusterStorage{
		clusters: []v1.Cluster{*cluster},
	}
	body := `{
		"metadata": {"name": "endpoint", "workspace": "team-a"},
		"spec": {
			"cluster": "cluster-a",
			"engine": {"engine": "vllm", "version": "v0.1"},
			"resources": {
				"gpu": "1",
				"accelerator": {
					"type": "nvidia_gpu",
					"product": "Tesla-T4",
					"virtualization.memory_mib": "4096",
					"virtualization.core_percent": "50"
				}
			}
		}
	}`

	recorder, handlerCalled := runEndpointVGPUValidationWithHandler(http.MethodPost, body, clusterStorage)

	assert.Equal(t, http.StatusNoContent, recorder.Code)
	assert.True(t, handlerCalled)
}

func TestEndpointVGPUValidationAllowsCustomAcceleratorPost(t *testing.T) {
	acceleratorType := v1.AcceleratorType("custom_accelerator")
	product := "example-product"
	cluster := clusterWithAcceleratorProduct(acceleratorType, product, 65536, nil)
	markClusterVGPUReady(cluster, "cluster-a", "team-a")
	clusterStorage := &fakeClusterStorage{
		clusters: []v1.Cluster{*cluster},
	}
	body := `{
		"metadata": {"name": "endpoint", "workspace": "team-a"},
		"spec": {
			"cluster": "cluster-a",
			"engine": {"engine": "vllm", "version": "v0.1"},
			"resources": {
				"gpu": "1",
				"accelerator": {
					"type": "custom_accelerator",
					"product": "example-product",
					"virtualization.memory_mib": "32768",
					"virtualization.core_percent": "50"
				}
			}
		}
	}`

	recorder, handlerCalled := runEndpointVGPUValidationWithHandler(http.MethodPost, body, clusterStorage)

	assert.Equal(t, http.StatusNoContent, recorder.Code)
	assert.True(t, handlerCalled)
}

func TestEndpointVGPUValidationAllowsPostWhenProductMemorySpecIsMissing(t *testing.T) {
	cluster := clusterWithoutNVIDIAGPUProducts()
	markClusterVGPUReady(cluster, "cluster-a", "team-a")
	clusterStorage := &fakeClusterStorage{
		clusters: []v1.Cluster{*cluster},
	}
	body := `{
		"metadata": {"name": "endpoint", "workspace": "team-a"},
		"spec": {
			"cluster": "cluster-a",
			"engine": {"engine": "vllm", "version": "v0.1"},
			"resources": {
				"gpu": "1",
				"accelerator": {
					"type": "nvidia_gpu",
					"product": "Tesla-T4",
					"virtualization.memory_mib": "4096",
					"virtualization.core_percent": "50"
				}
			}
		}
	}`

	recorder, handlerCalled := runEndpointVGPUValidationWithHandler(http.MethodPost, body, clusterStorage)

	assert.Equal(t, http.StatusNoContent, recorder.Code)
	assert.True(t, handlerCalled)
}

func TestEndpointVGPUValidationRejectsPostWithZeroCorePercent(t *testing.T) {
	cluster := clusterWithNVIDIAGPUProduct("Tesla-T4", 16384, nil)
	markClusterVGPUReady(cluster, "cluster-a", "team-a")
	clusterStorage := &fakeClusterStorage{
		clusters: []v1.Cluster{*cluster},
	}
	body := `{
		"metadata": {"name": "endpoint", "workspace": "team-a"},
		"spec": {
			"cluster": "cluster-a",
			"engine": {"engine": "vllm", "version": "v0.1"},
			"resources": {
				"gpu": "1",
				"accelerator": {
					"type": "nvidia_gpu",
					"product": "Tesla-T4",
					"virtualization.memory_mib": "4096",
					"virtualization.core_percent": "0"
				}
			}
		}
	}`

	recorder, handlerCalled := runEndpointVGPUValidationWithHandler(http.MethodPost, body, clusterStorage)

	assert.Equal(t, http.StatusBadRequest, recorder.Code)
	assert.False(t, handlerCalled)
}

func TestEndpointVGPUValidationRejectsCorePercentUnderTemplateMode(t *testing.T) {
	cluster := clusterWithNVIDIAGPUProduct("Tesla-T4", 16384, nil)
	markClusterVGPUReady(cluster, "cluster-a", "team-a")
	cluster.Status.AcceleratorVirtualization = &v1.AcceleratorVirtualizationStatus{
		Mode: v1.AcceleratorVirtualizationModeTemplate,
		// template mode does not support compute-core shaping.
		SupportedResources: []string{v1.AcceleratorVirtualizationMemoryMiBKey},
	}
	clusterStorage := &fakeClusterStorage{
		clusters: []v1.Cluster{*cluster},
	}
	body := `{
		"metadata": {"name": "endpoint", "workspace": "team-a"},
		"spec": {
			"cluster": "cluster-a",
			"engine": {"engine": "vllm", "version": "v0.1"},
			"resources": {
				"gpu": "1",
				"accelerator": {
					"type": "nvidia_gpu",
					"product": "Tesla-T4",
					"virtualization.memory_mib": "4096",
					"virtualization.core_percent": "50"
				}
			}
		}
	}`

	recorder, handlerCalled := runEndpointVGPUValidationWithHandler(http.MethodPost, body, clusterStorage)

	var response validationError
	assert.Equal(t, http.StatusBadRequest, recorder.Code)
	assert.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &response))
	assert.Equal(t, "10227", response.Code)
	assert.Contains(t, response.Message, "virtualization.core_percent")
	assert.False(t, handlerCalled)
}

func TestEndpointVGPUValidationRejectsMemoryMiBWhenNotSupported(t *testing.T) {
	cluster := clusterWithNVIDIAGPUProduct("Tesla-T4", 16384, nil)
	markClusterVGPUReady(cluster, "cluster-a", "team-a")
	cluster.Status.AcceleratorVirtualization = &v1.AcceleratorVirtualizationStatus{
		Mode: v1.AcceleratorVirtualizationModeCore,
		// core mode that (for whatever reason) does not expose memory_mib
		// in its supported resources must still reject it.
		SupportedResources: []string{v1.AcceleratorVirtualizationCorePercentKey},
	}
	clusterStorage := &fakeClusterStorage{
		clusters: []v1.Cluster{*cluster},
	}
	body := `{
		"metadata": {"name": "endpoint", "workspace": "team-a"},
		"spec": {
			"cluster": "cluster-a",
			"engine": {"engine": "vllm", "version": "v0.1"},
			"resources": {
				"gpu": "1",
				"accelerator": {
					"type": "nvidia_gpu",
					"product": "Tesla-T4",
					"virtualization.memory_mib": "4096",
					"virtualization.core_percent": "50"
				}
			}
		}
	}`

	recorder, handlerCalled := runEndpointVGPUValidationWithHandler(http.MethodPost, body, clusterStorage)

	var response validationError
	assert.Equal(t, http.StatusBadRequest, recorder.Code)
	assert.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &response))
	assert.Equal(t, "10227", response.Code)
	assert.Contains(t, response.Message, "virtualization.memory_mib")
	assert.False(t, handlerCalled)
}

func TestEndpointVGPUValidationAllowsCorePercentUnderCoreMode(t *testing.T) {
	cluster := clusterWithNVIDIAGPUProduct("Tesla-T4", 16384, nil)
	markClusterVGPUReady(cluster, "cluster-a", "team-a")
	cluster.Status.AcceleratorVirtualization = &v1.AcceleratorVirtualizationStatus{
		Mode: v1.AcceleratorVirtualizationModeCore,
		// core mode supports both memory and compute-core shaping.
		SupportedResources: []string{
			v1.AcceleratorVirtualizationMemoryMiBKey,
			v1.AcceleratorVirtualizationCorePercentKey,
		},
	}
	clusterStorage := &fakeClusterStorage{
		clusters: []v1.Cluster{*cluster},
	}
	body := `{
		"metadata": {"name": "endpoint", "workspace": "team-a"},
		"spec": {
			"cluster": "cluster-a",
			"engine": {"engine": "vllm", "version": "v0.1"},
			"resources": {
				"gpu": "1",
				"accelerator": {
					"type": "nvidia_gpu",
					"product": "Tesla-T4",
					"virtualization.memory_mib": "4096",
					"virtualization.core_percent": "50"
				}
			}
		}
	}`

	recorder, handlerCalled := runEndpointVGPUValidationWithHandler(http.MethodPost, body, clusterStorage)

	assert.Equal(t, http.StatusNoContent, recorder.Code)
	assert.True(t, handlerCalled)
}

func TestEndpointVGPUValidationRejectsZeroCorePercentUnderTemplateMode(t *testing.T) {
	cluster := clusterWithNVIDIAGPUProduct("Tesla-T4", 16384, nil)
	markClusterVGPUReady(cluster, "cluster-a", "team-a")
	cluster.Status.AcceleratorVirtualization = &v1.AcceleratorVirtualizationStatus{
		Mode: v1.AcceleratorVirtualizationModeTemplate,
		// template mode does not support compute-core shaping.
		SupportedResources: []string{v1.AcceleratorVirtualizationMemoryMiBKey},
	}
	clusterStorage := &fakeClusterStorage{
		clusters: []v1.Cluster{*cluster},
	}
	body := `{
		"metadata": {"name": "endpoint", "workspace": "team-a"},
		"spec": {
			"cluster": "cluster-a",
			"engine": {"engine": "vllm", "version": "v0.1"},
			"resources": {
				"gpu": "1",
				"accelerator": {
					"type": "nvidia_gpu",
					"product": "Tesla-T4",
					"virtualization.memory_mib": "4096",
					"virtualization.core_percent": "0"
				}
			}
		}
	}`

	recorder, handlerCalled := runEndpointVGPUValidationWithHandler(http.MethodPost, body, clusterStorage)

	var response validationError
	assert.Equal(t, http.StatusBadRequest, recorder.Code)
	assert.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &response))
	assert.Equal(t, "10227", response.Code)
	assert.Contains(t, response.Message, "virtualization.core_percent")
	assert.False(t, handlerCalled)
}

func TestEndpointVGPUValidationAllowsCorePercentWhenModeStatusMissing(t *testing.T) {
	// The capability block is absent (stale cluster written before this
	// feature); validation falls back to shape-only checks.
	cluster := clusterWithNVIDIAGPUProduct("Tesla-T4", 16384, nil)
	markClusterVGPUReady(cluster, "cluster-a", "team-a")
	clusterStorage := &fakeClusterStorage{
		clusters: []v1.Cluster{*cluster},
	}
	body := `{
		"metadata": {"name": "endpoint", "workspace": "team-a"},
		"spec": {
			"cluster": "cluster-a",
			"engine": {"engine": "vllm", "version": "v0.1"},
			"resources": {
				"gpu": "1",
				"accelerator": {
					"type": "nvidia_gpu",
					"product": "Tesla-T4",
					"virtualization.memory_mib": "4096",
					"virtualization.core_percent": "50"
				}
			}
		}
	}`

	recorder, handlerCalled := runEndpointVGPUValidationWithHandler(http.MethodPost, body, clusterStorage)

	assert.Equal(t, http.StatusNoContent, recorder.Code)
	assert.True(t, handlerCalled)
}

func TestEndpointVGPUValidationRejectsPostWhenMemoryMIBExceedsPhysicalCardSpec(t *testing.T) {
	cluster := clusterWithNVIDIAGPUProduct("Tesla-T4", 2048, []*v1.DeviceResource{
		healthyDevice("gpu-0", "Tesla-T4", 2048, 100),
	})
	markClusterVGPUReady(cluster, "cluster-a", "team-a")
	clusterStorage := &fakeClusterStorage{
		clusters: []v1.Cluster{*cluster},
	}
	body := `{
		"metadata": {"name": "endpoint", "workspace": "team-a"},
		"spec": {
			"cluster": "cluster-a",
			"engine": {"engine": "vllm", "version": "v0.1"},
			"resources": {
				"gpu": "1",
				"accelerator": {
					"type": "nvidia_gpu",
					"product": "Tesla-T4",
					"virtualization.memory_mib": "4096",
					"virtualization.core_percent": "50"
				}
			}
		}
	}`

	recorder, handlerCalled := runEndpointVGPUValidationWithHandler(http.MethodPost, body, clusterStorage)

	var response validationError
	assert.Equal(t, http.StatusBadRequest, recorder.Code)
	assert.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &response))
	assert.Equal(t, "10216", response.Code)
	assert.Contains(t, response.Hint, "less than or equal to physical accelerator memory_mib 2048")
	assert.False(t, handlerCalled)
}

func TestEndpointVGPUValidationReturnsInternalServerErrorOnClusterLookupError(t *testing.T) {
	clusterStorage := &fakeClusterStorage{
		listError: errors.New("database is down"),
	}
	body := `{
		"metadata": {"name": "endpoint", "workspace": "team-a"},
		"spec": {
			"cluster": "cluster-a",
			"engine": {"engine": "vllm", "version": "v0.1"},
			"resources": {
				"gpu": "1",
				"accelerator": {
					"type": "nvidia_gpu",
					"product": "Tesla-T4",
					"virtualization.memory_mib": "4096",
					"virtualization.core_percent": "50"
				}
			}
		}
	}`

	recorder, handlerCalled := runEndpointVGPUValidationWithHandler(http.MethodPost, body, clusterStorage)

	var response validationError
	assert.Equal(t, http.StatusInternalServerError, recorder.Code)
	assert.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &response))
	assert.Equal(t, "500", response.Code)
	assert.Equal(t, "internal server error", response.Message)
	assert.NotContains(t, response.Hint, "database is down")
	assert.False(t, handlerCalled)
}

func TestEndpointVGPUValidationRejectsNotReadyPost(t *testing.T) {
	cluster := clusterWithNVIDIAGPUProduct("Tesla-T4", 16384, []*v1.DeviceResource{
		healthyDevice("gpu-0", "Tesla-T4", 8192, 100),
	})
	markClusterVGPUNotReady(cluster, "cluster-a", "team-a")
	clusterStorage := &fakeClusterStorage{
		clusters: []v1.Cluster{*cluster},
	}
	body := `{
		"metadata": {"name": "endpoint", "workspace": "team-a"},
		"spec": {
			"cluster": "cluster-a",
			"engine": {"engine": "vllm", "version": "v0.1"},
			"resources": {
				"gpu": "1",
				"accelerator": {
					"type": "nvidia_gpu",
					"product": "Tesla-T4",
					"virtualization.memory_mib": "4096",
					"virtualization.core_percent": "50"
				}
			}
		}
	}`

	recorder, handlerCalled := runEndpointVGPUValidationWithHandler(http.MethodPost, body, clusterStorage)

	var response validationError
	assert.Equal(t, http.StatusBadRequest, recorder.Code)
	assert.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &response))
	assert.Equal(t, "10222", response.Code)
	assert.Contains(t, response.Hint, "not ready")
	assert.False(t, handlerCalled)
}

func TestEndpointVGPUValidationAllowsMultiReplicaTotalDemandPost(t *testing.T) {
	cluster := clusterWithNVIDIAGPUProduct("Tesla-T4", 16384, []*v1.DeviceResource{
		healthyDevice("gpu-0", "Tesla-T4", 8192, 100),
	})
	markClusterVGPUReady(cluster, "cluster-a", "team-a")
	clusterStorage := &fakeClusterStorage{
		clusters: []v1.Cluster{*cluster},
	}
	body := `{
		"metadata": {"name": "endpoint", "workspace": "team-a"},
		"spec": {
			"cluster": "cluster-a",
			"engine": {"engine": "vllm", "version": "v0.1"},
			"replicas": {"num": 3},
			"resources": {
				"gpu": "1",
				"accelerator": {
					"type": "nvidia_gpu",
					"product": "Tesla-T4",
					"virtualization.memory_mib": "4096",
					"virtualization.core_percent": "50"
				}
			}
		}
	}`

	recorder, handlerCalled := runEndpointVGPUValidationWithHandler(http.MethodPost, body, clusterStorage)

	assert.Equal(t, http.StatusNoContent, recorder.Code)
	assert.True(t, handlerCalled)
}

func TestEndpointVGPUValidationAllowsPausedPostWhenVirtualizationNotReady(t *testing.T) {
	cluster := clusterWithNVIDIAGPUProduct("Tesla-T4", 16384, []*v1.DeviceResource{
		healthyDevice("gpu-0", "Tesla-T4", 8192, 100),
	})
	markClusterVGPUNotReady(cluster, "cluster-a", "team-a")
	clusterStorage := &fakeClusterStorage{
		clusters: []v1.Cluster{*cluster},
	}
	body := `{
		"metadata": {"name": "endpoint", "workspace": "team-a"},
		"spec": {
			"cluster": "cluster-a",
			"engine": {"engine": "vllm", "version": "v0.1"},
			"replicas": {"num": 0},
			"resources": {
				"gpu": "1",
				"accelerator": {
					"type": "nvidia_gpu",
					"product": "Tesla-T4",
					"virtualization.memory_mib": "4096",
					"virtualization.core_percent": "50"
				}
			}
		}
	}`

	recorder, handlerCalled := runEndpointVGPUValidationWithHandler(http.MethodPost, body, clusterStorage)

	assert.Equal(t, http.StatusNoContent, recorder.Code)
	assert.True(t, handlerCalled)
}

func TestEndpointValidationRejectsPatchWithInvalidTarget(t *testing.T) {
	tests := []struct {
		name               string
		path               string
		clusterStorage     *fakeClusterStorage
		expectedStatus     int
		expectedCode       string
		expectedMessage    string
		expectedHint       string
		expectedHintSuffix string
		expectedListCalls  int
	}{
		{
			name:              "without endpoint filters",
			path:              "/endpoints",
			clusterStorage:    &fakeClusterStorage{},
			expectedStatus:    http.StatusBadRequest,
			expectedHint:      "endpoint lookup filters",
			expectedListCalls: 0,
		},
		{
			name:              "when endpoint is not found",
			path:              "/endpoints?metadata->>name=eq.endpoint&metadata->>workspace=eq.team-a",
			clusterStorage:    &fakeClusterStorage{},
			expectedStatus:    http.StatusBadRequest,
			expectedHint:      "endpoint not found",
			expectedListCalls: 1,
		},
		{
			name: "when endpoint lookup fails",
			path: "/endpoints?metadata->>name=eq.endpoint&metadata->>workspace=eq.team-a",
			clusterStorage: &fakeClusterStorage{
				endpointLookupFails: true,
			},
			expectedStatus:    http.StatusBadGateway,
			expectedCode:      targetLookupFailedCode,
			expectedMessage:   "cannot read the resource to update",
			expectedHint:      "status 503",
			expectedListCalls: 1,
		},
		{
			name: "when multiple endpoints match",
			path: "/endpoints?metadata->>name=eq.endpoint&metadata->>workspace=eq.team-a",
			clusterStorage: &fakeClusterStorage{
				endpoints: []v1.Endpoint{{}, {}},
			},
			expectedStatus:    http.StatusBadRequest,
			expectedCode:      ambiguousTargetCode,
			expectedMessage:   "the filters match more than one resource",
			expectedHint:      "exactly one endpoint",
			expectedListCalls: 1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			recorder, handlerCalled := runEndpointVGPUValidationWithPath(
				http.MethodPatch,
				tt.path,
				`{}`,
				tt.clusterStorage,
			)

			var response validationError
			assert.Equal(t, tt.expectedStatus, recorder.Code)
			assert.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &response))
			expectedCode := tt.expectedCode
			if expectedCode == "" {
				expectedCode = "10221"
			}
			expectedMessage := tt.expectedMessage
			if expectedMessage == "" {
				expectedMessage = "invalid endpoint patch target"
			}
			assert.Equal(t, expectedCode, response.Code)
			assert.Equal(t, expectedMessage, response.Message)
			assert.Contains(t, response.Hint, tt.expectedHint)
			if tt.expectedHintSuffix != "" {
				assert.Contains(t, response.Hint, tt.expectedHintSuffix)
			}
			assert.NotContains(t, response.Hint, "vGPU")
			assert.False(t, handlerCalled)
			assert.Equal(t, tt.expectedListCalls, tt.clusterStorage.endpointLookups)
		})
	}
}

func TestEndpointVGPUValidationResolvesEndpointAndAllowsPatchWithoutCapacityPrecheck(t *testing.T) {
	cluster := clusterWithNVIDIAGPUProduct("Tesla-T4", 16384, []*v1.DeviceResource{
		healthyDevice("gpu-0", "Tesla-T4", 1024, 100),
	})
	markClusterVGPUReady(cluster, "cluster-a", "team-a")
	clusterStorage := &fakeClusterStorage{
		clusters: []v1.Cluster{*cluster},
		endpoints: []v1.Endpoint{
			*endpointWithVGPU("cluster-a", "team-a"),
		},
	}
	body := `{
		"spec": {
			"cluster": "cluster-a",
			"engine": {"engine": "vllm", "version": "v0.1"},
			"resources": {
				"gpu": "1",
				"accelerator": {
					"type": "nvidia_gpu",
					"product": "Tesla-T4",
					"virtualization.memory_mib": "4096",
					"virtualization.core_percent": "50"
				}
			}
		}
	}`

	recorder, handlerCalled := runEndpointVGPUValidationWithPath(
		http.MethodPatch,
		"/endpoints?metadata->>name=eq.endpoint&metadata->>workspace=eq.team-a",
		body,
		clusterStorage,
	)

	assert.Equal(t, http.StatusNoContent, recorder.Code)
	assert.Equal(t, 1, clusterStorage.endpointLookups)
	assert.True(t, handlerCalled)
}

func TestEndpointVGPUValidationReplacesResourcesWithoutInheritingVirtualization(t *testing.T) {
	existing := endpointWithVGPU("cluster-a", "team-a")
	cluster := clusterWithAcceleratorProduct(v1.AcceleratorType("custom_accelerator"), "replacement-product", 16384, nil)
	cluster.Spec = &v1.ClusterSpec{Type: v1.KubernetesClusterType}
	clusterStorage := &fakeClusterStorage{
		clusters:  []v1.Cluster{*cluster},
		endpoints: []v1.Endpoint{*existing},
	}
	body := `{
		"spec": {
			"cluster": "cluster-a",
			"engine": {"engine": "vllm", "version": "v0.1"},
			"resources": {
				"gpu": "2",
				"accelerator": {
					"type": "custom_accelerator",
					"product": "replacement-product"
				}
			}
		}
	}`

	recorder, handlerCalled := runEndpointVGPUValidationWithPath(
		http.MethodPatch,
		"/endpoints?metadata->>name=eq.endpoint&metadata->>workspace=eq.team-a",
		body,
		clusterStorage,
	)

	assert.Equal(t, http.StatusNoContent, recorder.Code)
	assert.Equal(t, 1, clusterStorage.endpointLookups)
	// The unified resource shape validator performs one strict cluster lookup
	// for the shared product-support check.
	assert.Equal(t, 1, clusterStorage.listCalls)
	assert.Equal(t, "cluster-a", existing.Spec.Cluster)
	assert.Equal(t, "4096", existing.Spec.Resources.GetAcceleratorVirtualizationMemoryMiB())
	assert.Equal(t, "50", existing.Spec.Resources.GetAcceleratorVirtualizationCorePercent())
	assert.True(t, handlerCalled)
}

func TestEndpointVGPUValidationAllowsSpecReplacementWhenOnlyReplicasAreSupplied(t *testing.T) {
	cluster := clusterWithNVIDIAGPUProduct("Tesla-T4", 16384, []*v1.DeviceResource{
		healthyDevice("gpu-0", "Tesla-T4", 8192, 100),
	})
	markClusterVGPUReady(cluster, "cluster-a", "team-a")
	clusterStorage := &fakeClusterStorage{
		clusters: []v1.Cluster{*cluster},
		endpoints: []v1.Endpoint{
			*endpointWithVGPU("cluster-a", "team-a"),
		},
	}
	body := `{
		"spec": {
			"cluster": "cluster-a",
			"engine": {"engine": "vllm", "version": "v0.1"},
			"replicas": {"num": 3}
		}
	}`

	recorder, handlerCalled := runEndpointVGPUValidationWithPath(
		http.MethodPatch,
		"/endpoints?metadata->>name=eq.endpoint&metadata->>workspace=eq.team-a",
		body,
		clusterStorage,
	)

	assert.Equal(t, http.StatusNoContent, recorder.Code)
	assert.True(t, handlerCalled)
}

func TestEndpointVGPUValidationAllowsPausePatchWhenVirtualizationNotReady(t *testing.T) {
	cluster := clusterWithNVIDIAGPUProduct("Tesla-T4", 16384, []*v1.DeviceResource{
		healthyDevice("gpu-0", "Tesla-T4", 8192, 100),
	})
	markClusterVGPUNotReady(cluster, "cluster-a", "team-a")
	clusterStorage := &fakeClusterStorage{
		clusters: []v1.Cluster{*cluster},
		endpoints: []v1.Endpoint{
			*endpointWithVGPU("cluster-a", "team-a"),
		},
	}
	body := `{
		"spec": {
			"cluster": "cluster-a",
			"engine": {"engine": "vllm", "version": "v0.1"},
			"replicas": {"num": 0}
		}
	}`

	recorder, handlerCalled := runEndpointVGPUValidationWithPath(
		http.MethodPatch,
		"/endpoints?metadata->>name=eq.endpoint&metadata->>workspace=eq.team-a",
		body,
		clusterStorage,
	)

	assert.Equal(t, http.StatusNoContent, recorder.Code)
	assert.True(t, handlerCalled)
}

func TestEndpointVGPUValidationRejectsPausePatchThatChangesCluster(t *testing.T) {
	clusterStorage := &fakeClusterStorage{
		endpoints: []v1.Endpoint{
			*endpointWithVGPU("cluster-a", "team-a"),
		},
	}
	body := `{
		"spec": {
			"cluster": "missing-cluster",
			"engine": {"engine": "vllm", "version": "v0.1"},
			"replicas": {"num": 0}
		}
	}`

	recorder, handlerCalled := runEndpointVGPUValidationWithPath(
		http.MethodPatch,
		"/endpoints?metadata->>name=eq.endpoint&metadata->>workspace=eq.team-a",
		body,
		clusterStorage,
	)

	var response validationError
	assert.Equal(t, http.StatusBadRequest, recorder.Code)
	assert.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &response))
	assert.Equal(t, "10225", response.Code)
	assert.False(t, handlerCalled)
}

func TestEndpointVGPUValidationAllowsPausePatchWithInvalidVGPUResourceShape(t *testing.T) {
	clusterStorage := &fakeClusterStorage{
		endpoints: []v1.Endpoint{
			*endpointWithVGPU("cluster-a", "team-a"),
		},
	}
	body := `{
		"spec": {
			"cluster": "cluster-a",
			"engine": {"engine": "vllm", "version": "v0.1"},
			"replicas": {"num": 0},
			"resources": {
				"accelerator": {
					"virtualization.memory_mib": "4096",
					"virtualization.memory_percent": "50"
				}
			}
		}
	}`

	recorder, handlerCalled := runEndpointVGPUValidationWithPath(
		http.MethodPatch,
		"/endpoints?metadata->>name=eq.endpoint&metadata->>workspace=eq.team-a",
		body,
		clusterStorage,
	)

	assert.Equal(t, http.StatusNoContent, recorder.Code)
	assert.True(t, handlerCalled)
}

func TestEndpointVGPUValidationRejectsNegativeReplicaPatch(t *testing.T) {
	clusterStorage := &fakeClusterStorage{
		endpoints: []v1.Endpoint{
			*endpointWithVGPU("cluster-a", "team-a"),
		},
	}
	body := `{
		"spec": {
			"cluster": "cluster-a",
			"engine": {"engine": "vllm", "version": "v0.1"},
			"replicas": {"num": -1}
		}
	}`

	recorder, handlerCalled := runEndpointVGPUValidationWithPath(
		http.MethodPatch,
		"/endpoints?metadata->>name=eq.endpoint&metadata->>workspace=eq.team-a",
		body,
		clusterStorage,
	)

	var response validationError
	assert.Equal(t, http.StatusBadRequest, recorder.Code)
	assert.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &response))
	assert.Equal(t, "10216", response.Code)
	assert.Contains(t, response.Hint, "spec.replicas.num")
	assert.False(t, handlerCalled)
}

func TestEndpointVGPUValidationAllowsNonVGPUPatchWhenReplicasChange(t *testing.T) {
	gpu := "1"
	endpoint := endpointWithVGPU("cluster-a", "team-a")
	endpoint.Spec.Resources = &v1.ResourceSpec{
		GPU: &gpu,
		Accelerator: map[string]string{
			v1.AcceleratorTypeKey:    string(v1.AcceleratorTypeNVIDIAGPU),
			v1.AcceleratorProductKey: "Tesla-T4",
		},
	}
	clusterStorage := &fakeClusterStorage{
		endpoints: []v1.Endpoint{*endpoint},
	}
	body := `{
		"spec": {
			"cluster": "cluster-a",
			"engine": {"engine": "vllm", "version": "v0.1"},
			"replicas": {"num": 3}
		}
	}`

	recorder, handlerCalled := runEndpointVGPUValidationWithPath(
		http.MethodPatch,
		"/endpoints?metadata->>name=eq.endpoint&metadata->>workspace=eq.team-a",
		body,
		clusterStorage,
	)

	assert.Equal(t, http.StatusNoContent, recorder.Code)
	assert.True(t, handlerCalled)
}

func TestEndpointVGPUValidationAllowsPatchFromVGPUToWholeGPU(t *testing.T) {
	cluster := clusterWithNVIDIAGPUProduct("Tesla-T4", 16384, nil)
	cluster.Spec = &v1.ClusterSpec{Type: v1.KubernetesClusterType}
	clusterStorage := &fakeClusterStorage{
		clusters: []v1.Cluster{*cluster},
		endpoints: []v1.Endpoint{
			*endpointWithVGPU("cluster-a", "team-a"),
		},
	}
	body := `{
		"spec": {
			"cluster": "cluster-a",
			"engine": {"engine": "vllm", "version": "v0.1"},
			"resources": {
				"gpu": "1",
				"accelerator": {
					"type": "nvidia_gpu",
					"product": "Tesla-T4"
				}
			}
		}
	}`

	recorder, handlerCalled := runEndpointVGPUValidationWithPath(
		http.MethodPatch,
		"/endpoints?metadata->>name=eq.endpoint&metadata->>workspace=eq.team-a",
		body,
		clusterStorage,
	)

	assert.Equal(t, http.StatusNoContent, recorder.Code)
	assert.Equal(t, 1, clusterStorage.endpointLookups)
	// The unified resource shape validator performs one strict cluster lookup
	// for the shared product-support check.
	assert.Equal(t, 1, clusterStorage.listCalls)
	assert.True(t, handlerCalled)
}

func TestEndpointVGPUValidationAllowsPatchWhenReplacementProductMemoryIsUnknown(t *testing.T) {
	cluster := clusterWithNVIDIAGPUProduct("Tesla-T4", 16384, []*v1.DeviceResource{
		healthyDevice("gpu-0", "Tesla-T4", 4096, 50),
	})
	// L4 is known to the cluster (so the shared product-support check passes)
	// but its memory is not reported, so the memory spec check fails open.
	cluster.Status.ResourceInfo.AcceleratorMetadata[v1.AcceleratorTypeNVIDIAGPU].Products["L4"] =
		&v1.AcceleratorProductMetadata{}
	markClusterVGPUReady(cluster, "cluster-a", "team-a")
	clusterStorage := &fakeClusterStorage{
		clusters: []v1.Cluster{*cluster},
		endpoints: []v1.Endpoint{
			*endpointWithVGPU("cluster-a", "team-a"),
		},
	}
	body := `{
		"spec": {
			"cluster": "cluster-a",
			"engine": {"engine": "vllm", "version": "v0.1"},
			"resources": {
				"gpu": "1",
				"accelerator": {
					"type": "nvidia_gpu",
					"product": "L4",
					"virtualization.memory_mib": "4096",
					"virtualization.core_percent": "50"
				}
			}
		}
	}`

	recorder, handlerCalled := runEndpointVGPUValidationWithPath(
		http.MethodPatch,
		"/endpoints?metadata->>name=eq.endpoint&metadata->>workspace=eq.team-a",
		body,
		clusterStorage,
	)

	assert.Equal(t, http.StatusNoContent, recorder.Code)
	assert.Equal(t, 1, clusterStorage.endpointLookups)
	assert.True(t, handlerCalled)
}

func TestEndpointVGPUValidationRejectsPatchWithZeroCorePercent(t *testing.T) {
	cluster := clusterWithNVIDIAGPUProduct("Tesla-T4", 16384, nil)
	markClusterVGPUReady(cluster, "cluster-a", "team-a")
	clusterStorage := &fakeClusterStorage{
		clusters: []v1.Cluster{*cluster},
		endpoints: []v1.Endpoint{
			*endpointWithVGPU("cluster-a", "team-a"),
		},
	}
	body := `{
		"spec": {
			"cluster": "cluster-a",
			"engine": {"engine": "vllm", "version": "v0.1"},
			"resources": {
				"gpu": "1",
				"accelerator": {
					"type": "nvidia_gpu",
					"product": "Tesla-T4",
					"virtualization.memory_mib": "4096",
					"virtualization.core_percent": "0"
				}
			}
		}
	}`

	recorder, handlerCalled := runEndpointVGPUValidationWithPath(
		http.MethodPatch,
		"/endpoints?metadata->>name=eq.endpoint&metadata->>workspace=eq.team-a",
		body,
		clusterStorage,
	)

	assert.Equal(t, http.StatusBadRequest, recorder.Code)
	assert.False(t, handlerCalled)
}

func TestEndpointVGPUValidationAllowsPatchWhenCurrentAvailableCapacityIsZero(t *testing.T) {
	cluster := clusterWithNVIDIAGPUProduct("Tesla-T4", 16384, []*v1.DeviceResource{
		occupiedDevice("gpu-0", "Tesla-T4", 8192, 100),
	})
	markClusterVGPUReady(cluster, "cluster-a", "team-a")
	endpoint := endpointWithVGPU("cluster-a", "team-a")
	endpoint.Status = &v1.EndpointStatus{
		Resources: &v1.EndpointResourceStatus{
			Replicas: []v1.ReplicaDeviceAllocation{
				{
					NodeID: "node-0",
					Devices: []v1.DeviceAllocation{
						{
							UUID:      "gpu-0",
							Product:   "Tesla-T4",
							MemoryMiB: 4096,
							CoreUnits: 50,
							NodeID:    "node-0",
						},
					},
				},
			},
		},
	}
	clusterStorage := &fakeClusterStorage{
		clusters:  []v1.Cluster{*cluster},
		endpoints: []v1.Endpoint{*endpoint},
	}
	body := `{
		"spec": {
			"cluster": "cluster-a",
			"engine": {"engine": "vllm", "version": "v0.1"},
			"resources": {
				"gpu": "1",
				"accelerator": {
					"type": "nvidia_gpu",
					"product": "Tesla-T4",
					"virtualization.memory_mib": "4096",
					"virtualization.core_percent": "50"
				}
			}
		}
	}`

	recorder, handlerCalled := runEndpointVGPUValidationWithPath(
		http.MethodPatch,
		"/endpoints?metadata->>name=eq.endpoint&metadata->>workspace=eq.team-a",
		body,
		clusterStorage,
	)

	assert.Equal(t, http.StatusNoContent, recorder.Code)
	assert.Equal(t, 1, clusterStorage.endpointLookups)
	assert.True(t, handlerCalled)
}

func TestEndpointVGPUValidationAllowsWholeGPUToVGPUPatchWhenCurrentAvailableCapacityIsZero(t *testing.T) {
	cluster := clusterWithNVIDIAGPUProduct("Tesla-T4", 16384, []*v1.DeviceResource{
		occupiedDevice("gpu-0", "Tesla-T4", 16384, 100),
	})
	markClusterVGPUReady(cluster, "cluster-a", "team-a")

	gpu := "1"
	endpoint := endpointWithVGPU("cluster-a", "team-a")
	endpoint.Spec.Resources = &v1.ResourceSpec{
		GPU: &gpu,
		Accelerator: map[string]string{
			v1.AcceleratorTypeKey:    string(v1.AcceleratorTypeNVIDIAGPU),
			v1.AcceleratorProductKey: "Tesla-T4",
		},
	}
	endpoint.Status = &v1.EndpointStatus{
		Resources: &v1.EndpointResourceStatus{
			Replicas: []v1.ReplicaDeviceAllocation{
				{
					NodeID: "node-0",
					Devices: []v1.DeviceAllocation{
						{
							UUID:    "gpu-0",
							Product: "Tesla-T4",
							NodeID:  "node-0",
						},
					},
				},
			},
		},
	}
	clusterStorage := &fakeClusterStorage{
		clusters:  []v1.Cluster{*cluster},
		endpoints: []v1.Endpoint{*endpoint},
	}
	body := `{
		"spec": {
			"cluster": "cluster-a",
			"engine": {"engine": "vllm", "version": "v0.1"},
			"resources": {
				"gpu": "1",
				"accelerator": {
					"type": "nvidia_gpu",
					"product": "Tesla-T4",
					"virtualization.memory_mib": "16384",
					"virtualization.core_percent": "100"
				}
			}
		}
	}`

	recorder, handlerCalled := runEndpointVGPUValidationWithPath(
		http.MethodPatch,
		"/endpoints?metadata->>name=eq.endpoint&metadata->>workspace=eq.team-a",
		body,
		clusterStorage,
	)

	assert.Equal(t, http.StatusNoContent, recorder.Code)
	assert.True(t, handlerCalled)
}

func TestEndpointVGPUValidationAllowsPatchWhenTargetDeviceCannotPhysicallyFitVGPU(t *testing.T) {
	cluster := clusterWithNVIDIAGPUProduct("Tesla-T4", 16384, []*v1.DeviceResource{
		healthyDevice("gpu-0", "Tesla-T4", 0, 0),
	})
	markClusterVGPUReady(cluster, "cluster-a", "team-a")
	endpoint := endpointWithVGPU("old-cluster", "team-a")
	endpoint.Status = &v1.EndpointStatus{
		Resources: &v1.EndpointResourceStatus{
			Replicas: []v1.ReplicaDeviceAllocation{
				{
					NodeID: "node-0",
					Devices: []v1.DeviceAllocation{
						{
							UUID:      "gpu-0",
							Product:   "Tesla-T4",
							MemoryMiB: 4096,
							CoreUnits: 50,
							NodeID:    "node-0",
						},
					},
				},
			},
		},
	}
	clusterStorage := &fakeClusterStorage{
		clusters:  []v1.Cluster{*cluster},
		endpoints: []v1.Endpoint{*endpoint},
	}
	body := `{
		"spec": {
			"cluster": "cluster-a",
			"engine": {"engine": "vllm", "version": "v0.1"},
			"resources": {
				"gpu": "1",
				"accelerator": {
					"type": "nvidia_gpu",
					"product": "Tesla-T4",
					"virtualization.memory_mib": "4096",
					"virtualization.core_percent": "50"
				}
			}
		}
	}`

	recorder, handlerCalled := runEndpointVGPUValidationWithPath(
		http.MethodPatch,
		"/endpoints?metadata->>name=eq.endpoint&metadata->>workspace=eq.team-a",
		body,
		clusterStorage,
	)

	var response validationError
	assert.Equal(t, http.StatusBadRequest, recorder.Code)
	assert.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &response))
	assert.Equal(t, "10225", response.Code)
	assert.False(t, handlerCalled)
}

func TestEndpointValidationRejectsPatchThatChangesCluster(t *testing.T) {
	existing := &v1.Endpoint{
		Metadata: &v1.Metadata{Name: "endpoint", Workspace: "team-a"},
		Spec:     &v1.EndpointSpec{Cluster: "cluster-a"},
	}

	tests := []struct {
		name string
		body string
	}{
		{
			name: "different cluster",
			body: `{"spec":{"cluster":"cluster-b"}}`,
		},
		{
			name: "empty cluster",
			body: `{"spec":{"cluster":""}}`,
		},
		{
			name: "null cluster",
			body: `{"spec":{"cluster":null}}`,
		},
		{
			name: "null spec",
			body: `{"spec":null}`,
		},
		{
			name: "cluster change wins over invalid accelerator virtualization resources",
			body: `{
				"spec": {
					"cluster": "cluster-b",
					"engine": {"engine": "vllm", "version": "v0.1"},
					"resources": {
						"gpu": "1",
						"accelerator": {
							"type": "",
							"product": "Tesla-T4",
							"virtualization.memory_mib": "0",
							"virtualization.memory_percent": "50",
							"virtualization.core_percent": "0"
						}
					}
				}
			}`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			clusterStorage := &fakeClusterStorage{endpoints: []v1.Endpoint{*existing}}

			recorder, handlerCalled := runEndpointVGPUValidationWithPath(
				http.MethodPatch,
				"/endpoints?metadata->>name=eq.endpoint&metadata->>workspace=eq.team-a",
				tt.body,
				clusterStorage,
			)

			var response validationError
			assert.Equal(t, http.StatusBadRequest, recorder.Code)
			assert.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &response))
			assert.Equal(t, "10225", response.Code)
			assert.False(t, handlerCalled)
			assert.Equal(t, 1, clusterStorage.endpointLookups)
			assert.Zero(t, clusterStorage.listCalls)
		})
	}
}

func TestBuildPostgrestEndpointPatchValidationNew(t *testing.T) {
	tests := []struct {
		name    string
		body    string
		wantErr bool
		assert  func(*testing.T, *v1.Endpoint, *v1.Endpoint)
	}{
		{
			name: "metadata changes preserve both placement constraints",
			body: `{"metadata":{"name":"chat","workspace":"default"}}`,
			assert: func(t *testing.T, current, next *v1.Endpoint) {
				assert.Equal(t, current.Spec.Placement, next.Spec.Placement)
			},
		},
		{
			name: "a full replacement without placement clears both selectors",
			body: `{"spec":{"cluster":"cluster-a","engine":{"engine":"vllm","version":"v0.32.0"},"replicas":{"num":1}}}`,
			assert: func(t *testing.T, current, next *v1.Endpoint) {
				assert.NotNil(t, current.Spec.Placement)
				assert.Nil(t, next.Spec.Placement)
			},
		},
		{
			name: "a replacement can retain only the node selector",
			body: `{"spec":{"cluster":"cluster-a","engine":{"engine":"vllm","version":"v0.32.0"},"placement":{"node_selector":{"pool":"inference"}}}}`,
			assert: func(t *testing.T, current, next *v1.Endpoint) {
				assert.Equal(t, &v1.Placement{NodeSelector: current.Spec.Placement.NodeSelector}, next.Spec.Placement)
			},
		},
		{
			name: "replaces a supplied spec composite without mutating Current",
			body: `{"spec":{"replicas":{"num":0}}}`,
			assert: func(t *testing.T, current, next *v1.Endpoint) {
				assert.NotSame(t, current, next)
				assert.Equal(t, "cluster-a", current.Spec.Cluster)
				assert.Equal(t, "1", *current.Spec.Resources.GPU)
				assert.Empty(t, next.Spec.Cluster)
				assert.Empty(t, next.Spec.Resources)
				assert.Equal(t, 0, *next.Spec.Replicas.Num)
			},
		},
		{
			name:    "rejects malformed patch payloads",
			body:    `[`,
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gpu := "1"
			current := &v1.Endpoint{Spec: &v1.EndpointSpec{
				Cluster:   "cluster-a",
				Resources: &v1.ResourceSpec{GPU: &gpu},
				Placement: &v1.Placement{
					NodeSelector:   map[string]string{"pool": "inference"},
					DeviceSelector: []v1.DeviceSelector{{Node: "gpu-a", IDs: []string{"GPU-11111111-1111-1111-1111-111111111111"}}},
				},
			}}

			next, err := buildPostgrestEndpointPatchValidationNew(current, []byte(tt.body))
			if tt.wantErr {
				assert.Error(t, err)

				return
			}

			assert.NoError(t, err)
			tt.assert(t, current, next)
		})
	}
}

func TestEndpointVGPUValidationAllowsPatchWithoutClusterChange(t *testing.T) {
	existing := v1.Endpoint{
		Metadata: &v1.Metadata{Name: "endpoint", Workspace: "team-a"},
		Spec: &v1.EndpointSpec{
			Cluster: "cluster-a",
			Engine:  &v1.EndpointEngineSpec{Engine: testEngineName, Version: testEngineVersion},
		},
	}

	tests := []struct {
		name              string
		method            string
		body              string
		expectedStatus    int
		expectedCode      string
		expectedHandler   bool
		expectedListCalls int
	}{
		{
			name:   "same cluster patch",
			method: http.MethodPatch,
			// spec is replaced wholesale, so a patch that keeps the endpoint
			// deployable resends the engine along with the cluster.
			body:              `{"spec":{"cluster":"cluster-a","engine":{"engine":"vllm","version":"v0.1"}}}`,
			expectedStatus:    http.StatusNoContent,
			expectedHandler:   true,
			expectedListCalls: 1,
		},
		{
			name:              "patch without spec resolves current endpoint",
			method:            http.MethodPatch,
			body:              `{}`,
			expectedStatus:    http.StatusNoContent,
			expectedHandler:   true,
			expectedListCalls: 1,
		},
		{
			name:              "patch spec without cluster clears persisted cluster",
			method:            http.MethodPatch,
			body:              `{"spec":{"variables":{"foo":"bar"}}}`,
			expectedStatus:    http.StatusBadRequest,
			expectedCode:      "10225",
			expectedListCalls: 1,
		},
		{
			name:   "post remains allowed",
			method: http.MethodPost,
			// A create carries the whole deploy target, so this body names the
			// engine as a real one does.
			body:              `{"metadata":{"name":"new","workspace":"team-a"},"spec":{"cluster":"cluster-b","engine":{"engine":"vllm","version":"v0.1"}}}`,
			expectedStatus:    http.StatusNoContent,
			expectedHandler:   true,
			expectedListCalls: 0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			clusterStorage := &fakeClusterStorage{
				endpoints: []v1.Endpoint{existing},
				clusters: []v1.Cluster{
					{Metadata: &v1.Metadata{Name: "cluster-b", Workspace: "team-a"}},
				},
			}

			recorder, handlerCalled := runEndpointVGPUValidationWithPath(
				tt.method,
				"/endpoints?metadata->>name=eq.endpoint&metadata->>workspace=eq.team-a",
				tt.body,
				clusterStorage,
			)

			assert.Equal(t, tt.expectedStatus, recorder.Code)
			assert.Equal(t, tt.expectedHandler, handlerCalled)
			assert.Equal(t, tt.expectedListCalls, clusterStorage.endpointLookups)
			if tt.expectedCode != "" {
				var response validationError
				assert.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &response))
				assert.Equal(t, tt.expectedCode, response.Code)
			}
		})
	}
}

func TestValidateEndpointSoftDelete(t *testing.T) {
	gin.SetMode(gin.TestMode)

	tests := []struct {
		name string
		body string
	}{
		{
			name: "skips ordinary patch validators",
			body: `{
				"metadata": {"deletion_timestamp": "2026-08-10T08:30:00Z"},
				"spec": {"cluster": "cluster-b"}
			}`,
		},
		{
			name: "bypasses malformed patch payload",
			body: `{
				"metadata": {"deletion_timestamp": "2026-08-10T08:30:00Z"},
				"spec": {"resources": []}
			}`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			existing := v1.Endpoint{
				Metadata: &v1.Metadata{Name: "endpoint", Workspace: "team-a"},
				Spec:     &v1.EndpointSpec{Cluster: "cluster-a"},
			}
			clusterStorage := &fakeClusterStorage{endpoints: []v1.Endpoint{existing}}
			originalBody := &trackingReadCloser{Reader: strings.NewReader(tt.body)}
			handlerCalled := false
			router := gin.New()
			router.PATCH(
				"/endpoints",
				validateEndpoint(&Dependencies{StorageAccessURL: "http://lookup.invalid"}),
				func(c *gin.Context) {
					handlerCalled = true

					forwardedBody, err := io.ReadAll(c.Request.Body)
					assert.NoError(t, err)
					assert.Equal(t, tt.body, string(forwardedBody))
					assert.Equal(t, int64(len(tt.body)), c.Request.ContentLength)
					assert.Equal(t, strconv.Itoa(len(tt.body)), c.Request.Header.Get("Content-Length"))
					c.Status(http.StatusNoContent)
				},
			)

			req := httptest.NewRequest(
				http.MethodPatch,
				"/endpoints?metadata->>name=eq.endpoint&metadata->>workspace=eq.team-a",
				nil,
			)
			req.Body = originalBody
			req.ContentLength = 0
			req.Header.Set("Content-Length", "0")
			recorder := httptest.NewRecorder()

			router.ServeHTTP(recorder, req)

			assert.True(t, handlerCalled)
			assert.True(t, originalBody.closed)
			assert.Equal(t, http.StatusNoContent, recorder.Code)
			assert.Zero(t, clusterStorage.endpointLookups)
		})
	}
}

func TestEndpointValidationSkipsVGPUValidationForDeletedPost(t *testing.T) {
	body := `{
		"metadata": {"name": "endpoint", "workspace": "team-a", "deletion_timestamp": "2026-08-10T08:30:00Z"},
		"spec": {
			"cluster": "cluster-a",
			"engine": {"engine": "vllm", "version": "v0.1"},
			"resources": {
				"gpu": "1",
				"accelerator": {
					"type": "nvidia_gpu",
					"product": "Tesla-T4",
					"virtualization.memory_mib": "4096",
					"virtualization.core_percent": "50"
				}
			}
		}
	}`

	recorder, handlerCalled := runEndpointVGPUValidationWithHandler(http.MethodPost, body, nil)

	assert.Equal(t, http.StatusNoContent, recorder.Code)
	assert.True(t, handlerCalled)
}

func endpointWithVGPU(cluster string, workspace string) *v1.Endpoint {
	return &v1.Endpoint{
		Metadata: &v1.Metadata{
			Name:      "endpoint",
			Workspace: workspace,
		},
		Spec: &v1.EndpointSpec{
			Cluster: cluster,
			Engine:  &v1.EndpointEngineSpec{Engine: testEngineName, Version: testEngineVersion},
			Resources: vgpuResources("1", "Tesla-T4", map[string]string{
				v1.AcceleratorVirtualizationMemoryMiBKey:   "4096",
				v1.AcceleratorVirtualizationCorePercentKey: "50",
			}),
		},
	}
}

func runEndpointVGPUValidationWithPath(
	method string,
	path string,
	body string,
	clusterStorage storage.Storage,
) (*httptest.ResponseRecorder, bool) {
	return runEndpointVGPUValidationWithHandlerAndPath(method, path, body, clusterStorage)
}

func runEndpointVGPUValidationWithHandler(
	method string,
	body string,
	clusterStorage storage.Storage,
) (*httptest.ResponseRecorder, bool) {
	return runEndpointVGPUValidationWithHandlerAndPath(method, "/endpoints", body, clusterStorage)
}

func runEndpointVGPUValidationWithHandlerAndPath(
	method string,
	path string,
	body string,
	clusterStorage storage.Storage,
) (*httptest.ResponseRecorder, bool) {
	gin.SetMode(gin.TestMode)

	upstream := serveEndpointLookups(clusterStorage)
	defer upstream.Close()

	router := gin.New()
	handlerCalled := false
	router.Handle(
		method,
		"/endpoints",
		validateEndpoint(&Dependencies{StorageAccessURL: upstream.URL, AcceleratorManager: accelerator.NewManager()}),
		func(c *gin.Context) {
			handlerCalled = true
			c.Status(http.StatusNoContent)
		},
	)

	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(method, path, strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Authorization", "Bearer "+sessionJWT)
	router.ServeHTTP(recorder, request)

	return recorder, handlerCalled
}

// serveEndpointLookups stands in for PostgREST when the validator reads rows
// as the caller: it requires the caller's token, answers endpoint reads with
// the fake's endpoints and passes deploy-target reads, filters included, to
// store.
func serveEndpointLookups(store storage.Storage) *httptest.Server {
	fake, _ := store.(*fakeClusterStorage)

	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		if r.Header.Get("Authorization") != "Bearer "+sessionJWT {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}

		if r.Method != http.MethodGet || store == nil {
			w.WriteHeader(http.StatusNotFound)
			return
		}

		var (
			rows interface{}
			err  error
		)

		switch strings.TrimPrefix(r.URL.Path, "/") {
		case storage.ENDPOINT_TABLE:
			if fake == nil {
				w.WriteHeader(http.StatusNotFound)
				return
			}

			fake.endpointLookups++

			if fake.endpointLookupFails {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}

			endpoints := fake.endpoints
			if endpoints == nil {
				endpoints = []v1.Endpoint{}
			}

			rows = endpoints
		case storage.CLUSTERS_TABLE:
			rows, err = store.ListCluster(storageListOption(r.URL.Query()))
		case storage.ENGINE_TABLE:
			rows, err = store.ListEngine(storageListOption(r.URL.Query()))
		case storage.MODEL_REGISTRY_TABLE:
			rows, err = store.ListModelRegistry(storageListOption(r.URL.Query()))
		default:
			w.WriteHeader(http.StatusNotFound)
			return
		}

		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}

		_ = json.NewEncoder(w).Encode(rows)
	}))
}

// storageListOption turns PostgREST row filters back into the storage filters
// they were built from.
func storageListOption(query url.Values) storage.ListOption {
	option := storage.ListOption{}

	for column, values := range query {
		if callerlookup.IsReservedParam(column) {
			continue
		}

		for _, value := range values {
			operator, operand, _ := strings.Cut(value, ".")
			option.Filters = append(option.Filters, storage.Filter{Column: column, Operator: operator, Value: operand})
		}
	}

	return option
}

func vgpuResources(gpu string, product string, virtualization map[string]string) *v1.ResourceSpec {
	return virtualizationResources(string(v1.AcceleratorTypeNVIDIAGPU), gpu, product, virtualization)
}

func virtualizationResources(acceleratorType string, gpu string, product string, virtualization map[string]string) *v1.ResourceSpec {
	accelerator := map[string]string{
		v1.AcceleratorTypeKey:    acceleratorType,
		v1.AcceleratorProductKey: product,
	}
	for key, value := range virtualization {
		accelerator[key] = value
	}

	return &v1.ResourceSpec{
		GPU:         &gpu,
		Accelerator: accelerator,
	}
}

func clusterWithNVIDIAGPUProduct(product string, productMemoryMiB float64, devices []*v1.DeviceResource) *v1.Cluster {
	return clusterWithAcceleratorProduct(v1.AcceleratorTypeNVIDIAGPU, product, productMemoryMiB, devices)
}

func clusterWithAcceleratorProduct(
	acceleratorType v1.AcceleratorType,
	product string,
	productMemoryMiB float64,
	devices []*v1.DeviceResource,
) *v1.Cluster {
	return &v1.Cluster{
		Status: &v1.ClusterStatus{
			ResourceInfo: &v1.ClusterResources{
				ResourceStatus: v1.ResourceStatus{
					Available: &v1.ResourceInfo{
						AcceleratorGroups: map[v1.AcceleratorType]*v1.AcceleratorGroup{
							acceleratorType: {
								Products: map[v1.AcceleratorProduct]*v1.AcceleratorProductResource{
									v1.AcceleratorProduct(product): {
										Quantity: 1,
										Virtualization: &v1.AcceleratorVirtualizationResource{
											MemoryMiB: productMemoryMiB,
											CoreUnits: 100,
										},
									},
								},
							},
						},
					},
					Allocatable: &v1.ResourceInfo{
						AcceleratorGroups: map[v1.AcceleratorType]*v1.AcceleratorGroup{
							acceleratorType: {
								Products: map[v1.AcceleratorProduct]*v1.AcceleratorProductResource{
									v1.AcceleratorProduct(product): {
										Quantity: 1,
										Virtualization: &v1.AcceleratorVirtualizationResource{
											MemoryMiB: productMemoryMiB,
											CoreUnits: 100,
										},
									},
								},
							},
						},
					},
				},
				AcceleratorMetadata: map[v1.AcceleratorType]*v1.AcceleratorMetadata{
					acceleratorType: {
						Products: map[v1.AcceleratorProduct]*v1.AcceleratorProductMetadata{
							v1.AcceleratorProduct(product): {
								MemoryTotalMiB: productMemoryMiB,
							},
						},
					},
				},
				NodeResources: map[string]*v1.NodeResourceStatus{
					"node-0": {
						Devices: devices,
					},
				},
			},
		},
	}
}

func clusterWithoutNVIDIAGPUProducts() *v1.Cluster {
	return &v1.Cluster{
		Status: &v1.ClusterStatus{
			ResourceInfo: &v1.ClusterResources{
				ResourceStatus: v1.ResourceStatus{
					Allocatable: &v1.ResourceInfo{
						AcceleratorGroups: map[v1.AcceleratorType]*v1.AcceleratorGroup{},
					},
					Available: &v1.ResourceInfo{
						AcceleratorGroups: map[v1.AcceleratorType]*v1.AcceleratorGroup{},
					},
				},
				NodeResources: map[string]*v1.NodeResourceStatus{},
			},
		},
	}
}

func markClusterVGPUReady(cluster *v1.Cluster, name string, workspace string) {
	if cluster.Metadata == nil {
		cluster.Metadata = &v1.Metadata{}
	}
	cluster.Metadata.Name = name
	cluster.Metadata.Workspace = workspace
	cluster.Spec = &v1.ClusterSpec{
		Type: v1.KubernetesClusterType,
		AcceleratorVirtualization: &v1.AcceleratorVirtualizationSpec{
			Enabled: true,
		},
	}
	if cluster.Status == nil {
		cluster.Status = &v1.ClusterStatus{}
	}
	cluster.Status.ComponentStatus = map[string]*v1.ComponentStatus{
		v1.ComponentStatusAcceleratorVirtualizationKey: {
			Phase: v1.ComponentPhaseReady,
		},
	}
}

func markClusterVGPUNotReady(cluster *v1.Cluster, name string, workspace string) {
	markClusterVGPUReady(cluster, name, workspace)
	cluster.Status.ComponentStatus[v1.ComponentStatusAcceleratorVirtualizationKey] = &v1.ComponentStatus{
		Phase:   v1.ComponentPhaseNotReady,
		Reason:  "HAMiNotReady",
		Message: "HAMi device plugin is not ready",
	}
}

func healthyDevice(uuid string, product string, memoryMiB int64, coreUnits int64) *v1.DeviceResource {
	return &v1.DeviceResource{
		UUID:    uuid,
		Product: product,
		Health:  true,
		Allocatable: &v1.DeviceResourcePool{
			MemoryMiB: memoryMiB,
			CoreUnits: coreUnits,
		},
		Available: &v1.DeviceResourcePool{
			MemoryMiB: memoryMiB,
			CoreUnits: coreUnits,
		},
	}
}

func occupiedDevice(uuid string, product string, memoryMiB int64, coreUnits int64) *v1.DeviceResource {
	return &v1.DeviceResource{
		UUID:    uuid,
		Product: product,
		Health:  true,
		Allocatable: &v1.DeviceResourcePool{
			MemoryMiB: memoryMiB,
			CoreUnits: coreUnits,
		},
		Available: &v1.DeviceResourcePool{},
	}
}

type fakeClusterStorage struct {
	*storagemocks.MockStorage

	clusters  []v1.Cluster
	endpoints []v1.Endpoint
	listCalls int
	// endpointLookups counts the PATCH target reads made as the caller.
	endpointLookups     int
	endpointLookupFails bool
	listError           error
	listOption          storage.ListOption
	engines             []v1.Engine
	engineListCalls     int
	engineListError     error
	engineListOption    storage.ListOption
}

func (s *fakeClusterStorage) CreateCluster(data *v1.Cluster) error {
	return nil
}

func (s *fakeClusterStorage) DeleteCluster(id string) error {
	return nil
}

func (s *fakeClusterStorage) UpdateCluster(id string, data *v1.Cluster) error {
	return nil
}

func (s *fakeClusterStorage) GetCluster(id string) (*v1.Cluster, error) {
	return nil, nil
}

func (s *fakeClusterStorage) ListCluster(option storage.ListOption) ([]v1.Cluster, error) {
	s.listCalls++
	s.listOption = option

	if s.listError != nil {
		return nil, s.listError
	}

	return s.clusters, nil
}

// ListEngine answers the deploy-target check. The default is the engine every
// fixture body names, so a test only sets engines to exercise a missing one.
func (s *fakeClusterStorage) ListEngine(option storage.ListOption) ([]v1.Engine, error) {
	s.engineListCalls++
	s.engineListOption = option

	if s.engineListError != nil {
		return nil, s.engineListError
	}

	if s.engines == nil {
		return []v1.Engine{*testEngine()}, nil
	}

	return s.engines, nil
}

// testEngine is the engine the handler-level fixtures deploy with.
func testEngine() *v1.Engine {
	return &v1.Engine{
		Metadata: &v1.Metadata{Name: testEngineName, Workspace: "team-a"},
		Spec: &v1.EngineSpec{
			Versions: []*v1.EngineVersion{{Version: testEngineVersion}},
		},
	}
}

const (
	testEngineName    = "vllm"
	testEngineVersion = "v0.1"
)

func (s *fakeClusterStorage) CreateEndpoint(data *v1.Endpoint) error {
	return nil
}

func (s *fakeClusterStorage) DeleteEndpoint(id string) error {
	return nil
}

func (s *fakeClusterStorage) UpdateEndpoint(id string, data *v1.Endpoint) error {
	return nil
}

func (s *fakeClusterStorage) GetEndpoint(id string) (*v1.Endpoint, error) {
	return nil, nil
}

func TestValidateEndpointResourceShape(t *testing.T) {
	physicalResourceSpec := func(gpu string, accelerator map[string]string) *v1.Endpoint {
		return &v1.Endpoint{
			Spec: &v1.EndpointSpec{
				Cluster: "test-cluster",
				Resources: &v1.ResourceSpec{
					GPU:         &gpu,
					Accelerator: accelerator,
				},
			},
		}
	}

	physicalWithProduct := func(gpu, product string) *v1.Endpoint {
		return physicalResourceSpec(gpu, map[string]string{
			v1.AcceleratorTypeKey:    string(v1.AcceleratorTypeNVIDIAGPU),
			v1.AcceleratorProductKey: product,
		})
	}

	clusterWithType := func(clusterType string) *fakeClusterStorage {
		cluster := clusterWithAcceleratorProduct(v1.AcceleratorTypeNVIDIAGPU, "Tesla-T4", 16384, nil)
		cluster.Spec = &v1.ClusterSpec{Type: clusterType}

		return &fakeClusterStorage{clusters: []v1.Cluster{*cluster}}
	}

	k8sStore := clusterWithType(v1.KubernetesClusterType)
	sshStore := clusterWithType(v1.SSHClusterType)

	t.Run("allows a supported product with a positive integer count on a kubernetes cluster", func(t *testing.T) {
		endpoint := physicalWithProduct("1", "Tesla-T4")

		err := validateEndpointResourceShape(k8sStore, endpoint)

		assert.Nil(t, err)
	})

	t.Run("rejects an empty product on a kubernetes cluster", func(t *testing.T) {
		endpoint := physicalWithProduct("1", "")

		err := validateEndpointResourceShape(k8sStore, endpoint)

		if assert.NotNil(t, err) {
			assert.Contains(t, err.Hint, "product is required")
		}
	})

	t.Run("rejects an unknown product on a kubernetes cluster", func(t *testing.T) {
		endpoint := physicalWithProduct("1", "unknown-model")

		err := validateEndpointResourceShape(k8sStore, endpoint)

		if assert.NotNil(t, err) {
			assert.Contains(t, err.Hint, "unsupported accelerator product")
		}
	})

	t.Run("rejects a fractional count at or above one on a kubernetes cluster", func(t *testing.T) {
		endpoint := physicalWithProduct("1.5", "Tesla-T4")

		err := validateEndpointResourceShape(k8sStore, endpoint)

		if assert.NotNil(t, err) {
			assert.Contains(t, err.Hint, "positive integer")
		}
	})

	t.Run("rejects a fractional count below one on a kubernetes cluster", func(t *testing.T) {
		endpoint := physicalWithProduct("0.5", "Tesla-T4")

		err := validateEndpointResourceShape(k8sStore, endpoint)

		if assert.NotNil(t, err) {
			assert.Contains(t, err.Hint, "positive integer")
		}
	})

	t.Run("rejects a zero count on a kubernetes cluster", func(t *testing.T) {
		endpoint := physicalWithProduct("0", "Tesla-T4")

		err := validateEndpointResourceShape(k8sStore, endpoint)

		if assert.NotNil(t, err) {
			assert.Contains(t, err.Hint, "positive accelerator card count")
		}
	})

	t.Run("rejects a negative count on a kubernetes cluster", func(t *testing.T) {
		endpoint := physicalWithProduct("-1", "Tesla-T4")

		err := validateEndpointResourceShape(k8sStore, endpoint)

		if assert.NotNil(t, err) {
			assert.Contains(t, err.Hint, "positive accelerator card count")
		}
	})

	t.Run("rejects a zero count on a static cluster", func(t *testing.T) {
		endpoint := physicalWithProduct("0", "Tesla-T4")

		err := validateEndpointResourceShape(sshStore, endpoint)

		if assert.NotNil(t, err) {
			assert.Contains(t, err.Hint, "positive accelerator card count")
		}
	})

	t.Run("rejects a missing count when an accelerator is declared", func(t *testing.T) {
		endpoint := physicalResourceSpec("", map[string]string{
			v1.AcceleratorTypeKey:    string(v1.AcceleratorTypeNVIDIAGPU),
			v1.AcceleratorProductKey: "Tesla-T4",
		})

		err := validateEndpointResourceShape(sshStore, endpoint)

		if assert.NotNil(t, err) {
			assert.Contains(t, err.Hint, "positive accelerator card count")
		}
	})

	t.Run("allows a one-decimal count below one on a static cluster", func(t *testing.T) {
		for _, gpu := range []string{"0.1", "0.5", "0.9"} {
			endpoint := physicalWithProduct(gpu, "Tesla-T4")

			err := validateEndpointResourceShape(sshStore, endpoint)

			assert.Nil(t, err)
		}
	})

	t.Run("allows an integer count at or above one on a static cluster", func(t *testing.T) {
		for _, gpu := range []string{"1", "2", "8"} {
			endpoint := physicalWithProduct(gpu, "Tesla-T4")

			err := validateEndpointResourceShape(sshStore, endpoint)

			assert.Nil(t, err)
		}
	})

	t.Run("rejects a multi-decimal count below one on a static cluster", func(t *testing.T) {
		for _, gpu := range []string{"0.01", "0.15"} {
			endpoint := physicalWithProduct(gpu, "Tesla-T4")

			err := validateEndpointResourceShape(sshStore, endpoint)

			if assert.NotNil(t, err) {
				assert.Contains(t, err.Hint, "one-decimal value below 1")
			}
		}
	})

	t.Run("rejects a non-integer count at or above one on a static cluster", func(t *testing.T) {
		for _, gpu := range []string{"1.5", "2.5"} {
			endpoint := physicalWithProduct(gpu, "Tesla-T4")

			err := validateEndpointResourceShape(sshStore, endpoint)

			if assert.NotNil(t, err) {
				assert.Contains(t, err.Hint, "integer at or above 1")
			}
		}
	})

	t.Run("rejects a negative count on a static cluster", func(t *testing.T) {
		endpoint := physicalWithProduct("-1", "Tesla-T4")

		err := validateEndpointResourceShape(sshStore, endpoint)

		if assert.NotNil(t, err) {
			assert.Contains(t, err.Hint, "positive accelerator card count")
		}
	})

	t.Run("rejects an empty product on a static cluster", func(t *testing.T) {
		endpoint := physicalWithProduct("1", "")

		err := validateEndpointResourceShape(sshStore, endpoint)

		if assert.NotNil(t, err) {
			assert.Contains(t, err.Hint, "product is required")
		}
	})

	t.Run("rejects an unknown product on a static cluster", func(t *testing.T) {
		endpoint := physicalWithProduct("1", "unknown-model")

		err := validateEndpointResourceShape(sshStore, endpoint)

		if assert.NotNil(t, err) {
			assert.Contains(t, err.Hint, "unsupported accelerator product")
		}
	})

	t.Run("rejects a malformed count", func(t *testing.T) {
		endpoint := physicalWithProduct("abc", "Tesla-T4")

		err := validateEndpointResourceShape(k8sStore, endpoint)

		if assert.NotNil(t, err) {
			assert.Contains(t, err.Hint, "positive accelerator card count")
		}
	})

	t.Run("rejects an infinite count", func(t *testing.T) {
		endpoint := physicalWithProduct("+Inf", "Tesla-T4")

		err := validateEndpointResourceShape(k8sStore, endpoint)

		if assert.NotNil(t, err) {
			assert.Contains(t, err.Hint, "positive accelerator card count")
		}
	})

	t.Run("rejects a NaN count", func(t *testing.T) {
		endpoint := physicalWithProduct("NaN", "Tesla-T4")

		err := validateEndpointResourceShape(k8sStore, endpoint)

		if assert.NotNil(t, err) {
			assert.Contains(t, err.Hint, "positive accelerator card count")
		}
	})

	t.Run("rejects an empty accelerator type", func(t *testing.T) {
		endpoint := physicalResourceSpec("1", map[string]string{
			v1.AcceleratorProductKey: "Tesla-T4",
		})

		err := validateEndpointResourceShape(k8sStore, endpoint)

		if assert.NotNil(t, err) {
			assert.Contains(t, err.Hint, "accelerator.type is required")
		}
	})

	t.Run("returns an internal error when the cluster lookup fails", func(t *testing.T) {
		errorStore := &fakeClusterStorage{listError: errors.New("database down")}
		endpoint := physicalWithProduct("1", "Tesla-T4")

		err := validateEndpointResourceShape(errorStore, endpoint)

		if assert.NotNil(t, err) {
			assert.Equal(t, "500", err.Code)
			assert.Equal(t, http.StatusInternalServerError, err.HTTPStatus)
		}
	})

	t.Run("rejects when the cluster is not found", func(t *testing.T) {
		emptyStore := &fakeClusterStorage{}
		endpoint := physicalWithProduct("1", "Tesla-T4")

		err := validateEndpointResourceShape(emptyStore, endpoint)

		if assert.NotNil(t, err) {
			assert.Contains(t, err.Hint, "cluster default/test-cluster not found")
		}
	})

	t.Run("fails open when the cluster metadata is unavailable", func(t *testing.T) {
		cluster := clusterWithoutNVIDIAGPUProducts()
		cluster.Spec = &v1.ClusterSpec{Type: v1.KubernetesClusterType}
		noMetadataStore := &fakeClusterStorage{clusters: []v1.Cluster{*cluster}}
		endpoint := physicalWithProduct("1", "Tesla-T4")

		err := validateEndpointResourceShape(noMetadataStore, endpoint)

		assert.Nil(t, err)
	})

	t.Run("routes virtualization resources to the vGPU chain", func(t *testing.T) {
		replicas := 1
		resources := virtualizationResources(string(v1.AcceleratorTypeNVIDIAGPU), "1", "Tesla-T4", map[string]string{
			v1.AcceleratorVirtualizationMemoryMiBKey: "4096",
		})
		endpoint := func() *v1.Endpoint {
			return &v1.Endpoint{
				Spec: &v1.EndpointSpec{
					Cluster:   "test-cluster",
					Replicas:  v1.ReplicaSpec{Num: &replicas},
					Resources: resources,
				},
			}
		}

		// A virtualization-enabled, ready cluster passes the vGPU chain.
		readyCluster := clusterWithAcceleratorProduct(v1.AcceleratorTypeNVIDIAGPU, "Tesla-T4", 16384, nil)
		markClusterVGPUReady(readyCluster, "test-cluster", "default")
		readyStore := &fakeClusterStorage{clusters: []v1.Cluster{*readyCluster}}

		err := validateEndpointResourceShape(readyStore, endpoint())

		assert.Nil(t, err)

		// A non-virtualization-ready cluster is rejected by the vGPU chain, not
		// skipped by the physical-accelerator path.
		err = validateEndpointResourceShape(k8sStore, endpoint())

		if assert.NotNil(t, err) {
			assert.Equal(t, "10222", err.Code)
		}
	})

	t.Run("skips when no accelerator type is declared", func(t *testing.T) {
		gpu := "1"
		endpoint := physicalResourceSpec(gpu, nil)

		err := validateEndpointResourceShape(k8sStore, endpoint)

		assert.Nil(t, err)
	})

	t.Run("skips when resources are nil", func(t *testing.T) {
		endpoint := &v1.Endpoint{Spec: &v1.EndpointSpec{Cluster: "test-cluster"}}

		err := validateEndpointResourceShape(k8sStore, endpoint)

		assert.Nil(t, err)
	})
}

func TestEndpointPatchMayAffectResourceValidation(t *testing.T) {
	t.Run("runs when the patch touches resources", func(t *testing.T) {
		endpoint := &v1.Endpoint{Spec: &v1.EndpointSpec{Resources: &v1.ResourceSpec{}}}

		assert.True(t, endpointPatchMayAffectResourceValidation(endpoint))
	})

	t.Run("runs when the patch touches cluster", func(t *testing.T) {
		endpoint := &v1.Endpoint{Spec: &v1.EndpointSpec{Cluster: "cluster-a"}}

		assert.True(t, endpointPatchMayAffectResourceValidation(endpoint))
	})

	t.Run("runs for a replicas-only patch because it gates virtualization validation", func(t *testing.T) {
		replicas := 3
		endpoint := &v1.Endpoint{Spec: &v1.EndpointSpec{Replicas: v1.ReplicaSpec{Num: &replicas}}}

		assert.True(t, endpointPatchMayAffectResourceValidation(endpoint))
	})

	t.Run("skips for a nil spec", func(t *testing.T) {
		assert.False(t, endpointPatchMayAffectResourceValidation(nil))
		assert.False(t, endpointPatchMayAffectResourceValidation(&v1.Endpoint{}))
	})
}

type fakeModelRegistryStorage struct {
	*storagemocks.MockStorage

	registries []v1.ModelRegistry
	listErr    error
	options    []storage.ListOption
}

func (s *fakeModelRegistryStorage) ListModelRegistry(option storage.ListOption) ([]v1.ModelRegistry, error) {
	s.options = append(s.options, option)

	if s.listErr != nil {
		return nil, s.listErr
	}

	return s.registries, nil
}

func modelSourceEndpoint(workspace string, model *v1.ModelSpec, engine string) *v1.Endpoint {
	return &v1.Endpoint{
		Metadata: &v1.Metadata{Name: "ep", Workspace: workspace},
		Spec: &v1.EndpointSpec{
			Cluster: "c1",
			Model:   model,
			Engine:  &v1.EndpointEngineSpec{Engine: engine, Version: "v1"},
		},
	}
}

func TestValidateEndpointModelSource(t *testing.T) {
	visible := []v1.ModelRegistry{{Metadata: &v1.Metadata{Name: "hf", Workspace: "ws-a"}}}

	t.Run("accepts a registry-backed model visible in the endpoint workspace", func(t *testing.T) {
		store := &fakeModelRegistryStorage{registries: visible}

		err := validateEndpointModelSource(store, modelSourceEndpoint("ws-a",
			&v1.ModelSpec{Registry: "hf", Name: "qwen3", Version: "latest"}, v1.EngineNameVLLM))

		assert.Nil(t, err)
		if assert.Len(t, store.options, 1) {
			assert.Contains(t, store.options[0].Filters, storage.Filter{
				Column: "metadata->workspace", Operator: "eq", Value: strconv.Quote("ws-a"),
			})
		}
	})

	t.Run("rejects a registry that lives in another workspace", func(t *testing.T) {
		// The registry exists, just not in ws-a: the lookup is workspace-scoped.
		store := &fakeModelRegistryStorage{}

		err := validateEndpointModelSource(store, modelSourceEndpoint("ws-a",
			&v1.ModelSpec{Registry: "other-ws-registry", Name: "qwen3", Version: "latest"}, v1.EngineNameVLLM))

		if assert.NotNil(t, err) {
			assert.Equal(t, "10229", err.Code)
			assert.Contains(t, err.Hint, "ws-a/other-ws-registry")
		}
	})

	t.Run("requires registry and name for an engine Neutree downloads for", func(t *testing.T) {
		for _, tc := range []struct {
			missing string
			model   *v1.ModelSpec
		}{
			{"spec.model.registry", &v1.ModelSpec{Name: "qwen3", Version: "latest"}},
			{"spec.model.name", &v1.ModelSpec{Registry: "hf", Version: "latest"}},
		} {
			for _, engine := range []string{v1.EngineNameVLLM, v1.EngineNameLlamaCpp, v1.EngineNameSGLang} {
				store := &fakeModelRegistryStorage{registries: visible}

				err := validateEndpointModelSource(store, modelSourceEndpoint("ws-a", tc.model, engine))

				if assert.NotNilf(t, err, "engine %s missing %s", engine, tc.missing) {
					assert.Equal(t, "10229", err.Code)
					assert.Contains(t, err.Hint, tc.missing+" is required")
				}
			}
		}
	})

	t.Run("accepts an empty version from an engine Neutree downloads for", func(t *testing.T) {
		// An empty version is not a missing field, it is the way to say "the
		// registry's default": Hugging Face and ModelScope resolve it to the
		// repository's default branch and BentoML to its latest version. The
		// remove_model_version_validation migration dropped the presence trigger for this reason, so versionless
		// endpoints exist in the wild and have always deployed.
		for _, engine := range []string{v1.EngineNameVLLM, v1.EngineNameLlamaCpp, v1.EngineNameSGLang} {
			store := &fakeModelRegistryStorage{registries: visible}

			err := validateEndpointModelSource(store, modelSourceEndpoint("ws-a",
				&v1.ModelSpec{Registry: "hf", Name: "qwen3"}, engine))

			assert.Nilf(t, err, "engine %s", engine)
		}
	})

	t.Run("accepts an empty model spec for an engine that ships its own model", func(t *testing.T) {
		// The Flex case: Neutree fetches nothing, so there is no registry, name
		// or version to give. The store is never consulted.
		store := &fakeModelRegistryStorage{}

		for _, model := range []*v1.ModelSpec{
			{},
			{Name: "packaged-ocr"},
			{Name: "packaged-ocr", Version: "v2"},
		} {
			assert.Nil(t, validateEndpointModelSource(store, modelSourceEndpoint("ws-a", model, "flex")))
		}

		assert.Empty(t, store.options)
	})

	t.Run("still checks a registry a self-contained engine does name", func(t *testing.T) {
		// Optional does not mean unchecked: naming another workspace's registry
		// is refused whichever engine asks.
		store := &fakeModelRegistryStorage{}

		err := validateEndpointModelSource(store, modelSourceEndpoint("ws-a",
			&v1.ModelSpec{Registry: "other-ws-registry", Name: "m"}, "flex"))

		if assert.NotNil(t, err) {
			assert.Equal(t, "10229", err.Code)
		}
	})

	t.Run("ignores an endpoint that carries no model spec", func(t *testing.T) {
		store := &fakeModelRegistryStorage{}

		err := validateEndpointModelSource(store, modelSourceEndpoint("ws-a", nil, "flex"))

		assert.Nil(t, err)
		assert.Empty(t, store.options)
	})
}

func TestEndpointPatchMayAffectModelSourceValidation(t *testing.T) {
	t.Run("skips a patch that touches neither model nor engine nor the replica count", func(t *testing.T) {
		assert.False(t, endpointPatchMayAffectModelSourceValidation(&v1.Endpoint{
			Spec: &v1.EndpointSpec{Cluster: "c2"},
		}))
	})

	t.Run("re-checks a patch that changes the replica count", func(t *testing.T) {
		// The count decides whether the check applies at all, so raising it off
		// zero has to be re-checked even though the patch names no model.
		replicas := 3

		assert.True(t, endpointPatchMayAffectModelSourceValidation(&v1.Endpoint{
			Spec: &v1.EndpointSpec{Replicas: v1.ReplicaSpec{Num: &replicas}},
		}))
	})

	t.Run("re-checks a patch that repoints the engine", func(t *testing.T) {
		// Whether a registry is required at all is the engine's answer, so an
		// engine change has to be re-checked even with spec.model untouched.
		assert.True(t, endpointPatchMayAffectModelSourceValidation(&v1.Endpoint{
			Spec: &v1.EndpointSpec{Engine: &v1.EndpointEngineSpec{Engine: v1.EngineNameVLLM}},
		}))
	})

	t.Run("re-checks a patch that changes the model", func(t *testing.T) {
		assert.True(t, endpointPatchMayAffectModelSourceValidation(&v1.Endpoint{
			Spec: &v1.EndpointSpec{Model: &v1.ModelSpec{Name: "other"}},
		}))
	})
}

// NEU-715: the UI pauses by resending the whole spec with replicas.num set to 0,
// so the pause carries spec.model and spec.engine and is judged on them. The
// replica-count exemption keeps a pause from being blocked by a model source the
// endpoint cannot fix while it is on its way down.
func TestValidateEndpointPatchModelSourcePause(t *testing.T) {
	zero, one := 0, 1

	// A vLLM endpoint that downloads its own model but names no registry -- a
	// spec the check genuinely rejects, so it shows the exemption at work rather
	// than the absence of anything to exempt.
	registryless := func(replicas *int) *v1.Endpoint {
		endpoint := modelSourceEndpoint("ws-a",
			&v1.ModelSpec{Name: "qwen3", Version: "latest"}, v1.EngineNameVLLM)
		endpoint.Spec.Replicas = v1.ReplicaSpec{Num: replicas}

		return endpoint
	}

	t.Run("lets a full-spec pause through", func(t *testing.T) {
		store := &fakeModelRegistryStorage{}
		patch := registryless(&zero)

		err := validateEndpointPatchModelSource(store, &endpointValidationInput{
			Operation: endpointValidationPatch,
			Patch:     *patch,
			New:       patch,
		})

		assert.Nil(t, err)
		assert.Empty(t, store.options, "a pause must not even look the registry up")
	})

	t.Run("lets a replicas-only pause through", func(t *testing.T) {
		store := &fakeModelRegistryStorage{}

		err := validateEndpointPatchModelSource(store, &endpointValidationInput{
			Operation: endpointValidationPatch,
			Patch:     v1.Endpoint{Spec: &v1.EndpointSpec{Replicas: v1.ReplicaSpec{Num: &zero}}},
			New:       registryless(&zero),
		})

		assert.Nil(t, err)
	})

	t.Run("still rejects a resume that leaves the registry empty", func(t *testing.T) {
		store := &fakeModelRegistryStorage{}

		err := validateEndpointPatchModelSource(store, &endpointValidationInput{
			Operation: endpointValidationPatch,
			Patch:     v1.Endpoint{Spec: &v1.EndpointSpec{Replicas: v1.ReplicaSpec{Num: &one}}},
			New:       registryless(&one),
		})

		if assert.NotNil(t, err) {
			assert.Equal(t, "10229", err.Code)
			assert.Contains(t, err.Hint, "spec.model.registry")
		}
	})

	t.Run("still rejects a full-spec edit that leaves the registry empty", func(t *testing.T) {
		store := &fakeModelRegistryStorage{}
		patch := registryless(&one)

		err := validateEndpointPatchModelSource(store, &endpointValidationInput{
			Operation: endpointValidationPatch,
			Patch:     *patch,
			New:       patch,
		})

		if assert.NotNil(t, err) {
			assert.Equal(t, "10229", err.Code)
		}
	})

	// An endpoint with no explicit replica count runs one replica, not zero, so
	// it must not fall through the pause exemption.
	t.Run("still rejects a patch that names no replica count", func(t *testing.T) {
		store := &fakeModelRegistryStorage{}
		patch := registryless(nil)

		err := validateEndpointPatchModelSource(store, &endpointValidationInput{
			Operation: endpointValidationPatch,
			Patch:     *patch,
			New:       patch,
		})

		if assert.NotNil(t, err) {
			assert.Equal(t, "10229", err.Code)
		}
	})
}

// The reported bug: a vLLM endpoint recorded without a model version --
// legal since remove_model_version_validation, and the shape endpoints created between then and
// the NEU-633 validation move carry -- was refused on the way back up from a
// pause. Nothing about it is invalid, so every direction has to pass.
func TestValidateEndpointPatchModelSourceEmptyVersion(t *testing.T) {
	zero, one := 0, 1

	versionless := func(replicas *int) *v1.Endpoint {
		endpoint := modelSourceEndpoint("ws-a",
			&v1.ModelSpec{Registry: "hf", Name: "qwen3"}, v1.EngineNameVLLM)
		endpoint.Spec.Replicas = v1.ReplicaSpec{Num: replicas}

		return endpoint
	}

	visible := []v1.ModelRegistry{{Metadata: &v1.Metadata{Name: "hf", Workspace: "ws-a"}}}

	for _, tc := range []struct {
		name     string
		replicas *int
	}{
		{"resumes", &one},
		{"pauses", &zero},
		{"edits with no replica count", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &fakeModelRegistryStorage{registries: visible}
			patch := versionless(tc.replicas)

			err := validateEndpointPatchModelSource(store, &endpointValidationInput{
				Operation: endpointValidationPatch,
				Patch:     *patch,
				New:       patch,
			})

			assert.Nil(t, err)
		})
	}
}

func TestValidateEndpointDeployTarget(t *testing.T) {
	cluster := v1.Cluster{Metadata: &v1.Metadata{Name: "cluster-a", Workspace: "team-a"}}

	target := func(cluster string, engine *v1.EndpointEngineSpec) *v1.Endpoint {
		return &v1.Endpoint{
			Metadata: &v1.Metadata{Name: "endpoint", Workspace: "team-a"},
			Spec:     &v1.EndpointSpec{Cluster: cluster, Engine: engine},
		}
	}
	registered := &v1.EndpointEngineSpec{Engine: testEngineName, Version: testEngineVersion}

	t.Run("accepts a registered cluster and engine version", func(t *testing.T) {
		store := &fakeClusterStorage{clusters: []v1.Cluster{cluster}}

		assert.Nil(t, validateEndpointDeployTarget(store, target("cluster-a", registered)))
	})

	t.Run("requires spec.engine", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			engine *v1.EndpointEngineSpec
			hint   string
		}{
			{"no engine at all", nil, "spec.engine.engine is required"},
			{"empty engine name", &v1.EndpointEngineSpec{Version: "v0.1"}, "spec.engine.engine is required"},
			{"empty version", &v1.EndpointEngineSpec{Engine: testEngineName}, "spec.engine.version is required"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				store := &fakeClusterStorage{clusters: []v1.Cluster{cluster}}

				err := validateEndpointDeployTarget(store, target("cluster-a", tc.engine))

				if assert.NotNil(t, err) {
					assert.Equal(t, "10232", err.Code)
					assert.Contains(t, err.Hint, tc.hint)
				}
			})
		}
	})

	t.Run("rejects a cluster that does not exist in the workspace", func(t *testing.T) {
		store := &fakeClusterStorage{}

		err := validateEndpointDeployTarget(store, target("no-such-cluster", registered))

		if assert.NotNil(t, err) {
			assert.Equal(t, "10233", err.Code)
			assert.Contains(t, err.Hint, "cluster team-a/no-such-cluster not found")
		}
		if assert.NotNil(t, store.listOption) {
			assert.Contains(t, store.listOption.Filters, storage.Filter{
				Column: "metadata->workspace", Operator: "eq", Value: strconv.Quote("team-a"),
			})
		}
	})

	t.Run("rejects an engine that does not exist in the workspace", func(t *testing.T) {
		store := &fakeClusterStorage{clusters: []v1.Cluster{cluster}, engines: []v1.Engine{}}

		err := validateEndpointDeployTarget(store, target("cluster-a", registered))

		if assert.NotNil(t, err) {
			assert.Equal(t, "10233", err.Code)
			assert.Contains(t, err.Hint, "engine team-a/vllm not found")
		}
	})

	t.Run("rejects a version the engine does not publish", func(t *testing.T) {
		store := &fakeClusterStorage{clusters: []v1.Cluster{cluster}}

		err := validateEndpointDeployTarget(store,
			target("cluster-a", &v1.EndpointEngineSpec{Engine: testEngineName, Version: "v9.9"}))

		if assert.NotNil(t, err) {
			assert.Equal(t, "10233", err.Code)
			assert.Contains(t, err.Hint, "has no version v9.9")
		}
	})

	t.Run("reads an engine row with no spec as having no version", func(t *testing.T) {
		// A malformed row must answer 400, not panic the request.
		store := &fakeClusterStorage{
			clusters: []v1.Cluster{cluster},
			engines:  []v1.Engine{{Metadata: &v1.Metadata{Name: testEngineName, Workspace: "team-a"}}},
		}

		err := validateEndpointDeployTarget(store, target("cluster-a", registered))

		if assert.NotNil(t, err) {
			assert.Equal(t, "10233", err.Code)
			assert.Contains(t, err.Hint, "has no version")
		}
	})

	t.Run("leaves an empty cluster to the database trigger", func(t *testing.T) {
		// spec.cluster is required by validate_endpoint_cluster_name (code
		// 10010); re-reporting it here would change the code the UI branches on.
		store := &fakeClusterStorage{}

		err := validateEndpointDeployTarget(store, target("", registered))

		assert.Nil(t, err)
		assert.Equal(t, 0, store.listCalls)
	})

	t.Run("reports a lookup failure as an internal error", func(t *testing.T) {
		store := &fakeClusterStorage{clusters: []v1.Cluster{cluster}, engineListError: assert.AnError}

		err := validateEndpointDeployTarget(store, target("cluster-a", registered))

		if assert.NotNil(t, err) {
			assert.Equal(t, http.StatusInternalServerError, validationErrStatus(err))
		}
	})
}

func TestValidateEndpointPatchEngineScope(t *testing.T) {
	current := &v1.Endpoint{
		Metadata: &v1.Metadata{Name: "endpoint", Workspace: "team-a"},
		Spec: &v1.EndpointSpec{
			Cluster: "cluster-a",
			Engine:  &v1.EndpointEngineSpec{Engine: testEngineName, Version: testEngineVersion},
		},
	}

	t.Run("skips a patch that carries no spec", func(t *testing.T) {
		// Nothing in the patch can clear the engine, so nothing is looked up --
		// which is also what keeps an unchanged cluster from being re-validated.
		store := &fakeClusterStorage{}

		err := validateEndpointPatchEngine(store, &endpointValidationInput{
			Patch: v1.Endpoint{Metadata: &v1.Metadata{Name: "endpoint"}},
			New:   current,
		})

		assert.Nil(t, err)
		assert.Equal(t, 0, store.engineListCalls)
		assert.Equal(t, 0, store.listCalls)
	})

	t.Run("rejects a spec patch that drops the engine", func(t *testing.T) {
		// PATCH replaces spec wholesale, so a spec sent without spec.engine
		// clears it: the endpoint would be left with nothing to deploy.
		store := &fakeClusterStorage{}
		cleared := &v1.Endpoint{
			Metadata: current.Metadata,
			Spec:     &v1.EndpointSpec{Cluster: "cluster-a"},
		}

		err := validateEndpointPatchEngine(store, &endpointValidationInput{
			Patch: v1.Endpoint{Spec: &v1.EndpointSpec{Cluster: "cluster-a"}},
			New:   cleared,
		})

		if assert.NotNil(t, err) {
			assert.Equal(t, "10232", err.Code)
			assert.Contains(t, err.Hint, "spec.engine.engine is required")
		}
	})

	t.Run("rejects a patch that blanks the engine version", func(t *testing.T) {
		store := &fakeClusterStorage{}
		patched := &v1.Endpoint{
			Metadata: current.Metadata,
			Spec: &v1.EndpointSpec{
				Cluster: "cluster-a",
				Engine:  &v1.EndpointEngineSpec{Engine: testEngineName},
			},
		}

		err := validateEndpointPatchEngine(store, &endpointValidationInput{
			Patch: v1.Endpoint{Spec: &v1.EndpointSpec{Engine: &v1.EndpointEngineSpec{Engine: testEngineName}}},
			New:   patched,
		})

		if assert.NotNil(t, err) {
			assert.Equal(t, "10232", err.Code)
			assert.Contains(t, err.Hint, "spec.engine.version is required")
		}
	})

	t.Run("rejects a patch that repoints at an unknown engine", func(t *testing.T) {
		store := &fakeClusterStorage{engines: []v1.Engine{}}
		next := &v1.EndpointEngineSpec{Engine: "no-such-engine", Version: "v1"}
		patched := &v1.Endpoint{
			Metadata: current.Metadata,
			Spec:     &v1.EndpointSpec{Cluster: "cluster-a", Engine: next},
		}

		err := validateEndpointPatchEngine(store, &endpointValidationInput{
			Patch: v1.Endpoint{Spec: &v1.EndpointSpec{Engine: next}},
			New:   patched,
		})

		if assert.NotNil(t, err) {
			assert.Equal(t, "10233", err.Code)
			assert.Contains(t, err.Hint, "engine team-a/no-such-engine not found")
		}
	})
}
