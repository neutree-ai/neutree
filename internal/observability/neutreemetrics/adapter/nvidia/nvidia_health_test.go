package nvidia

import (
	"context"
	"testing"

	prommodel "github.com/prometheus/common/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/internal/observability/neutreemetrics/model"
	"github.com/neutree-ai/neutree/internal/observability/neutreemetrics/promtext"
	"github.com/neutree-ai/neutree/pkg/nodeagent/adapter"
)

func TestNvidiaAdapterEvaluatesHardwareHealth(t *testing.T) {
	provider, ok := New().(adapter.HardwareHealthProvider)
	require.True(t, ok)

	cases := []struct {
		name                   string
		text                   string
		up                     bool
		annotationsUnavailable bool
		evaluated              bool
		healthy                bool
	}{
		{
			name:                   "unavailable node annotations skip NVLink failures",
			text:                   `DCGM_EXP_GPU_HEALTH_STATUS{UUID="GPU-abc",health_watch="NVLINK"} 20`,
			up:                     true,
			annotationsUnavailable: true,
		},
		{
			name:      "one zero sample",
			text:      `DCGM_EXP_GPU_HEALTH_STATUS{UUID="GPU-abc",health_watch="PCIE"} 0`,
			up:        true,
			evaluated: true,
			healthy:   true,
		},
		{
			name: "exporter counter type",
			text: `# TYPE DCGM_EXP_GPU_HEALTH_STATUS counter
DCGM_EXP_GPU_HEALTH_STATUS{UUID="GPU-abc",health_watch="ALL"} 0`,
			up:        true,
			evaluated: true,
			healthy:   true,
		},
		{
			name: "all zero samples",
			text: `DCGM_EXP_GPU_HEALTH_STATUS{UUID="GPU-abc",health_watch="ALL"} 0
DCGM_EXP_GPU_HEALTH_STATUS{UUID="GPU-abc",health_watch="DRIVER"} 0
DCGM_EXP_GPU_HEALTH_STATUS{UUID="GPU-abc",health_watch="INFOROM"} 0
DCGM_EXP_GPU_HEALTH_STATUS{UUID="GPU-abc",health_watch="MCU"} 0
DCGM_EXP_GPU_HEALTH_STATUS{UUID="GPU-abc",health_watch="MEM"} 0
DCGM_EXP_GPU_HEALTH_STATUS{UUID="GPU-abc",health_watch="NVLINK"} 0
DCGM_EXP_GPU_HEALTH_STATUS{UUID="GPU-abc",health_watch="PCIE"} 0
DCGM_EXP_GPU_HEALTH_STATUS{UUID="GPU-abc",health_watch="PMU"} 0
DCGM_EXP_GPU_HEALTH_STATUS{UUID="GPU-abc",health_watch="POWER"} 0
DCGM_EXP_GPU_HEALTH_STATUS{UUID="GPU-abc",health_watch="SM"} 0
DCGM_EXP_GPU_HEALTH_STATUS{UUID="GPU-abc",health_watch="THERMAL"} 0`,
			up:        true,
			evaluated: true,
			healthy:   true,
		},
		{
			name: "failure followed by warning and zero",
			text: `DCGM_EXP_GPU_HEALTH_STATUS{UUID="GPU-abc",health_watch="DRIVER"} 20
DCGM_EXP_GPU_HEALTH_STATUS{UUID="GPU-abc",health_watch="MCU"} 10
DCGM_EXP_GPU_HEALTH_STATUS{UUID="GPU-abc",health_watch="POWER"} 0`,
			up:        true,
			evaluated: true,
		},
		{
			name: "zero followed by failure",
			text: `DCGM_EXP_GPU_HEALTH_STATUS{UUID="GPU-abc",health_watch="DRIVER"} 0
DCGM_EXP_GPU_HEALTH_STATUS{UUID="GPU-abc",health_watch="MCU"} 20`,
			up:        true,
			evaluated: true,
		},
		{
			name: "ALL and later OK do not mask subsystem failure",
			text: `DCGM_EXP_GPU_HEALTH_STATUS{UUID="GPU-abc",health_watch="MEM",health_error_code="DCGM_FR_VOLATILE_DBE_DETECTED"} 20
DCGM_EXP_GPU_HEALTH_STATUS{UUID="GPU-abc",health_watch="MEM",health_error_code="DCGM_FR_OK"} 0
DCGM_EXP_GPU_HEALTH_STATUS{UUID="GPU-abc",health_watch="ALL",health_error_code="DCGM_FR_OK"} 0`,
			up:        true,
			evaluated: true,
		},
		{
			name: "same subsystem with OK before failure",
			text: `DCGM_EXP_GPU_HEALTH_STATUS{UUID="GPU-abc",health_watch="MCU",health_error_code="DCGM_FR_OK"} 0
DCGM_EXP_GPU_HEALTH_STATUS{UUID="GPU-abc",health_watch="MCU",health_error_code="DCGM_FR_UNKNOWN"} 20`,
			up:        true,
			evaluated: true,
		},
		{
			name: "other device failure does not affect current device",
			text: `DCGM_EXP_GPU_HEALTH_STATUS{UUID="GPU-def",health_watch="MEM"} 20
DCGM_EXP_GPU_HEALTH_STATUS{UUID="GPU-abc",health_watch="POWER"} 0`,
			up:        true,
			evaluated: true,
			healthy:   true,
		},
		{
			name: "other device zero does not match",
			text: `DCGM_EXP_GPU_HEALTH_STATUS{UUID="GPU-def",gpu="0",health_watch="ALL"} 0`,
			up:   true,
		},
		{name: "missing metric", text: `DCGM_FI_DEV_GPU_UTIL{UUID="GPU-abc"} 0`, up: true},
		{name: "empty metrics", up: true},
		{name: "DCGM warning", text: `DCGM_EXP_GPU_HEALTH_STATUS{UUID="GPU-abc",health_watch="POWER"} 10`, up: true, evaluated: true, healthy: true},
		{name: "DCGM failure", text: `DCGM_EXP_GPU_HEALTH_STATUS{UUID="GPU-abc",health_watch="POWER"} 20`, up: true, evaluated: true},
		{name: "exporter down", text: `DCGM_EXP_GPU_HEALTH_STATUS{UUID="GPU-abc",health_watch="ALL"} 0`},
		{name: "lowercase UUID label", text: `DCGM_EXP_GPU_HEALTH_STATUS{uuid="GPU-abc",health_watch="ALL"} 0`, up: true, evaluated: true, healthy: true},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			for _, initialHealth := range []bool{false, true} {
				hardware := adapter.HardwareSnapshot{Accelerator: v1.StaticNodeAcceleratorStatus{
					Type: v1.AcceleratorTypeNVIDIAGPU.String(),
					Devices: []v1.StaticNodeAcceleratorDeviceStatus{
						{ID: "0", UUID: "GPU-abc", MemoryMiB: 81920, Healthy: initialHealth},
						{ID: "1", UUID: "GPU-missing", Healthy: initialHealth},
					},
				}}
				original := hardware.Clone()

				result := provider.EvaluateHardwareHealth(hardware, adapter.CommonEvidence{
					ExporterText:               testCase.text,
					ExporterUp:                 testCase.up,
					NodeAnnotationsUnavailable: testCase.annotationsUnavailable,
				})

				wantHealthy := initialHealth
				if testCase.evaluated {
					wantHealthy = initialHealth && testCase.healthy
				}

				require.Len(t, result.Accelerator.Devices, 2)
				assert.Equal(t, wantHealthy, result.Accelerator.Devices[0].Healthy)
				assert.Equal(t, initialHealth, result.Accelerator.Devices[1].Healthy)
				assert.Equal(t, original, hardware)
				assert.Equal(t, original.Accelerator.Type, result.Accelerator.Type)
				assert.Equal(t, original.Accelerator.Devices[0].MemoryMiB, result.Accelerator.Devices[0].MemoryMiB)
			}
		})
	}
}

