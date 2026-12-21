package protocol

import (
	"encoding/json"
	"slices"
)

// Cross-wire conversion can drop sampling hints, but must reject an output or
// execution contract the target request cannot express.
func validateCrossOptions(fields map[string]json.RawMessage) error {
	for key, raw := range fields {
		if isNull(raw) {
			continue
		}

		if err := checkCrossOption(key, raw); err != nil {
			return err
		}
	}

	return nil
}

func checkCrossOption(key string, raw json.RawMessage) error {
	switch key {
	case "audio", "functions", itemCall, "web_search_options", "prediction", "prompt", "max_tool_calls":
		return &UnsupportedError{key}
	case "truncation":
		_, err := enumOption(raw, key, disabled)
		return err
	case "service_tier":
		_, err := enumOption(raw, key, optionAuto, "default")
		return err
	case "verbosity":
		_, err := enumOption(raw, key, "medium")
		return err
	case "include":
		return checkIncludeOption(raw)
	case "modalities":
		return checkModalitiesOption(raw)
	case "context_management", "container", "mcp_servers":
		return requireEmptyOption(key, raw)
	case "n":
		return checkNOption(raw)
	case "top_logprobs":
		return checkTopLogprobsOption(raw)
	case "logprobs":
		var b bool
		if err := json.Unmarshal(raw, &b); err != nil {
			return err
		}

		if b {
			return &UnsupportedError{key}
		}
	case "logit_bias":
		return checkZeroMap(key, raw)
	}

	return nil
}

func checkModalitiesOption(raw json.RawMessage) error {
	var names []string
	if err := json.Unmarshal(raw, &names); err != nil {
		return err
	}

	if !slices.Equal(names, []string{blockText}) {
		return &UnsupportedError{"modalities"}
	}

	return nil
}

func checkIncludeOption(raw json.RawMessage) error {
	var names []string
	if err := json.Unmarshal(raw, &names); err != nil {
		return err
	}

	for _, name := range names {
		if name != "reasoning.encrypted_content" {
			return &UnsupportedError{"include"}
		}
	}

	return nil
}

func checkNOption(raw json.RawMessage) error {
	var n int
	if err := json.Unmarshal(raw, &n); err != nil {
		return err
	}

	if n != 1 {
		return &UnsupportedError{"n"}
	}

	return nil
}

func checkTopLogprobsOption(raw json.RawMessage) error {
	var n int
	if err := json.Unmarshal(raw, &n); err != nil {
		return err
	}

	if n != 0 {
		return &UnsupportedError{"top_logprobs"}
	}

	return nil
}

func checkZeroMap(key string, raw json.RawMessage) error {
	var bias map[string]float64
	if err := json.Unmarshal(raw, &bias); err != nil {
		return err
	}

	for _, v := range bias {
		if v != 0 {
			return &UnsupportedError{key}
		}
	}

	return nil
}

func requireEmptyOption(key string, raw json.RawMessage) error {
	var value any
	if err := json.Unmarshal(raw, &value); err != nil {
		return err
	}

	switch v := value.(type) {
	case []any:
		if len(v) == 0 {
			return nil
		}
	case map[string]any:
		if len(v) == 0 {
			return nil
		}
	case string:
		if v == "" {
			return nil
		}
	}

	return &UnsupportedError{key}
}

func optionObject(raw json.RawMessage, path string, allowed ...string) (map[string]json.RawMessage, error) {
	if isNull(raw) {
		return nil, nil
	}

	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil {
		return nil, err
	}

	return obj, checkOptionKeys(obj, path, allowed...)
}

func checkOptionKeys(obj map[string]json.RawMessage, path string, allowed ...string) error {
	for k, v := range obj {
		if !isNull(v) && !slices.Contains(allowed, k) {
			return &UnsupportedError{path + "." + k}
		}
	}

	return nil
}

func enumOption(raw json.RawMessage, path string, allowed ...string) (string, error) {
	if isNull(raw) {
		return "", nil
	}

	var value string
	if err := json.Unmarshal(raw, &value); err != nil {
		return "", err
	}

	if !slices.Contains(allowed, value) {
		return "", &UnsupportedError{path}
	}

	return value, nil
}
