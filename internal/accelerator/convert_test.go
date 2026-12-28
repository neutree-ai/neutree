package accelerator_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/internal/accelerator"
	acceleratormocks "github.com/neutree-ai/neutree/internal/accelerator/mocks"
	"github.com/neutree-ai/neutree/internal/accelerator/plugin"
	accpkg "github.com/neutree-ai/neutree/pkg/accelerator"
)

func TestConverterManager_ConvertToRay_NVIDIA(t *testing.T) {

	mgr := &acceleratormocks.MockManager{}
	mgr.On("GetConverter", "nvidia_gpu").Return(plugin.NewGPUConverter(), true)

	gpu := "2"
	cpu := "16"
	memory := "64"
	spec := &v1.ResourceSpec{
		GPU:    &gpu,
		CPU:    &cpu,
		Memory: &memory,
	}
	spec.SetAcceleratorType(string(v1.AcceleratorTypeNVIDIAGPU))
	spec.SetAcceleratorProduct("NVIDIA-L20")
	spec.AddCustomResource("rdma/hca", "2")

	ray, err := accelerator.ConvertToRay(mgr, accpkg.ConvertInput{Spec: spec})
	require.NoError(t, err)
	assert.NotNil(t, ray)
	assert.Equal(t, float64(2), ray.NumGPUs)
	assert.Equal(t, float64(16), ray.NumCPUs)
	assert.Equal(t, float64(64*plugin.BytesPerGiB), ray.Memory)
	assert.Equal(t, float64(2), ray.Resources["NVIDIA-L20"])
	assert.Equal(t, float64(2), ray.Resources["rdma/hca"])
}

func TestConverterManager_ConvertToRay_Accelerator_ZeroCount(t *testing.T) {

	mgr := &acceleratormocks.MockManager{}
	mgr.On("GetConverter", "nvidia_gpu").Return(plugin.NewGPUConverter(), true)

	gpu := "0"
	cpu := "16"
	memory := "64"
	spec := &v1.ResourceSpec{
		GPU:    &gpu,
		CPU:    &cpu,
		Memory: &memory,
	}
	spec.SetAcceleratorType(string(v1.AcceleratorTypeNVIDIAGPU))
	spec.SetAcceleratorProduct("NVIDIA-L20")
	spec.AddCustomResource("rdma/hca", "2")

	ray, err := accelerator.ConvertToRay(mgr, accpkg.ConvertInput{Spec: spec})
	require.NoError(t, err)
	assert.NotNil(t, ray)
	assert.Equal(t, float64(0), ray.NumGPUs)
	assert.Equal(t, float64(16), ray.NumCPUs)
	assert.Equal(t, float64(64*plugin.BytesPerGiB), ray.Memory)
	assert.Equal(t, float64(0), ray.Resources["NVIDIA-L20"])
	assert.Equal(t, float64(2), ray.Resources["rdma/hca"])
}

func TestConverterManager_ConvertToKubernetes_NVIDIA(t *testing.T) {
	mgr := &acceleratormocks.MockManager{}

	mgr.On("GetConverter", "nvidia_gpu").Return(plugin.NewGPUConverter(), true)

	gpu := "1"
	cpu := "8"
	memory := "32"
	spec := &v1.ResourceSpec{
		GPU:    &gpu,
		CPU:    &cpu,
		Memory: &memory,
	}
	spec.SetAcceleratorType(string(v1.AcceleratorTypeNVIDIAGPU))
	spec.SetAcceleratorProduct("NVIDIA-L20")

	k8s, err := accelerator.ConvertToKubernetes(mgr, accpkg.ConvertInput{Spec: spec})
	require.NoError(t, err)
	assert.NotNil(t, k8s)
	assert.Equal(t, "1", k8s.Requests["nvidia.com/gpu"])
	assert.Equal(t, "1", k8s.Limits["nvidia.com/gpu"])
	assert.Equal(t, "8", k8s.Requests["cpu"])
	assert.Equal(t, "32Gi", k8s.Requests["memory"])
	assert.Equal(t, "NVIDIA-L20", k8s.NodeSelector["nvidia.com/gpu.product"])
}