func TestNewNVLinkSkipMetricsHealthCheck(t *testing.T) {
	const annotationKey = "neutree.ai/ignore-nvlink-health-check"
	ignore := map[string]string{annotationKey: "true"}
	enabled := map[string]string{annotationKey: "false"}
	cases := []struct {
		name        string
		product     string
		annotations map[string]string
		labels      prommodel.Metric
		wantSkip    bool
	}{
		{name: "no annotations skip NVLink", product: "NVIDIA A100-SXM4-40GB", wantSkip: true},
		{name: "unrelated annotations skip NVLink", annotations: map[string]string{"other": "value"}, wantSkip: true},
		{name: "empty annotation skips NVLink", annotations: map[string]string{annotationKey: ""}, wantSkip: true},
		{name: "invalid annotation skips NVLink", annotations: map[string]string{annotationKey: "0"}, wantSkip: true},
		{name: "explicit true skips NVLink", product: "NVIDIA H100 SXM5", annotations: ignore, wantSkip: true},
		{name: "explicit false checks fixed fabric", product: "NVIDIA A100-SXM4-40GB", annotations: enabled},
		{name: "explicit false checks missing model", annotations: enabled},
		{name: "PCIe name variation", product: "NVIDIA A800-PCIE-80GB", annotations: enabled, wantSkip: true},
		{name: "PCIe name is case insensitive", product: "NVIDIA H100 pcie", annotations: enabled, wantSkip: true},
		{name: "NVL optional bridge model", product: "NVIDIA H100 NVL", annotations: enabled, wantSkip: true},
		{name: "other watch remains checked", product: "NVIDIA TITAN RTX", annotations: ignore, labels: prommodel.Metric{"health_watch": "ALL"}},
		{name: "optional bridge ignores fabric probe failure", product: "NVIDIA RTX A6000", annotations: enabled, wantSkip: true,
			labels: prommodel.Metric{"health_error_code": "DCGM_FR_FABRIC_PROBE_STATE"}},
		{name: "explicit true ignores other NVLink errors", product: "NVIDIA TITAN RTX", annotations: ignore, wantSkip: true,
			labels: prommodel.Metric{"health_error_code": "DCGM_FR_NVLINK_CRC_ERROR"}},
		{name: "missing error code keeps model exemption", product: "NVIDIA TITAN RTX", annotations: enabled, wantSkip: true, labels: prommodel.Metric{"health_error_code": ""}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sample := &prommodel.Sample{Value: nvidiaDCGMDeviceHealthFail, Metric: prommodel.Metric{
				prommodel.MetricNameLabel: nvidiaDCGMDeviceHealthMetric,
				"UUID":                    "GPU-abc", "modelName": prommodel.LabelValue(tc.product),
				"health_watch": "NVLINK", "health_error_code": "DCGM_FR_NVLINK_DOWN",
			}}
			for name, value := range tc.labels {
				sample.Metric[name] = value
			}

			skipCheck := newNVLinkSkipMetricsHealthCheck(tc.annotations)
			assert.Equal(t, tc.wantSkip, skipCheck != nil && skipCheck(sample))
		})
	}
}

