package orchestrator

import (
	"fmt"
	"testing"

	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/stretchr/testify/mock"

	"github.com/neutree-ai/neutree/internal/model_registry"
	modelregistrymocks "github.com/neutree-ai/neutree/internal/model_registry/mocks"
	storagemocks "github.com/neutree-ai/neutree/pkg/storage/mocks"
)

func TestParseVLLMHumanReadableInt(t *testing.T) {
	tests := []struct {
		name  string
		value interface{}
		want  int64
	}{
		{name: "plain integer string", value: "8589934592", want: 8589934592},
		{name: "binary gigabytes", value: "8G", want: 8 * (1 << 30)},
		{name: "decimal gigabytes", value: "8g", want: 8_000_000_000},
		{name: "fractional decimal gigabytes", value: "1.5g", want: 1_500_000_000},
		{name: "native JSON number", value: float64(8589934592), want: 8589934592},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseVLLMHumanReadableInt(tt.value)
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestParseVLLMHumanReadableIntRejectsInvalidValues(t *testing.T) {
	for _, value := range []interface{}{"8GB", "1.5G", "abc", -1, 1.5, float64(uint64(1) << 63), "9223372.036854776t"} {
		t.Run(fmt.Sprint(value), func(t *testing.T) {
			_, err := parseVLLMHumanReadableInt(value)
			require.Error(t, err)
		})
	}
}

func TestSetEngineObservabilityArgs(t *testing.T) {
	t.Run("existing vllm preserves metrics and sampling argument spelling and types", func(t *testing.T) {
		version := &v1.EngineVersion{
			Version: "v0.32.0",
			ValuesSchema: map[string]interface{}{"properties": map[string]interface{}{
				"kv_cache_metrics":        map[string]interface{}{"default": false},
				"kv_cache_metrics_sample": map[string]interface{}{"default": 0.01},
			}},
		}
		args := map[string]interface{}{"kv-cache-metrics": "false", "kv-cache-metrics-sample": 0.25}
		require.NoError(t, setEngineObservabilityArgs(args, v1.EngineNameVLLM, v1.SSHClusterType, version))
		assert.Equal(t, map[string]interface{}{"kv-cache-metrics": "false", "kv-cache-metrics-sample": 0.25}, args)
	})

	t.Run("existing sglang keeps the metrics fallback and explicit opt-out", func(t *testing.T) {
		version := &v1.EngineVersion{
			Version: "v0.5.10-p2",
			ValuesSchema: map[string]interface{}{"properties": map[string]interface{}{
				"enable_metrics": map[string]interface{}{"default": false},
			}},
		}
		args := map[string]interface{}{}
		require.NoError(t, setEngineObservabilityArgs(args, v1.EngineNameSGLang, v1.KubernetesClusterType, version))
		assert.Equal(t, map[string]interface{}{"enable_metrics": true}, args)

		args = map[string]interface{}{"enable-metrics": "false"}
		require.NoError(t, setEngineObservabilityArgs(args, v1.EngineNameSGLang, v1.SSHClusterType, version))
		assert.Equal(t, map[string]interface{}{"enable-metrics": "false"}, args)
	})

	t.Run("imported sglang enables metrics alongside its own defaults", func(t *testing.T) {
		version := &v1.EngineVersion{
			Version: "v0.5.10-custom",
			ValuesSchema: map[string]interface{}{"properties": map[string]interface{}{
				"enable_metrics":      map[string]interface{}{"default": false},
				"enable_cache_report": map[string]interface{}{"default": true},
			}},
		}
		args := map[string]interface{}{}
		require.NoError(t, setEngineObservabilityArgs(args, v1.EngineNameSGLang, v1.SSHClusterType, version))
		assert.Equal(t, map[string]interface{}{"enable_metrics": true, "enable_cache_report": true}, args)
	})

	t.Run("imported version uses its own defaults", func(t *testing.T) {
		engine := builtinEngineForTest(t, v1.EngineNameVLLM)
		engine.Spec.Versions = append(engine.Spec.Versions, &v1.EngineVersion{
			Version: "v0.32.0-custom",
			ValuesSchema: map[string]interface{}{"properties": map[string]interface{}{
				"enable_prompt_tokens_details": map[string]interface{}{"default": true},
				"kv_cache_metrics":             map[string]interface{}{"default": false},
				"kv_cache_metrics_sample":      map[string]interface{}{"default": 0.01},
			}},
		})
		args := map[string]interface{}{}
		version := findEngineVersion(engine, "v0.32.0-custom")
		require.NoError(t, setEngineObservabilityArgs(args, v1.EngineNameVLLM, v1.KubernetesClusterType, version))
		assert.Equal(t, map[string]interface{}{"enable_prompt_tokens_details": true}, args)
	})

	t.Run("equal aliases and explicit zero are preserved", func(t *testing.T) {
		version := findEngineVersion(builtinEngineForTest(t, v1.EngineNameVLLM), "v0.32.0-p1")
		args := map[string]interface{}{
			"kv-cache-metrics":        "false",
			"kv_cache_metrics":        false,
			"kv_cache_metrics_sample": 0.0,
		}
		require.NoError(t, setEngineObservabilityArgs(args, v1.EngineNameVLLM, v1.SSHClusterType, version))
		assert.NotContains(t, args, "kv-cache-metrics")
		assert.Equal(t, false, args["kv_cache_metrics"])
		assert.Equal(t, 0.0, args["kv_cache_metrics_sample"])
	})

	t.Run("conflicting aliases fail", func(t *testing.T) {
		args := map[string]interface{}{"enable_metrics": false, "enable-metrics": true}
		version := findEngineVersion(builtinEngineForTest(t, v1.EngineNameSGLang), "v0.5.10-p3")
		err := setEngineObservabilityArgs(args, v1.EngineNameSGLang, v1.KubernetesClusterType, version)
		require.ErrorContains(t, err, "enable_metrics and enable-metrics")
	})
}

func TestNormalizeVLLMEngineArgs_HyphenatedKey(t *testing.T) {
	args := map[string]interface{}{"kv-cache-memory-bytes": "8G"}
	require.NoError(t, normalizeVLLMEngineArgs(args))
	assert.Equal(t, map[string]interface{}{"kv_cache_memory_bytes": int64(8 * (1 << 30))}, args)

	err := normalizeVLLMEngineArgs(map[string]interface{}{
		"kv_cache_memory_bytes": "8G",
		"kv-cache-memory-bytes": "4G",
	})
	require.Error(t, err)
}

func TestGetDeployedModelRealVersion_BentoML(t *testing.T) {
	tests := []struct {
		name         string
		setupMocks   func(modelregistry *modelregistrymocks.MockModelRegistry)
		inputVersion string
		expected     string
		wantErr      bool
	}{
		{
			name: "bentoml registry model found with real version",
			setupMocks: func(modelregistry *modelregistrymocks.MockModelRegistry) {
				modelregistry.On("GetModelVersion", "test", "latest").Return(&v1.ModelVersion{
					Name: "v1.0.0",
				}, nil)
			},
			inputVersion: "latest",
			expected:     "v1.0.0",
		},
		{
			name: "bentoml registry model found with real version with empty version",
			setupMocks: func(modelregistry *modelregistrymocks.MockModelRegistry) {
				modelregistry.On("GetModelVersion", "test", "").Return(&v1.ModelVersion{
					Name: "v1.0.0",
				}, nil)
			},
			inputVersion: "",
			expected:     "v1.0.0",
		},
		{
			name: "bentoml registry model not found error",
			setupMocks: func(modelregistry *modelregistrymocks.MockModelRegistry) {
				modelregistry.On("GetModelVersion", "test", "latest").Return(nil, assert.AnError)
			},
			inputVersion: "latest",
			wantErr:      true,
		},
		{
			name: "bentoml registry model found with specific version",
			setupMocks: func(modelregistry *modelregistrymocks.MockModelRegistry) {
				// No calls expected since specific version is provided
			},
			inputVersion: "v2.0.0",
			expected:     "v2.0.0",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mockModelRegistry := &modelregistrymocks.MockModelRegistry{}
			tt.setupMocks(mockModelRegistry)
			model_registry.NewModelRegistry = func(registry *v1.ModelRegistry) (model_registry.ModelRegistry, error) {
				return mockModelRegistry, nil
			}

			result, err := getDeployedModelRealVersion(&v1.ModelRegistry{
				Spec: &v1.ModelRegistrySpec{
					Type: v1.BentoMLModelRegistryType,
				},
			}, "test", tt.inputVersion)
			if tt.wantErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
				assert.Equal(t, tt.expected, result)
			}

			mockModelRegistry.AssertExpectations(t)
		})
	}
}

