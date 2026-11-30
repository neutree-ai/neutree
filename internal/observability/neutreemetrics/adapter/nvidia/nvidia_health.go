package nvidia

import (
	"strings"

	prommodel "github.com/prometheus/common/model"
	"k8s.io/klog/v2"

	"github.com/neutree-ai/neutree/internal/observability/neutreemetrics/promtext"
	"github.com/neutree-ai/neutree/pkg/nodeagent/adapter"
)

// nvidiaDCGMDeviceHealthMetric is DCGM Exporter's per-GPU health gauge:
// 0 = PASS, 10 = WARN, 20 = FAIL. health_watch identifies a subsystem or ALL;
// health_error_code, health_error_severity, and health_error_category describe errors.
// Only a FAIL health_watch series makes a GPU unhealthy; WARN is logged.
// See https://docs.nvidia.com/datacenter/dcgm/latest/reference/dcgm-exporter-metrics.html#gpu-health-status.
const nvidiaDCGMDeviceHealthMetric = "DCGM_EXP_GPU_HEALTH_STATUS"
const nvidiaDCGMDeviceHealthFail = 20
const nvidiaIgnoreNVLinkDownAnnotation = "neutree.ai/ignore-nvlink-down"

// SkipMetricsHealthCheck returns true for a metric excluded from health aggregation.
type SkipMetricsHealthCheck func(*prommodel.Sample) bool

func (*accelerator) EvaluateHardwareHealth(hardware adapter.HardwareSnapshot, evidence adapter.CommonEvidence) adapter.HardwareSnapshot {
	var HealthStatusByUUID map[string]bool

	if evidence.ExporterUp {
		var skipNVLinkDown SkipMetricsHealthCheck
		if !evidence.NodeAnnotationsUnavailable {
			skipNVLinkDown = newNVLinkDownSkipMetricsHealthCheck(evidence.NodeAnnotations)
		}

		HealthStatusByUUID = nvidiaHealthByUUID(evidence.ExporterText, skipNVLinkDown)
	}

	result := hardware.Clone()
	for deviceIndex, device := range result.Accelerator.Devices {
		if healthy, found := HealthStatusByUUID[device.UUID]; found {
			result.Accelerator.Devices[deviceIndex].Healthy = device.Healthy && healthy
		}
	}

	return result
}

func newNVLinkDownSkipMetricsHealthCheck(annotations map[string]string) SkipMetricsHealthCheck {
	var (
		ignoreNVLinkDown string
		configured       bool
	)

	if annotations != nil {
		ignoreNVLinkDown, configured = annotations[nvidiaIgnoreNVLinkDownAnnotation]
	}

	if configured && ignoreNVLinkDown != "true" {
		if ignoreNVLinkDown != "false" {
			klog.Warningf("Invalid %s annotation %q; retaining strict DCGM health checks", nvidiaIgnoreNVLinkDownAnnotation, ignoreNVLinkDown)
		}

		return nil
	}

	return func(sample *prommodel.Sample) bool {
		if promtext.Value(sample) != nvidiaDCGMDeviceHealthFail ||
			promtext.LabelValue(sample, "health_watch") != "NVLINK" ||
			promtext.LabelValue(sample, "health_error_code") != "DCGM_FR_NVLINK_DOWN" {
			return false
		}

		return ignoreNVLinkDown == "true" || nvidiaOptionalNVLinkBridgeProduct(promtext.LabelValue(sample, "modelName", "model"))
	}
}

func nvidiaHealthByUUID(raw string, skipChecks ...SkipMetricsHealthCheck) map[string]bool {
	HealthStatusByUUID := make(map[string]bool)

	for _, sample := range promtext.ParseVector(raw) {
		if promtext.MetricName(sample) != nvidiaDCGMDeviceHealthMetric {
			continue
		}

		uuid := promtext.LabelValue(sample, "UUID", "uuid")
		healthWatch := promtext.LabelValue(sample, "health_watch")
		healthStatus := promtext.Value(sample)

		if uuid == "" || healthWatch == "" {
			klog.Warningf("Skipping NVIDIA GPU health metric with missing labels: UUID=%q, health_watch=%q, value=%v", uuid, healthWatch, healthStatus)
			continue
		}

		skipMetric := false

		for _, skipCheck := range skipChecks {
			if skipCheck != nil && skipCheck(sample) {
				klog.V(4).InfoS("Filtering NVIDIA GPU health incident", "uuid", uuid, "health_watch", healthWatch,
					"health_error_code", promtext.LabelValue(sample, "health_error_code"))

				skipMetric = true

				break
			}
		}

		if skipMetric {
			continue
		}

		if healthStatus != 0 {
			klog.Warningf("NVIDIA GPU health metric is nonzero: UUID=%q, health_watch=%q, health_error_code=%q, value=%v",
				uuid, healthWatch, promtext.LabelValue(sample, "health_error_code"), healthStatus)
		}

		if _, found := HealthStatusByUUID[uuid]; !found {
			HealthStatusByUUID[uuid] = true
		}

		if healthStatus == nvidiaDCGMDeviceHealthFail {
			HealthStatusByUUID[uuid] = false
		}
	}

	return HealthStatusByUUID
}

// PCIe names use the default policy; other optional-bridge boards are matched explicitly.
func nvidiaOptionalNVLinkBridgeProduct(product string) bool {
	product = strings.TrimPrefix(strings.TrimSpace(product), "NVIDIA ")
	if strings.Contains(strings.ToUpper(product), "PCIE") {
		return true
	}

	switch product {
	case "TITAN RTX",
		"GeForce RTX 2070 SUPER", "GeForce RTX 2080", "GeForce RTX 2080 SUPER", "GeForce RTX 2080 Ti",
		"GeForce RTX 3090", "GeForce RTX 3090 Ti",
		"Quadro GP100", "Quadro GV100", "Quadro RTX 5000", "Quadro RTX 6000", "Quadro RTX 8000",
		"RTX A4500", "RTX A5000", "RTX A5500", "RTX A6000", "A30", "A40", "A800 40GB Active",
		"H100 NVL 94GB", "H100 NVL", "H800 NVL 94GB", "H800 NVL", "H200 NVL 141GB", "H200 NVL",
		"A30X", "A100X", "AX800":
		return true
	default:
		return false
	}
}
