package accelerator

import (
	"fmt"
	"maps"
	"strconv"

	"k8s.io/klog/v2"

	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/internal/accelerator/plugin"
	accpkg "github.com/neutree-ai/neutree/pkg/accelerator"
)

// ConvertToRay converts CPU and memory, then lets the accelerator plugin add its
// part. A custom resource that is not a number is dropped.
func ConvertToRay(acceleratorMgr Manager, input accpkg.ConvertInput) (*v1.RayResourceSpec, error) {
	spec := input.Spec
	if spec == nil {
		return nil, fmt.Errorf("resource spec cannot be nil")
	}

	result := &v1.RayResourceSpec{
		Resources: make(map[string]float64),
	}

	appendResource := []*v1.RayResourceSpec{}

	// Convert CPU and Memory first
	commonResult := convertCPUToRay(spec)
	appendResource = append(appendResource, commonResult)

	acceleratorType := spec.GetAcceleratorType()

	if acceleratorType == "" {
		klog.V(4).InfoS("No accelerator type specified, using CPU-only configuration")
	} else {
		klog.V(4).InfoS("Converting resource spec to Ray",
			"acceleratorType", acceleratorType,
			"gpu", spec.GPU,
			"cpu", spec.CPU,
			"memory", spec.Memory,
		)

		converter, ok := acceleratorMgr.GetConverter(acceleratorType)
		if !ok {
			err := fmt.Errorf("no converter found for accelerator type: %s", acceleratorType)
			klog.ErrorS(err, "Conversion failed",
				"acceleratorType", acceleratorType,
			)

			return nil, err
		}

		acceleratorResult, err := converter.ConvertToRay(input)
		if err != nil {
			klog.ErrorS(err, "Converter execution failed",
				"acceleratorType", acceleratorType,
				"spec", spec,
			)

			return nil, fmt.Errorf("conversion failed for %s: %w", acceleratorType, err)
		}

		appendResource = append(appendResource, acceleratorResult)
	}

	for _, res := range appendResource {
		if res == nil {
			continue
		}

		result.NumGPUs += res.NumGPUs
		result.NumCPUs += res.NumCPUs
		result.Memory += res.Memory

		if res.Resources != nil {
			maps.Copy(result.Resources, res.Resources)
		}
	}

	// Add custom resources
	for k, v := range spec.GetCustomResources() {
		// Try to convert to number
		if floatVal, err := strconv.ParseFloat(v, 64); err == nil {
			result.Resources[k] = floatVal
		} else {
			klog.Warningf("Failed to parse custom resource %s value %s to float: %v", k, v, err)
		}
	}

	klog.V(4).InfoS("Conversion successful",
		"acceleratorType", acceleratorType,
		"numGPUs", result.NumGPUs,
		"numCPUs", result.NumCPUs,
		"memory", result.Memory,
		"resources", result.Resources,
	)

	return result, nil
}

// ConvertToKubernetes converts CPU and memory, then lets the accelerator plugin
// add its part.
func ConvertToKubernetes(acceleratorMgr Manager, input accpkg.ConvertInput) (*v1.KubernetesResourceSpec, error) {
	spec := input.Spec
	if spec == nil {
		return nil, fmt.Errorf("resource spec cannot be nil")
	}

	result := &v1.KubernetesResourceSpec{
		Requests:     make(map[string]string),
		Limits:       make(map[string]string),
		NodeSelector: make(map[string]string),
		Annotations:  make(map[string]string),
		Env:          make(map[string]string),
	}

	appendResource := []*v1.KubernetesResourceSpec{}

	// Convert CPU and Memory first
	commonResult := convertCPUToKubernetes(spec)
	appendResource = append(appendResource, commonResult)

	acceleratorType := spec.GetAcceleratorType()

	if acceleratorType == "" {
		klog.V(4).InfoS("No accelerator type specified, using CPU-only configuration")
	} else {
		klog.V(4).InfoS("Converting resource spec to Kubernetes",
			"acceleratorType", acceleratorType,
			"gpu", spec.GPU,
			"cpu", spec.CPU,
		)

		converter, ok := acceleratorMgr.GetConverter(acceleratorType)
		if !ok {
			err := fmt.Errorf("no converter found for accelerator type: %s", acceleratorType)
			klog.ErrorS(err, "Conversion failed",
				"acceleratorType", acceleratorType,
			)

			return nil, err
		}

		acceleratorResult, err := converter.ConvertToKubernetes(input)
		if err != nil {
			klog.ErrorS(err, "Converter execution failed",
				"acceleratorType", acceleratorType,
				"spec", spec,
			)

			return nil, fmt.Errorf("conversion failed for %s: %w", acceleratorType, err)
		}

		klog.V(4).InfoS("Conversion successful",
			"acceleratorType", acceleratorType,
			"requests", result.Requests,
		)

		appendResource = append(appendResource, acceleratorResult)
	}

	for _, res := range appendResource {
		if res == nil {
			continue
		}

		if res.Requests != nil {
			maps.Copy(result.Requests, res.Requests)
		}

		if res.Limits != nil {
			maps.Copy(result.Limits, res.Limits)
		}

		if res.NodeSelector != nil {
			maps.Copy(result.NodeSelector, res.NodeSelector)
		}

		if res.Annotations != nil {
			maps.Copy(result.Annotations, res.Annotations)
		}

		if res.Env != nil {
			maps.Copy(result.Env, res.Env)
		}
	}

	if input.Placement != nil {
		for key, value := range input.Placement.NodeSelector {
			if required, exists := result.NodeSelector[key]; exists && required != value {
				return nil, fmt.Errorf("node selector %q conflicts with accelerator requirements", key)
			}

			result.NodeSelector[key] = value
		}
	}

	// Add custom resources
	for k, v := range spec.GetCustomResources() {
		result.Requests[k] = v
		result.Limits[k] = v
	}

	return result, nil
}

func convertCPUToRay(spec *v1.ResourceSpec) *v1.RayResourceSpec {
	res := &v1.RayResourceSpec{
		Resources: make(map[string]float64),
	}

	if spec.GetCPUCount() > 0 {
		res.NumCPUs = spec.GetCPUCount()
	}

	if spec.GetMemoryInGB() > 0 {
		res.Memory = spec.GetMemoryInGB() * plugin.BytesPerGiB
	}

	return res
}

func convertCPUToKubernetes(spec *v1.ResourceSpec) *v1.KubernetesResourceSpec {
	res := &v1.KubernetesResourceSpec{
		Requests:     make(map[string]string),
		Limits:       make(map[string]string),
		NodeSelector: make(map[string]string),
		Annotations:  make(map[string]string),
	}

	if spec.GetCPUCount() > 0 {
		cpuStr := fmt.Sprintf("%.0f", spec.GetCPUCount())
		res.Requests["cpu"] = cpuStr
		res.Limits["cpu"] = cpuStr
	}

	if spec.GetMemoryInGB() > 0 {
		memoryStr := fmt.Sprintf("%.0fGi", spec.GetMemoryInGB())
		res.Requests["memory"] = memoryStr
		res.Limits["memory"] = memoryStr
	}

	return res
}
