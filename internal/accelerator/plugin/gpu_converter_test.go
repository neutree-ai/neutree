package plugin

import (
	"testing"

	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/internal/util"
	"github.com/neutree-ai/neutree/pkg/accelerator"
	"github.com/stretchr/testify/require"
	"k8s.io/utils/pointer"
)

func TestGPUDeviceSelection(t *testing.T) {
	cluster := &v1.Cluster{Spec: &v1.ClusterSpec{AcceleratorVirtualization: &v1.AcceleratorVirtualizationSpec{Enabled: true}}}
	resources := &v1.ResourceSpec{Accelerator: map[string]string{"type": "nvidia_gpu"}}
	plugin := &GPUAcceleratorPlugin{}
	require.NoError(t, plugin.ValidateDevicePlacement(cluster, resources, []string{"GPU-aabbccdd-1111-2222-3333-444444444444"}))
	for _, id := range []string{"GPU-1", "MIG-GPU-aabbccdd-1111-2222-3333-444444444444/1/1", "0"} {
		require.Error(t, plugin.ValidateDevicePlacement(cluster, resources, []string{id}))
	}
}

func TestVirtualGPUPlacementUsesParentDevice(t *testing.T) {
	spec := &v1.ResourceSpec{GPU: pointer.String("1"), Accelerator: map[string]string{
		v1.AcceleratorTypeKey:                    string(v1.AcceleratorTypeNVIDIAGPU),
		v1.AcceleratorVirtualizationMemoryMiBKey: "4096",
	}}
	deviceID := "GPU-11111111-1111-1111-1111-111111111111"
	resources, err := NewGPUConverter().ConvertToKubernetes(accelerator.ConvertInput{
		Spec:      spec,
		Placement: &v1.Placement{DeviceSelector: []v1.DeviceSelector{{Node: "worker", IDs: []string{deviceID}}}},
	})
	require.NoError(t, err)
	require.Equal(t, deviceID, resources.Annotations["nvidia.com/use-gpuuuid"])
	require.Equal(t, "true", resources.NodeSelector[NvidiaGPUVirtualizationLabelKey])
	require.Equal(t, "4096", resources.Limits[NvidiaGPUMemoryResource.String()])
}