func TestGetDeployedModelRealVersion_Huggingface(t *testing.T) {
	tests := []struct {
		name         string
		inputVersion string
		expected     string
		wantErr      bool
	}{
		{
			name:         "huggingface registry model with real version",
			inputVersion: "latest",
			expected:     "latest",
		},
		{
			name:         "huggingface registry model with empty version",
			inputVersion: "",
			expected:     "", // Empty version is passed to HuggingFace Hub to use default branch
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := getDeployedModelRealVersion(&v1.ModelRegistry{
				Spec: &v1.ModelRegistrySpec{
					Type: v1.HuggingFaceModelRegistryType,
				},
			}, "test", tt.inputVersion)
			if tt.wantErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
				assert.Equal(t, tt.expected, result)
			}
		})
	}
}

// ModelScope's "version" is a git revision, so there is nothing to look up —
// but unlike Hugging Face, "latest" cannot be passed through. The hub's default
// branch is "master", and it does not refuse a wrong revision: it answers HTTP
// 200 with an empty file list, which a downloader would otherwise be free to
// read as "this model has no files". Normalising to "" makes the downloader omit
// the Revision parameter entirely and let the hub resolve its own default.
func TestGetDeployedModelRealVersion_ModelScope(t *testing.T) {
	tests := []struct {
		name         string
		inputVersion string
		expected     string
	}{
		{
			name:         "latest is normalised away rather than sent as a branch name",
			inputVersion: "latest",
			expected:     "",
		},
		{
			name:         "empty version already means the repository default",
			inputVersion: "",
			expected:     "",
		},
		{
			name:         "an explicit revision is passed through untouched",
			inputVersion: "v1.0.0",
			expected:     "v1.0.0",
		},
		{
			name:         "master is passed through; it is not special-cased here",
			inputVersion: "master",
			expected:     "master",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := getDeployedModelRealVersion(&v1.ModelRegistry{
				Spec: &v1.ModelRegistrySpec{
					Type: v1.ModelScopeModelRegistryType,
				},
			}, "Qwen/Qwen3-8B", tt.inputVersion)

			assert.NoError(t, err)
			assert.Equal(t, tt.expected, result)
		})
	}
}