func TestNvidiaHealthByUUIDCombinesIncidentFilters(t *testing.T) {
	first := func(sample *prommodel.Sample) bool {
		return promtext.LabelValue(sample, "UUID") == "GPU-abc" && promtext.Value(sample) == nvidiaDCGMDeviceHealthFail
	}
	second := func(sample *prommodel.Sample) bool {
		return promtext.LabelValue(sample, "UUID") == "GPU-def" && promtext.Value(sample) == nvidiaDCGMDeviceHealthFail
	}
	const raw = `DCGM_EXP_GPU_HEALTH_STATUS{UUID="GPU-abc",health_watch="NVLINK",health_error_code="DCGM_FR_NVLINK_DOWN"} 20
DCGM_EXP_GPU_HEALTH_STATUS{UUID="GPU-abc",health_watch="ALL"} 0
DCGM_EXP_GPU_HEALTH_STATUS{UUID="GPU-def",health_watch="NVLINK",health_error_code="DCGM_FR_NVLINK_DOWN"} 20
DCGM_EXP_GPU_HEALTH_STATUS{UUID="GPU-def",health_watch="ALL"} 0
DCGM_EXP_GPU_HEALTH_STATUS{UUID="GPU-other",health_watch="MEM",health_error_code="DCGM_FR_VOLATILE_DBE_DETECTED"} 20`

	for _, tc := range []struct {
		name    string
		filters []SkipMetricsHealthCheck
		first   bool
		second  bool
	}{
		{name: "no filters retains all failures"},
		{name: "first filter", filters: []SkipMetricsHealthCheck{first}, first: true},
		{name: "second filter", filters: []SkipMetricsHealthCheck{second}, second: true},
		{name: "any matching filter excludes the incident", filters: []SkipMetricsHealthCheck{nil, first, second}, first: true, second: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, map[string]bool{
				"GPU-abc": tc.first, "GPU-def": tc.second, "GPU-other": false,
			}, nvidiaHealthByUUID(raw, tc.filters...))
		})
	}
}