func TestNVIDIAGPU_ConvertToKubernetes(t *testing.T) {
	tests := []struct {
		name             string
		resourceInfo     *v1.ResourceSpec
		expectedResource *v1.KubernetesResourceSpec
		wantErr          bool
	}{
		{
			name: "Convert NVIDIA GPU resource spec to Kubernetes",
			resourceInfo: &v1.ResourceSpec{
				GPU:    pointer.String("2"),
				CPU:    pointer.String("8"),
				Memory: pointer.String("32"),
				Accelerator: map[string]string{
					v1.AcceleratorTypeKey:    string(v1.AcceleratorTypeNVIDIAGPU),
					v1.AcceleratorProductKey: "Tesla-T4",
				},
			},
			expectedResource: &v1.KubernetesResourceSpec{
				Requests: map[string]string{
					NvidiaGPUKubernetesResource.String(): "2",
				},
				Limits: map[string]string{
					NvidiaGPUKubernetesResource.String(): "2",
				},
				NodeSelector: map[string]string{
					NvidiaGPUKubernetesNodeSelectorKey: "Tesla-T4",
				},
			},
			wantErr: false,
		},
		{
			name: "Convert NVIDIA GPU resource spec with zero GPU to Kubernetes",
			resourceInfo: &v1.ResourceSpec{
				GPU:    pointer.String("0"),
				CPU:    pointer.String("8"),
				Memory: pointer.String("32"),
				Accelerator: map[string]string{
					v1.AcceleratorTypeKey:    string(v1.AcceleratorTypeNVIDIAGPU),
					v1.AcceleratorProductKey: "Tesla-T4",
				},
			},
			expectedResource: &v1.KubernetesResourceSpec{
				Requests:     map[string]string{},
				Limits:       map[string]string{},
				NodeSelector: map[string]string{},
				Env: map[string]string{
					"NVIDIA_VISIBLE_DEVICES": "none",
				},
			},
			wantErr: false,
		},

		{
			name: "Convert NVIDIA GPU resource spec with nil GPU to Kubernetes",
			resourceInfo: &v1.ResourceSpec{
				CPU:    pointer.String("16"),
				Memory: pointer.String("64"),
				Accelerator: map[string]string{
					v1.AcceleratorTypeKey:    string(v1.AcceleratorTypeNVIDIAGPU),
					v1.AcceleratorProductKey: "NVIDIA_A100",
				},
			},
			expectedResource: &v1.KubernetesResourceSpec{
				Requests:     map[string]string{},
				Limits:       map[string]string{},
				NodeSelector: map[string]string{},
				Env: map[string]string{
					"NVIDIA_VISIBLE_DEVICES": "none",
				},
			},
			wantErr: false,
		},
		{
			name: "Convert NVIDIA GPU resource spec with none product to Kubernetes",
			resourceInfo: &v1.ResourceSpec{
				GPU:    pointer.String("3"),
				CPU:    pointer.String("16"),
				Memory: pointer.String("64"),
				Accelerator: map[string]string{
					v1.AcceleratorTypeKey: string(v1.AcceleratorTypeNVIDIAGPU),
				},
			},
			expectedResource: &v1.KubernetesResourceSpec{
				Requests: map[string]string{
					NvidiaGPUKubernetesResource.String(): "3",
				},
				Limits: map[string]string{
					NvidiaGPUKubernetesResource.String(): "3",
				},
				NodeSelector: map[string]string{},
			},
			wantErr: false,
		},
		{
			name:             "Convert nil resource spec",
			resourceInfo:     nil,
			expectedResource: nil,
			wantErr:          true,
		},
		{
			name: "Convert NVIDIA GPU resource spec with wrong accelerator type",
			resourceInfo: &v1.ResourceSpec{
				GPU:    pointer.String("2"),
				CPU:    pointer.String("8"),
				Memory: pointer.String("32"),
				Accelerator: map[string]string{
					v1.AcceleratorTypeKey:    string(v1.AcceleratorTypeAMDGPU),
					v1.AcceleratorProductKey: "AMD_Instinct_MI100",
				},
			},
			expectedResource: nil,
			wantErr:          false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			converter := NewGPUConverter()
			k8sResource, err := converter.ConvertToKubernetes(accelerator.ConvertInput{Spec: tt.resourceInfo})
			if (err != nil) != tt.wantErr {
				t.Errorf("ConvertToKubernetes() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			equal, _, err := util.JsonEqual(k8sResource, tt.expectedResource)
			if err != nil {
				t.Errorf("JsonEqual() error = %v", err)
				return
			}
			if !equal {
				t.Errorf("ConvertToKubernetes() = %v, expected %v", k8sResource, tt.expectedResource)
			}
		})
	}
}

func TestNVIDIAGPU_ConvertToKubernetesWithHAMiMemoryMiB(t *testing.T) {
	converter := NewGPUConverter()
	resourceInfo := &v1.ResourceSpec{
		GPU: pointer.String("1"),
		Accelerator: map[string]string{
			v1.AcceleratorTypeKey:                      string(v1.AcceleratorTypeNVIDIAGPU),
			v1.AcceleratorProductKey:                   "Tesla-T4",
			v1.AcceleratorVirtualizationMemoryMiBKey:   "10240",
			v1.AcceleratorVirtualizationCorePercentKey: "30",
		},
	}

	k8sResource, err := converter.ConvertToKubernetes(accelerator.ConvertInput{Spec: resourceInfo})
	if err != nil {
		t.Fatalf("ConvertToKubernetes() error = %v", err)
	}

	expectedResource := &v1.KubernetesResourceSpec{
		Requests: map[string]string{
			NvidiaGPUKubernetesResource.String(): "1",
			NvidiaGPUMemoryResource.String():     "10240",
			NvidiaGPUCoreResource.String():       "30",
		},
		Limits: map[string]string{
			NvidiaGPUKubernetesResource.String(): "1",
			NvidiaGPUMemoryResource.String():     "10240",
			NvidiaGPUCoreResource.String():       "30",
		},
		NodeSelector: map[string]string{
			NvidiaGPUKubernetesNodeSelectorKey: "Tesla-T4",
		},
		Annotations: map[string]string{},
	}

	equal, diff, err := util.JsonEqual(k8sResource, expectedResource)
	if err != nil {
		t.Fatalf("JsonEqual() error = %v", err)
	}
	if !equal {
		t.Fatalf("ConvertToKubernetes() differs from expected:\n%s", diff)
	}
}

func TestNVIDIAGPU_ConvertToKubernetesWithHAMiMemoryPercent(t *testing.T) {
	converter := NewGPUConverter()
	resourceInfo := &v1.ResourceSpec{
		GPU: pointer.String("1"),
		Accelerator: map[string]string{
			v1.AcceleratorTypeKey:                        string(v1.AcceleratorTypeNVIDIAGPU),
			v1.AcceleratorProductKey:                     "Tesla-T4",
			v1.AcceleratorVirtualizationMemoryPercentKey: "50",
			v1.AcceleratorVirtualizationCorePercentKey:   "30",
		},
	}

	k8sResource, err := converter.ConvertToKubernetes(accelerator.ConvertInput{Spec: resourceInfo})
	if err != nil {
		t.Fatalf("ConvertToKubernetes() error = %v", err)
	}

	expectedResource := &v1.KubernetesResourceSpec{
		Requests: map[string]string{
			NvidiaGPUKubernetesResource.String():       "1",
			NvidiaGPUMemoryPercentageResource.String(): "50",
			NvidiaGPUCoreResource.String():             "30",
		},
		Limits: map[string]string{
			NvidiaGPUKubernetesResource.String():       "1",
			NvidiaGPUMemoryPercentageResource.String(): "50",
			NvidiaGPUCoreResource.String():             "30",
		},
		NodeSelector: map[string]string{
			NvidiaGPUKubernetesNodeSelectorKey: "Tesla-T4",
		},
		Annotations: map[string]string{},
	}

	equal, diff, err := util.JsonEqual(k8sResource, expectedResource)
	if err != nil {
		t.Fatalf("JsonEqual() error = %v", err)
	}
	if !equal {
		t.Fatalf("ConvertToKubernetes() differs from expected:\n%s", diff)
	}
}

func TestNVIDIAGPU_ConvertToKubernetesRejectsInvalidHAMiVirtualization(t *testing.T) {
	converter := NewGPUConverter()
	resourceInfo := &v1.ResourceSpec{
		GPU: pointer.String("1"),
		Accelerator: map[string]string{
			v1.AcceleratorTypeKey:                        string(v1.AcceleratorTypeNVIDIAGPU),
			v1.AcceleratorVirtualizationMemoryMiBKey:     "10240",
			v1.AcceleratorVirtualizationMemoryPercentKey: "50",
		},
	}

	_, err := converter.ConvertToKubernetes(accelerator.ConvertInput{Spec: resourceInfo})
	if err == nil {
		t.Fatal("expected mutual-exclusive memory validation error")
	}
}

func TestNVIDIAGPU_ConvertToKubernetesCUDADisableControl(t *testing.T) {
	fullCard := &v1.ResourceSpec{
		GPU: pointer.String("1"),
		Accelerator: map[string]string{
			v1.AcceleratorTypeKey:    string(v1.AcceleratorTypeNVIDIAGPU),
			v1.AcceleratorProductKey: "Tesla-T4",
		},
	}

	virtualized := &v1.ResourceSpec{
		GPU: pointer.String("1"),
		Accelerator: map[string]string{
			v1.AcceleratorTypeKey:                    string(v1.AcceleratorTypeNVIDIAGPU),
			v1.AcceleratorProductKey:                 "Tesla-T4",
			v1.AcceleratorVirtualizationMemoryMiBKey: "10240",
		},
	}

	virtualizedCluster := &v1.Cluster{
		Spec: &v1.ClusterSpec{
			AcceleratorVirtualization: &v1.AcceleratorVirtualizationSpec{Enabled: true},
		},
	}

	plainCluster := &v1.Cluster{
		Spec: &v1.ClusterSpec{},
	}

	tests := []struct {
		name             string
		input            accelerator.ConvertInput
		expectedEnvValue string
		wantErr          bool
	}{
		{
			name: "full-card GPU on virtualized cluster sets CUDA_DISABLE_CONTROL=true",
			input: accelerator.ConvertInput{
				Cluster: virtualizedCluster,
				Spec:    fullCard,
			},
			expectedEnvValue: "true",
		},
		{
			name: "full-card GPU on plain cluster leaves CUDA_DISABLE_CONTROL unset",
			input: accelerator.ConvertInput{
				Cluster: plainCluster,
				Spec:    fullCard,
			},
		},
		{
			name: "virtualized endpoint on virtualized cluster leaves CUDA_DISABLE_CONTROL unset",
			input: accelerator.ConvertInput{
				Cluster: virtualizedCluster,
				Spec:    virtualized,
			},
		},
		{
			name: "full-card GPU with nil cluster leaves CUDA_DISABLE_CONTROL unset",
			input: accelerator.ConvertInput{
				Cluster: nil,
				Spec:    fullCard,
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			converter := NewGPUConverter()
			k8sResource, err := converter.ConvertToKubernetes(tt.input)
			if (err != nil) != tt.wantErr {
				t.Fatalf("ConvertToKubernetes() error = %v, wantErr %v", err, tt.wantErr)
			}
			if err != nil {
				return
			}

			got, found := k8sResource.Env["CUDA_DISABLE_CONTROL"]
			if tt.expectedEnvValue == "" {
				if found {
					t.Errorf("ConvertToKubernetes() unexpectedly set CUDA_DISABLE_CONTROL=%q", got)
				}

				return
			}

			if !found {
				t.Errorf("ConvertToKubernetes() did not set CUDA_DISABLE_CONTROL, want %q", tt.expectedEnvValue)
			} else if got != tt.expectedEnvValue {
				t.Errorf("ConvertToKubernetes() CUDA_DISABLE_CONTROL = %q, want %q", got, tt.expectedEnvValue)
			}
		})
	}
}

func TestNVIDIAGPU_ConvertToRay(t *testing.T) {
	tests := []struct {
		name             string
		resourceInfo     *v1.ResourceSpec
		expectedResource *v1.RayResourceSpec
		wantErr          bool
	}{
		{
			name: "Convert NVIDIA GPU resource spec to Ray",
			resourceInfo: &v1.ResourceSpec{
				GPU:    pointer.String("2"),
				CPU:    pointer.String("8"),
				Memory: pointer.String("32"),
				Accelerator: map[string]string{
					v1.AcceleratorTypeKey:    string(v1.AcceleratorTypeNVIDIAGPU),
					v1.AcceleratorProductKey: "NVIDIA-L20",
				},
			},
			expectedResource: &v1.RayResourceSpec{
				NumGPUs: 2,
				Resources: map[string]float64{
					"NVIDIA-L20": 2,
				},
			},
			wantErr: false,
		},
		{
			name: "Convert NVIDIA GPU resource spec with zero GPU to Ray",
			resourceInfo: &v1.ResourceSpec{
				GPU:    pointer.String("0"),
				CPU:    pointer.String("8"),
				Memory: pointer.String("32"),
				Accelerator: map[string]string{
					v1.AcceleratorTypeKey:    string(v1.AcceleratorTypeNVIDIAGPU),
					v1.AcceleratorProductKey: "NVIDIA-L20",
				},
			},
			expectedResource: nil,
			wantErr:          false,
		},
		{
			name: "Convert NVIDIA GPU resource spec with nil GPU to Ray",
			resourceInfo: &v1.ResourceSpec{
				CPU:    pointer.String("16"),
				Memory: pointer.String("64"),
				Accelerator: map[string]string{
					v1.AcceleratorTypeKey:    string(v1.AcceleratorTypeNVIDIAGPU),
					v1.AcceleratorProductKey: "NVIDIA_A100",
				},
			},
			expectedResource: nil,
			wantErr:          false,
		},
		{
			name: "Convert NVIDIA GPU resource spec with none product to Ray",
			resourceInfo: &v1.ResourceSpec{
				GPU:    pointer.String("3"),
				CPU:    pointer.String("16"),
				Memory: pointer.String("64"),
				Accelerator: map[string]string{
					v1.AcceleratorTypeKey: string(v1.AcceleratorTypeNVIDIAGPU),
				},
			},
			expectedResource: &v1.RayResourceSpec{
				NumGPUs:   3,
				Resources: map[string]float64{
					// No custom resource for product
				},
			},
			wantErr: false,
		},
		{
			name:             "Convert nil resource spec",
			resourceInfo:     nil,
			expectedResource: nil,
			wantErr:          true,
		},
		{
			name: "Convert NVIDIA GPU resource spec with wrong accelerator type",
			resourceInfo: &v1.ResourceSpec{
				GPU:    pointer.String("2"),
				CPU:    pointer.String("8"),
				Memory: pointer.String("32"),
				Accelerator: map[string]string{
					v1.AcceleratorTypeKey:    string(v1.AcceleratorTypeAMDGPU),
					v1.AcceleratorProductKey: "AMD_Instinct_MI100",
				},
			},
			expectedResource: nil,
			wantErr:          false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			converter := NewGPUConverter()
			rayResource, err := converter.ConvertToRay(accelerator.ConvertInput{Spec: tt.resourceInfo})
			if (err != nil) != tt.wantErr {
				t.Errorf("ConvertToRay() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			equal, _, err := util.JsonEqual(rayResource, tt.expectedResource)
			if err != nil {
				t.Errorf("JsonEqual() error = %v", err)
				return
			}
			if !equal {
				t.Errorf("ConvertToRay() = %v, expected %v", rayResource, tt.expectedResource)
			}
		})
	}
}
