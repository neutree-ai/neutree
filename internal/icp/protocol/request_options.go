package protocol

import (
	"encoding/json"
	"slices"
)

// Cross-wire conversion can drop sampling hints, but must reject an output or
// execution contract the target request cannot express.
func validateCrossOptions(wire ID, fields map[string]json.RawMessage) error {
	for key, raw := range fields {
		if isNull(raw) {
			continue
		}

		if err := checkCrossOption(wire, key, raw); err != nil {
			return err
		}
	}

	return nil
}

func checkCrossOption(wire ID, key string, raw json.RawMessage) error {
	switch key {
	case "response_format":
		if wire == OpenAIChat {
			return plainTextFormat(key, raw)
		}
	case blockText:
		if wire == OpenAIResponses {
			options, err := optionObject(raw, key, "format", "verbosity")
			if err != nil {
				return err
			}

			if err := plainTextFormat("text.format", options["format"]); err != nil {
				return err
			}

			_, err = enumOption(options["verbosity"], "text.verbosity", "medium")

			return err
		}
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
	case "include", "modalities":
		return checkListOption(key, raw)
	case "context_management", "container", "mcp_servers":
		return requireEmptyOption(key, raw)
	case "n", "top_logprobs":
		return checkIntOption(key, raw)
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

func checkListOption(key string, raw json.RawMessage) error {
	var names []string
	if err := json.Unmarshal(raw, &names); err != nil {
		return err
	}

	if key == "modalities" {
		if !slices.Equal(names, []string{blockText}) {
			return &UnsupportedError{key}
		}

		return nil
	}

	for _, name := range names {
		if name != "reasoning.encrypted_content" {
			return &UnsupportedError{key}
		}
	}

	return nil
}

func checkIntOption(key string, raw json.RawMessage) error {
	var n int
	if err := json.Unmarshal(raw, &n); err != nil {
		return err
	}

	if (key == "n" && n != 1) || (key == "top_logprobs" && n != 0) {
		return &UnsupportedError{key}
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

	for k, v := range obj {
		if !isNull(v) && !slices.Contains(allowed, k) {
			return nil, &UnsupportedError{path + "." + k}
		}
	}

	return obj, nil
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

func plainTextFormat(path string, raw json.RawMessage) error {
	if isNull(raw) {
		return nil
	}

	var spec map[string]string
	if err := json.Unmarshal(raw, &spec); err != nil || len(spec) != 1 || spec["type"] != blockText {
		return &UnsupportedError{path}
	}

	return nil
}