// The served model id is what a client puts in an OpenAI request. On a hub the
// "version" is a git revision, so appending it would publish the model under a
// name nobody would ask for, and under a different name than the identical model
// deployed from the other hub.
func TestEndpointModelServeName_HubRegistriesDoNotAppendTheRevision(t *testing.T) {
	endpoint := func(version string) *v1.Endpoint {
		return &v1.Endpoint{
			Spec: &v1.EndpointSpec{
				Engine: &v1.EndpointEngineSpec{Engine: v1.EngineNameVLLM},
				Model:  &v1.ModelSpec{Name: "Qwen/Qwen3-8B", Version: version},
			},
		}
	}
	registry := func(kind v1.ModelRegistryType) *v1.ModelRegistry {
		return &v1.ModelRegistry{Spec: &v1.ModelRegistrySpec{Type: kind}}
	}

	for _, kind := range []v1.ModelRegistryType{
		v1.HuggingFaceModelRegistryType,
		v1.ModelScopeModelRegistryType,
	} {
		t.Run(string(kind), func(t *testing.T) {
			assert.Equal(t, "Qwen/Qwen3-8B",
				endpointModelServeName(endpoint("master"), registry(kind)))
		})
	}

	// BentoML is the contrast: there the version names a distinct stored
	// artifact, so it belongs in the served name.
	assert.Equal(t, "Qwen/Qwen3-8B:v3",
		endpointModelServeName(endpoint("v3"), registry(v1.BentoMLModelRegistryType)))
}