func TestNvidiaAdapterReportsAllUnallocatedDevicesAsFree(t *testing.T) {
	cases := []struct {
		name       string
		healthText string
	}{
		{
			name: "all healthy",
			healthText: `DCGM_EXP_GPU_HEALTH_STATUS{UUID="GPU-abc",health_watch="ALL"} 0
DCGM_EXP_GPU_HEALTH_STATUS{UUID="GPU-def",health_watch="ALL"} 0`,
		},
		{
			name: "one unhealthy",
			healthText: `DCGM_EXP_GPU_HEALTH_STATUS{UUID="GPU-abc",health_watch="ALL"} 20
DCGM_EXP_GPU_HEALTH_STATUS{UUID="GPU-def",health_watch="ALL"} 0`,
		},
		{
			name: "all unhealthy",
			healthText: `DCGM_EXP_GPU_HEALTH_STATUS{UUID="GPU-abc",health_watch="ALL"} 20
DCGM_EXP_GPU_HEALTH_STATUS{UUID="GPU-def",health_watch="ALL"} 20`,
		},
		{
			name: "subsystem failure alongside healthy ALL and duplicate MEM",
			healthText: `DCGM_EXP_GPU_HEALTH_STATUS{UUID="GPU-abc",health_watch="ALL",health_error_code="DCGM_FR_OK"} 0
DCGM_EXP_GPU_HEALTH_STATUS{UUID="GPU-abc",health_watch="MEM",health_error_code="DCGM_FR_VOLATILE_DBE_DETECTED"} 20
DCGM_EXP_GPU_HEALTH_STATUS{UUID="GPU-abc",health_watch="MEM",health_error_code="DCGM_FR_OK"} 0
DCGM_EXP_GPU_HEALTH_STATUS{UUID="GPU-def",health_watch="ALL",health_error_code="DCGM_FR_OK"} 0
DCGM_EXP_GPU_HEALTH_STATUS{UUID="GPU-def",health_watch="MCU",health_error_code="DCGM_FR_OK"} 0`,
		},
		{name: "missing health metrics"},
		{name: "other device health", healthText: `DCGM_EXP_GPU_HEALTH_STATUS{UUID="GPU-other",health_watch="ALL"} 0`},
		{name: "one missing health", healthText: `DCGM_EXP_GPU_HEALTH_STATUS{UUID="GPU-abc",health_watch="ALL"} 0`},
	}

	for _, clusterType := range []string{v1.SSHClusterType, v1.KubernetesClusterType} {
		for _, testCase := range cases {
			t.Run(clusterType+"/"+testCase.name, func(t *testing.T) {
				accelerator := &accelerator{}
				evidence := adapter.CommonEvidence{
					ExporterUp: true,
					ExporterText: nvidiaDCGMFixture("GPU-abc", "A100", "0", 0, 0, 81920) +
						nvidiaDCGMFixture("GPU-def", "A100", "1", 0, 0, 81920) + testCase.healthText,
					Labels: adapter.CanonicalLabels{ClusterType: clusterType, Node: "node-a"},
				}
				hardware := accelerator.EvaluateHardwareHealth(adapter.HardwareSnapshot{
					Accelerator: v1.StaticNodeAcceleratorStatus{
						Type: v1.AcceleratorTypeNVIDIAGPU.String(),
						Devices: []v1.StaticNodeAcceleratorDeviceStatus{
							{UUID: "GPU-abc", ProductModel: "A100", Healthy: true},
							{UUID: "GPU-def", ProductModel: "A100", Healthy: true},
						},
					},
				}, evidence)

				var result adapter.MetricResult
				var err error
				if clusterType == v1.SSHClusterType {
					result, err = accelerator.BuildStaticMetrics(context.Background(), hardware, adapter.StaticEvidence{
						Common:              evidence,
						AllocationAvailable: true,
					})
				} else {
					result, err = accelerator.BuildKubernetesMetrics(context.Background(), hardware, adapter.KubernetesEvidence{
						Common:              evidence,
						AllocationAvailable: true,
					})
				}
				require.NoError(t, err)
				assert.Equal(t, 2.0, requireNvidiaSample(t, result.Samples, "neutree_node_accelerator_free", nil).Value)
				assert.Equal(t, 2.0, requireNvidiaSample(t, result.Samples, "neutree_node_accelerator_total", nil).Value)
				assert.Zero(t, requireNvidiaSample(t, result.Samples, "neutree_node_accelerator_allocated", nil).Value)
			})
		}
	}
}

func TestNvidiaNodeGPUFreeMetricsExcludeOnlyAllocatedDevices(t *testing.T) {
	raw := nvidiaDCGMFixture("GPU-abc", "A100", "0", 0, 0, 81920) +
		nvidiaDCGMFixture("GPU-def", "A100", "1", 0, 0, 81920) +
		`DCGM_EXP_GPU_HEALTH_STATUS{UUID="GPU-abc",health_watch="ALL"} 0
DCGM_EXP_GPU_HEALTH_STATUS{UUID="GPU-def",health_watch="ALL"} 20`

	for _, allocatedUUID := range []string{"GPU-abc", "GPU-def"} {
		t.Run(allocatedUUID, func(t *testing.T) {
			samples := nvidiaNormalizeNodeGPUSamples(adapter.CanonicalLabels{}, raw, []model.EndpointAllocation{
				nvidiaTestAllocation("chat", "replica-a", allocatedUUID, "A100", 81920),
			})
			assert.Equal(t, 1.0, requireNvidiaSample(t, samples, "neutree_node_accelerator_free", nil).Value)
			assert.Equal(t, 2.0, requireNvidiaSample(t, samples, "neutree_node_accelerator_total", nil).Value)
			assert.Equal(t, 1.0, requireNvidiaSample(t, samples, "neutree_node_accelerator_allocated", nil).Value)
		})
	}
}
