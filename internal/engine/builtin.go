package engine

import (
	v1 "github.com/neutree-ai/neutree/api/v1"
)

// GetBuiltinEngines returns all built-in engine definitions with images for all supported accelerator types.
func GetBuiltinEngines() ([]*v1.Engine, error) {
	llamaCppDefaultEngineSchema, err := GetLlamaCppDefaultEngineSchema()
	if err != nil {
		return nil, err
	}

	vllmV0_24_0EngineSchema, err := GetVLLMV0_24_0EngineSchema()
	if err != nil {
		return nil, err
	}

	vllmV0_32_0EngineSchema, err := GetVLLMV0_32_0EngineSchema()
	if err != nil {
		return nil, err
	}

	sglangV0_5_10EngineSchema, err := GetSGLangV0_5_10EngineSchema()
	if err != nil {
		return nil, err
	}

	// Every built-in engine serves Prometheus metrics on the port its Kubernetes
	// deploy template exposes, and can back the console Playground. Declaring it
	// explicitly -- rather than relying on the undeclared-means-legacy fallback --
	// keeps the built-ins working if the protocol ever flips to opt-in, and makes
	// them the reference example for externally registered engines.
	allProtocols := []string{v1.ProtocolOpenAIChat, v1.ProtocolOpenAIResponses, v1.ProtocolAnthropicMessages}
	builtinCapabilities := func(k8sProtocols []string, modes ...string) *v1.EngineCapabilities {
		return &v1.EngineCapabilities{
			SupportedProtocols: map[string][]string{v1.KubernetesClusterType: k8sProtocols, v1.SSHClusterType: {v1.ProtocolOpenAIChat}},
			MetricsExport: &v1.MetricsExportCapability{
				Enabled: true,
				Port:    v1.DefaultMetricsExportPort,
				Path:    v1.DefaultMetricsExportPath,
			},
			Playground: &v1.PlaygroundCapability{
				Enabled: true,
				Modes:   modes,
			},
		}
	}

	engines := []*v1.Engine{
		{
			APIVersion: "v1",
			Kind:       "Engine",
			Metadata: &v1.Metadata{
				Name: v1.EngineNameLlamaCpp,
			},
			Spec: &v1.EngineSpec{
				Versions: []*v1.EngineVersion{
					{
						Version:      "v0.3.7-p2",
						ValuesSchema: llamaCppDefaultEngineSchema,
						Images: map[string]*v1.EngineImage{
							"cpu": {
								ImageName: "neutree/engine-llama-cpp",
								Tag:       "v0.3.7-p2-ray2.53.0",
							},
							v1.SSHImageKeyPrefix + "cpu": {
								ImageName: "neutree/engine-llama-cpp",
								Tag:       "v0.3.7-p2-ray2.53.0",
							},
						},
						DeployTemplate: map[string]map[string]string{
							"kubernetes": {
								"default": GetLlamaCppDefaultDeployTemplate(),
							},
						},
						Capabilities: builtinCapabilities([]string{v1.ProtocolOpenAIChat}, v1.PlaygroundModeChat, v1.PlaygroundModeEmbedding),
					},
				},
				SupportedTasks: []string{v1.TextGenerationModelTask, v1.TextEmbeddingModelTask},
			},
		},
		{
			APIVersion: "v1",
			Kind:       "Engine",
			Metadata: &v1.Metadata{
				Name: v1.EngineNameVLLM,
			},
			Spec: &v1.EngineSpec{
				Versions: []*v1.EngineVersion{
					{
						Version:      "v0.24.0-p2",
						ValuesSchema: vllmV0_24_0EngineSchema,
						Images: map[string]*v1.EngineImage{
							"nvidia_gpu": {
								ImageName: "neutree/engine-vllm",
								Tag:       "v0.24.0-p2-ray2.53.0",
							},
						},
						DeployTemplate: map[string]map[string]string{
							"kubernetes": {
								"default": GetVLLMV0_24_0DeployTemplate(),
							},
						},
						Capabilities: builtinCapabilities(allProtocols, v1.PlaygroundModeChat, v1.PlaygroundModeEmbedding, v1.PlaygroundModeRerank),
					},
					{
						Version:      "v0.32.0",
						ValuesSchema: vllmV0_32_0EngineSchema,
						Images: map[string]*v1.EngineImage{
							"nvidia_gpu": {
								ImageName: "neutree/engine-vllm",
								Tag:       "v0.32.0-ray2.53.0",
							},
						},
						DeployTemplate: map[string]map[string]string{
							"kubernetes": {
								"default": GetVLLMV0_32_0DeployTemplate(),
							},
						},
						Capabilities: builtinCapabilities(allProtocols, v1.PlaygroundModeChat, v1.PlaygroundModeEmbedding, v1.PlaygroundModeRerank),
					},
				},
				SupportedTasks: []string{v1.TextGenerationModelTask, v1.TextEmbeddingModelTask, v1.TextRerankModelTask},
			},
		},
		{
			APIVersion: "v1",
			Kind:       "Engine",
			Metadata: &v1.Metadata{
				Name: v1.EngineNameSGLang,
			},
			Spec: &v1.EngineSpec{
				Versions: []*v1.EngineVersion{
					{
						Version:      "v0.5.10-p2",
						ValuesSchema: sglangV0_5_10EngineSchema,
						Images: map[string]*v1.EngineImage{
							"nvidia_gpu": {
								ImageName: "neutree/engine-sglang",
								Tag:       "v0.5.10-p2-ray2.53.0",
							},
						},
						DeployTemplate: map[string]map[string]string{
							"kubernetes": {
								"default": GetSGLangV0_5_10DeployTemplate(),
							},
						},
						// No rerank mode: SGLang's /v1/rerank does not match the
						// shape Neutree clients expect, same reason it is left out
						// of SupportedTasks below.
						Capabilities: builtinCapabilities(allProtocols, v1.PlaygroundModeChat, v1.PlaygroundModeEmbedding),
					},
				},
				// SGLang's /v1/rerank does not match the Cohere/Jina shape
				// Neutree clients expect (bare list with `score`, top_n<=0
				// rejected). Steer users to vLLM for rerank workloads.
				SupportedTasks: []string{v1.TextGenerationModelTask, v1.TextEmbeddingModelTask},
			},
		},
	}

	return engines, nil
}