func TestConverterManager_ConvertToKubernetes_Accelerator_ZeroCount(t *testing.T) {
	mgr := &acceleratormocks.MockManager{}

	mgr.On("GetConverter", "nvidia_gpu").Return(plugin.NewGPUConverter(), true)

	gpu := "0"
	cpu := "8"
	memory := "32"
	spec := &v1.ResourceSpec{
		GPU:    &gpu,
		CPU:    &cpu,
		Memory: &memory,
	}
	spec.SetAcceleratorType(string(v1.AcceleratorTypeNVIDIAGPU))
	spec.SetAcceleratorProduct("NVIDIA-L20")

	k8s, err := accelerator.ConvertToKubernetes(mgr, accpkg.ConvertInput{Spec: spec})
	require.NoError(t, err)
	assert.NotNil(t, k8s)
	assert.Equal(t, "", k8s.Requests["nvidia.com/gpu"])
	assert.Equal(t, "", k8s.Limits["nvidia.com/gpu"])
	assert.Equal(t, "8", k8s.Requests["cpu"])
	assert.Equal(t, "32Gi", k8s.Requests["memory"])
	assert.Equal(t, "", k8s.NodeSelector["nvidia.com/gpu.product"])
	assert.Equal(t, "none", k8s.Env["NVIDIA_VISIBLE_DEVICES"])
}

func TestConverterManager_ConvertToRay_AMD(t *testing.T) {
	mgr := &acceleratormocks.MockManager{}

	mgr.On("GetConverter", "amd_gpu").Return(plugin.NewAMDGPUConverter(), true)

	gpu := "1"
	cpu := "8"
	memory := "32"
	spec := &v1.ResourceSpec{
		GPU:    &gpu,
		CPU:    &cpu,
		Memory: &memory,
	}
	spec.SetAcceleratorType(string(v1.AcceleratorTypeAMDGPU))
	spec.SetAcceleratorProduct("AMD_Instinct_MI300X_VF")

	ray, err := accelerator.ConvertToRay(mgr, accpkg.ConvertInput{Spec: spec})
	require.NoError(t, err)
	assert.NotNil(t, ray)
	assert.Equal(t, float64(1), ray.NumGPUs)
	assert.Equal(t, float64(8), ray.NumCPUs)
	assert.Equal(t, float64(1), ray.Resources["AMD_Instinct_MI300X_VF"])
}

func TestConverterManager_ConvertToKubernetes_AMD(t *testing.T) {
	mgr := &acceleratormocks.MockManager{}

	mgr.On("GetConverter", "amd_gpu").Return(plugin.NewAMDGPUConverter(), true)

	gpu := "1"
	cpu := "8"
	memory := "32"
	spec := &v1.ResourceSpec{
		GPU:    &gpu,
		CPU:    &cpu,
		Memory: &memory,
	}
	spec.SetAcceleratorType(string(v1.AcceleratorTypeAMDGPU))
	spec.SetAcceleratorProduct("AMD_Instinct_MI300X_VF")
	spec.AddCustomResource("hugepages-2Mi", "1024Mi")

	k8s, err := accelerator.ConvertToKubernetes(mgr, accpkg.ConvertInput{Spec: spec})
	require.NoError(t, err)
	assert.NotNil(t, k8s)
	assert.Equal(t, "1", k8s.Requests["amd.com/gpu"])
	assert.Equal(t, "1", k8s.Limits["amd.com/gpu"])
	assert.Equal(t, "AMD_Instinct_MI300X_VF", k8s.NodeSelector["amd.com/gpu.product-name"])
	assert.Equal(t, "1024Mi", k8s.Requests["hugepages-2Mi"])
}

func TestConverterManager_CPUOnly(t *testing.T) {
	mgr := &acceleratormocks.MockManager{}

	cpu := "4"
	memory := "8"
	spec := &v1.ResourceSpec{
		CPU:    &cpu,
		Memory: &memory,
	}

	ray, err := accelerator.ConvertToRay(mgr, accpkg.ConvertInput{Spec: spec})
	require.NoError(t, err)
	assert.NotNil(t, ray)
	assert.Equal(t, float64(0), ray.NumGPUs)
	assert.Equal(t, float64(4), ray.NumCPUs)
	assert.Equal(t, float64(8*plugin.BytesPerGiB), ray.Memory)

	k8s, err := accelerator.ConvertToKubernetes(mgr, accpkg.ConvertInput{Spec: spec})
	require.NoError(t, err)
	assert.NotNil(t, k8s)
	assert.Equal(t, "4", k8s.Requests["cpu"])
	assert.Equal(t, "8Gi", k8s.Requests["memory"])
}

func TestKubernetesPlacementNodeSelector(t *testing.T) {
	manager := accelerator.NewManager()
	const productKey = plugin.NvidiaGPUKubernetesNodeSelectorKey
	for _, test := range []struct {
		name     string
		product  string
		selector map[string]string
		conflict bool
	}{
		{"CPU labels", "", map[string]string{"team": "blue"}, false},
		{"same product", "Tesla-T4", map[string]string{"team": "blue", productKey: "Tesla-T4"}, false},
		{"conflicting product", "Tesla-T4", map[string]string{productKey: "L20"}, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			spec := &v1.ResourceSpec{}
			if test.product != "" {
				count := "1"
				spec.GPU = &count
				spec.SetAcceleratorType(string(v1.AcceleratorTypeNVIDIAGPU))
				spec.SetAcceleratorProduct(test.product)
			}

			input := accpkg.ConvertInput{Spec: spec, Placement: &v1.Placement{NodeSelector: test.selector}}
			result, err := accelerator.ConvertToKubernetes(manager, input)
			if test.conflict {
				require.ErrorContains(t, err, productKey)
				return
			}

			require.NoError(t, err)
			require.Equal(t, test.selector, result.NodeSelector)
		})
	}
}

