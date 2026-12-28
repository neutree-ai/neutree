package engine

import (
	_ "embed"
	"encoding/json"
	"fmt"
)

//go:embed vllm/v0.24.0/schema.json
var vllmV0_24_0EngineSchema []byte

//go:embed vllm/v0.32.0/schema.json
var vllmV0_32_0EngineSchema []byte

//go:embed vllm/v0.36.0/schema.json
var vllmV0_36_0EngineSchema []byte

//go:embed llama-cpp/v0.3.7/schema.json
var llamaCppV0_3_7EngineSchema []byte

//go:embed strata/v0.2.44/schema.json
var strataV0_2_44EngineSchema []byte

//go:embed sglang/v0.5.10/schema.json
var sglangV0_5_10EngineSchema []byte

// GetVLLMV0_24_0EngineSchema returns the parsed JSON schema for vLLM V0.24.0 engine
func GetVLLMV0_24_0EngineSchema() (map[string]interface{}, error) {
	var schema map[string]interface{}
	if err := json.Unmarshal(vllmV0_24_0EngineSchema, &schema); err != nil {
		return nil, fmt.Errorf("failed to parse vLLM V0.24.0 engine schema: %w", err)
	}

	return schema, nil
}

// GetVLLMV0_32_0EngineSchema returns the parsed JSON schema for vLLM V0.32.0 engine
func GetVLLMV0_32_0EngineSchema() (map[string]interface{}, error) {
	var schema map[string]interface{}
	if err := json.Unmarshal(vllmV0_32_0EngineSchema, &schema); err != nil {
		return nil, fmt.Errorf("failed to parse vLLM V0.32.0 engine schema: %w", err)
	}

	return schema, nil
}

// GetVLLMV0_36_0EngineSchema returns the parsed JSON schema for vLLM V0.36.0 engine
func GetVLLMV0_36_0EngineSchema() (map[string]interface{}, error) {
	var schema map[string]interface{}
	if err := json.Unmarshal(vllmV0_36_0EngineSchema, &schema); err != nil {
		return nil, fmt.Errorf("failed to parse vLLM V0.36.0 engine schema: %w", err)
	}

	return schema, nil
}

// GetLlamaCppDefaultEngineSchema returns the parsed JSON schema for Llama.cpp V0.3.7 engine
func GetLlamaCppDefaultEngineSchema() (map[string]interface{}, error) {
	var schema map[string]interface{}
	if err := json.Unmarshal(llamaCppV0_3_7EngineSchema, &schema); err != nil {
		return nil, fmt.Errorf("failed to parse Llama.cpp v0.3.7 engine schema: %w", err)
	}

	return schema, nil
}

// GetSGLangV0_5_10EngineSchema returns the parsed JSON schema for SGLang V0.5.10 engine
func GetSGLangV0_5_10EngineSchema() (map[string]interface{}, error) {
	var schema map[string]interface{}
	if err := json.Unmarshal(sglangV0_5_10EngineSchema, &schema); err != nil {
		return nil, fmt.Errorf("failed to parse SGLang v0.5.10 engine schema: %w", err)
	}

	return schema, nil
}

// GetStrataV0_2_44EngineSchema returns the parsed JSON schema for Strata V0.2.44 engine
func GetStrataV0_2_44EngineSchema() (map[string]interface{}, error) {
	var schema map[string]interface{}
	if err := json.Unmarshal(strataV0_2_44EngineSchema, &schema); err != nil {
		return nil, fmt.Errorf("failed to parse Strata V0.2.44 engine schema: %w", err)
	}

	return schema, nil
}

// EngineSchemas contains all available engine schemas
var EngineSchemas = map[string]func() (map[string]interface{}, error){
	"llama-cpp-v0.3.7-p2": GetLlamaCppDefaultEngineSchema,
	"vllm-v0.24.0-p3":     GetVLLMV0_24_0EngineSchema,
	"vllm-v0.32.0-p1":     GetVLLMV0_32_0EngineSchema,
	"strata-v0.2.44":      GetStrataV0_2_44EngineSchema,
	"vllm-v0.36.0":        GetVLLMV0_36_0EngineSchema,
	"sglang-v0.5.10-p4":   GetSGLangV0_5_10EngineSchema,
}

// GetEngineSchema returns the schema for a specific engine
func GetEngineSchema(engineName string) (map[string]interface{}, error) {
	schemaFunc, exists := EngineSchemas[engineName]
	if !exists {
		return nil, fmt.Errorf("engine schema not found: %s", engineName)
	}

	return schemaFunc()
}