func TestGetDeployedModelRealVersion_ModelRegistry(t *testing.T) {
	test := []struct {
		name          string
		modelRegistry *v1.ModelRegistry
		expectedErr   string
	}{
		{
			name: "unsupported model registry type",
			modelRegistry: &v1.ModelRegistry{
				Spec: &v1.ModelRegistrySpec{
					Type: "unsupported_type",
				},
			},
			expectedErr: "unsupported model registry type: unsupported_type",
		},
		{
			name:          "nil model registry",
			modelRegistry: nil,
			expectedErr:   "model registry cannot be nil",
		},
		{
			name: "nil model registry spec",
			modelRegistry: &v1.ModelRegistry{
				Spec: nil,
			},
			expectedErr: "model registry spec cannot be nil",
		},
	}

	for _, tt := range test {
		t.Run(tt.name, func(t *testing.T) {
			_, err := getDeployedModelRealVersion(tt.modelRegistry, "test", "latest")
			if err == nil {
				t.Fatalf("expected error but got nil")
			}
			assert.Contains(t, err.Error(), tt.expectedErr)
		})
	}
}

// A nil model registry is a normal state, not a lookup failure, so every
// registry-shaped helper in the deploy path has to tolerate it.
func TestModelRegistryOptionalInDeployPath(t *testing.T) {
	t.Run("resolve returns nil, not an error, when no registry is named", func(t *testing.T) {
		store := storagemocks.NewMockStorage(t)

		for _, endpoint := range []*v1.Endpoint{
			{Spec: &v1.EndpointSpec{Model: &v1.ModelSpec{Name: "packaged-ocr"}}},
			{Spec: &v1.EndpointSpec{Model: nil}},
			{Spec: nil},
		} {
			registry, err := resolveEndpointModelRegistry(store, endpoint)

			require.NoError(t, err)
			assert.Nil(t, registry)
		}

		// The store is never consulted for an endpoint that names no registry.
		store.AssertNotCalled(t, "ListModelRegistry", mock.Anything)
	})

	t.Run("registry type renders empty rather than crashing the template", func(t *testing.T) {
		assert.Equal(t, "", endpointModelRegistryType(nil))
		assert.Equal(t, "", endpointModelRegistryType(&v1.ModelRegistry{}))
		assert.Equal(t, string(v1.HuggingFaceModelRegistryType), endpointModelRegistryType(
			&v1.ModelRegistry{Spec: &v1.ModelRegistrySpec{Type: v1.HuggingFaceModelRegistryType}},
		))
	})

	t.Run("serve name falls back to the bare model name", func(t *testing.T) {
		// The version suffix exists to disambiguate versions held by a registry.
		// With no registry there is nothing to disambiguate against, so appending
		// it would invent a name the engine does not serve.
		endpoint := &v1.Endpoint{
			Spec: &v1.EndpointSpec{
				Model:  &v1.ModelSpec{Name: "packaged-ocr", Version: "v2"},
				Engine: &v1.EndpointEngineSpec{Engine: "flex"},
			},
		}

		assert.Equal(t, "packaged-ocr", endpointModelServeName(endpoint, nil))
		assert.Equal(t, "packaged-ocr", endpointModelServeName(endpoint, &v1.ModelRegistry{}))
	})
}

// getUsedEngine resolves the engine regardless of its phase: readiness is
// judged by validateDependencies, which can keep a deployed endpoint running
// while the engine is not ready.
func TestGetUsedEngineLeavesReadinessToValidation(t *testing.T) {
	s := &storagemocks.MockStorage{}
	s.On("ListEngine", mock.Anything).Return([]v1.Engine{{
		Metadata: &v1.Metadata{Name: "vllm", Workspace: "default"},
		Spec:     &v1.EngineSpec{Versions: []*v1.EngineVersion{{Version: "v0.24.0"}}},
		Status:   &v1.EngineStatus{Phase: v1.EnginePhasePending},
	}}, nil)

	engine, err := getUsedEngine(s, &v1.Endpoint{
		Metadata: &v1.Metadata{Name: "endpoint", Workspace: "default"},
		Spec:     &v1.EndpointSpec{Engine: &v1.EndpointEngineSpec{Engine: "vllm", Version: "v0.24.0"}},
	})

	require.NoError(t, err)
	assert.Equal(t, v1.EnginePhasePending, engine.Status.Phase)
}