func TestCPUOnly_MinimalConfig(t *testing.T) {
	mgr := &acceleratormocks.MockManager{}

	spec := &v1.ResourceSpec{}

	ray, err := accelerator.ConvertToRay(mgr, accpkg.ConvertInput{Spec: spec})
	require.NoError(t, err)
	assert.NotNil(t, ray)
	assert.Equal(t, float64(0), ray.NumGPUs)
	assert.Equal(t, float64(0), ray.NumCPUs)
	assert.Equal(t, float64(0), ray.Memory)

	k8s, err := accelerator.ConvertToKubernetes(mgr, accpkg.ConvertInput{Spec: spec})
	require.NoError(t, err)
	assert.NotNil(t, k8s)
	assert.Empty(t, k8s.Requests)
	assert.Empty(t, k8s.Limits)
}

func TestConverterManager_CPUOnly_OnlyCPU(t *testing.T) {
	mgr := &acceleratormocks.MockManager{}

	cpu := "2"
	spec := &v1.ResourceSpec{
		CPU: &cpu,
	}

	ray, err := accelerator.ConvertToRay(mgr, accpkg.ConvertInput{Spec: spec})
	require.NoError(t, err)
	assert.NotNil(t, ray)
	assert.Equal(t, float64(2), ray.NumCPUs)
	assert.Equal(t, float64(0), ray.Memory)

	k8s, err := accelerator.ConvertToKubernetes(mgr, accpkg.ConvertInput{Spec: spec})
	require.NoError(t, err)
	assert.NotNil(t, k8s)
	assert.Equal(t, "2", k8s.Requests["cpu"])
	assert.Empty(t, k8s.Requests["memory"])
}

func TestCPUOnly_OnlyMemory(t *testing.T) {
	mgr := &acceleratormocks.MockManager{}

	memory := "16"
	spec := &v1.ResourceSpec{
		Memory: &memory,
	}

	ray, err := accelerator.ConvertToRay(mgr, accpkg.ConvertInput{Spec: spec})
	require.NoError(t, err)
	assert.NotNil(t, ray)
	assert.Equal(t, float64(0), ray.NumCPUs)
	assert.Equal(t, float64(16*plugin.BytesPerGiB), ray.Memory)

	k8s, err := accelerator.ConvertToKubernetes(mgr, accpkg.ConvertInput{Spec: spec})
	require.NoError(t, err)
	assert.NotNil(t, k8s)
	assert.Equal(t, "16Gi", k8s.Requests["memory"])
	assert.Empty(t, k8s.Requests["cpu"])
}

func TestGPUZero_NoAcceleratorType(t *testing.T) {
	mgr := &acceleratormocks.MockManager{}

	gpu := "0"
	cpu := "4"
	memory := "8"
	spec := &v1.ResourceSpec{
		GPU:    &gpu,
		CPU:    &cpu,
		Memory: &memory,
	}

	ray, err := accelerator.ConvertToRay(mgr, accpkg.ConvertInput{Spec: spec})
	require.NoError(t, err)
	assert.NotNil(t, ray)
	assert.Equal(t, float64(0), ray.NumGPUs)
	assert.Equal(t, float64(4), ray.NumCPUs)
	assert.Equal(t, float64(8*plugin.BytesPerGiB), ray.Memory)

	k8s, err := accelerator.ConvertToKubernetes(mgr, accpkg.ConvertInput{Spec: spec})
	require.NoError(t, err)
	assert.NotNil(t, k8s)
	assert.Equal(t, "4", k8s.Requests["cpu"])
	assert.Equal(t, "8Gi", k8s.Requests["memory"])
}

func TestNoConverterFound(t *testing.T) {
	mgr := &acceleratormocks.MockManager{}

	mgr.On("GetConverter", "unknown_gpu").Return(nil, false)

	gpu := "1"
	spec := &v1.ResourceSpec{
		GPU: &gpu,
	}
	spec.SetAcceleratorType("unknown_gpu")

	_, err := accelerator.ConvertToRay(mgr, accpkg.ConvertInput{Spec: spec})
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "no converter found")

	_, err = accelerator.ConvertToKubernetes(mgr, accpkg.ConvertInput{Spec: spec})
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "no converter found")
}
