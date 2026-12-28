package engine

import (
	_ "embed"
	"encoding/base64"
	"fmt"
)

//go:embed vllm/v0.24.0/templates/kubernetes/default.yaml
var vllmV0_24_0DeployTemplate string

//go:embed vllm/v0.32.0/templates/kubernetes/default.yaml
var vllmV0_32_0DeployTemplate string

//go:embed vllm/v0.36.0/templates/kubernetes/default.yaml
var vllmV0_36_0DeployTemplate string

//go:embed llama-cpp/v0.3.7/templates/kubernetes/default.yaml
var llamaCppDefaultDeployTemplate string

//go:embed strata/v0.2.44/templates/kubernetes/default.yaml
var strataV0_2_44DeployTemplate string

//go:embed sglang/v0.5.10/templates/kubernetes/default.yaml
var sglangV0_5_10DeployTemplate string

// GetVLLMV0_24_0DeployTemplate returns the default deployment template for vLLM V0.24.0 engine
func GetVLLMV0_24_0DeployTemplate() string {
	return base64.StdEncoding.EncodeToString([]byte(vllmV0_24_0DeployTemplate))
}

// GetVLLMV0_32_0DeployTemplate returns the default deployment template for vLLM V0.32.0 engine
func GetVLLMV0_32_0DeployTemplate() string {
	return base64.StdEncoding.EncodeToString([]byte(vllmV0_32_0DeployTemplate))
}

// GetVLLMV0_36_0DeployTemplate returns the default deployment template for vLLM V0.36.0 engine
func GetVLLMV0_36_0DeployTemplate() string {
	return base64.StdEncoding.EncodeToString([]byte(vllmV0_36_0DeployTemplate))
}

// GetLlamaCppDefaultDeployTemplate returns the default deployment template for Llama.cpp V0.3.7 engine
func GetLlamaCppDefaultDeployTemplate() string {
	return base64.StdEncoding.EncodeToString([]byte(llamaCppDefaultDeployTemplate))
}

// GetSGLangV0_5_10DeployTemplate returns the default deployment template for SGLang V0.5.10 engine
func GetSGLangV0_5_10DeployTemplate() string {
	return base64.StdEncoding.EncodeToString([]byte(sglangV0_5_10DeployTemplate))
}

// GetStrataV0_2_44DeployTemplate returns the default deployment template for Strata V0.2.44 engine
func GetStrataV0_2_44DeployTemplate() string {
	return base64.StdEncoding.EncodeToString([]byte(strataV0_2_44DeployTemplate))
}

// DeployTemplates contains all available deployment templates
var DeployTemplates = map[string]func() string{
	"vllm-v0.24.0-p3":     GetVLLMV0_24_0DeployTemplate,
	"vllm-v0.32.0-p1":     GetVLLMV0_32_0DeployTemplate,
	"strata-v0.2.44":      GetStrataV0_2_44DeployTemplate,
	"vllm-v0.36.0":        GetVLLMV0_36_0DeployTemplate,
	"llama-cpp-v0.3.7-p2": GetLlamaCppDefaultDeployTemplate,
	"sglang-v0.5.10-p4":   GetSGLangV0_5_10DeployTemplate,
}

// GetDeployTemplate returns the deployment template for a specific engine
func GetDeployTemplate(engineName string) (string, error) {
	templateFunc, exists := DeployTemplates[engineName]
	if !exists {
		return "", fmt.Errorf("deploy template not found: %s", engineName)
	}

	return templateFunc(), nil
}
