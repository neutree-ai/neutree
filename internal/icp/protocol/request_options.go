package protocol

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
)

// checkCrossOptions records client fields the conversion leaves out. It rejects only fields
// that change the output the client expects.
func checkCrossOptions(wire ID, fields map[string]json.RawMessage, dropped *Dropped) error {
	for _, key := range slices.Sorted(maps.Keys(fields)) {
		raw := fields[key]
		if isNull(raw) {
			continue
		}

		if wire == AnthropicMessages {
			// The Messages API has no field of this kind.
			if !slices.Contains(convertedFields, key) {
				dropped.add(key)
			}

			continue
		}

		if err := checkCrossOption(key, raw, dropped); err != nil {
			return err
		}
	}

	return nil
}

var convertedFields = []string{
	"model", "stream", "stream_options", fieldMessages, fieldInput, "system", "instructions", "tools", "tool_choice", "parallel_tool_calls",
	"temperature", "top_p", maxTokens, completionMaxTokens, responsesMaxTokens, paramStop, stopSequences,
	effortKey, responseFormat, itemReason, blockText, blockThink, outputConfig,
}

// openAIFields have the same meaning in Chat and Responses.
var openAIFields = []string{"prompt_cache_key", "safety_identifier", "user", fieldMetadata}

const fieldMetadata = "metadata"

func acceptsField(wire ID, key string) bool {
	if !slices.Contains(openAIFields, key) {
		return true
	}

	// OpenAI rejects metadata on a Chat request that does not set store.
	return wire == OpenAIResponses || wire == OpenAIChat && key != fieldMetadata
}

func checkCrossOption(key string, raw json.RawMessage, dropped *Dropped) error {
	switch key {
	case "audio", "functions", itemCall, "web_search_options", "prompt":
		return &UnsupportedError{key}
	case "include":
		return checkIncludeOption(raw, dropped)
	case "modalities":
		return checkModalitiesOption(raw)
	case "n":
		return checkIntOption(key, raw, 1)
	case "top_logprobs":
		return checkIntOption(key, raw, 0)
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
	default:
		if !slices.Contains(convertedFields, key) && !slices.Contains(openAIFields, key) && string(raw) != "false" {
			dropped.add(key)
		}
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

func checkIncludeOption(raw json.RawMessage, dropped *Dropped) error {
	var names []string
	if err := json.Unmarshal(raw, &names); err != nil {
		return err
	}

	for _, name := range names {
		switch name {
		case "reasoning.encrypted_content":
		case "message.output_text.logprobs":
			return &UnsupportedError{"include"}
		default:
			dropped.add("include." + name)
		}
	}

	return nil
}

func checkIntOption(key string, raw json.RawMessage, want int) error {
	var n int
	if err := json.Unmarshal(raw, &n); err != nil {
		return err
	}

	if n != want {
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

// hintObject keeps the keys a conversion understands.
func hintObject(raw json.RawMessage, path string, dropped *Dropped, known ...string) (map[string]json.RawMessage, error) {
	if isNull(raw) {
		return nil, nil
	}

	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil {
		return nil, err
	}

	hintKeys(obj, path, dropped, known...)

	return obj, nil
}

func hintKeys(obj map[string]json.RawMessage, path string, dropped *Dropped, known ...string) {
	for _, k := range slices.Sorted(maps.Keys(obj)) {
		if !isNull(obj[k]) && !slices.Contains(known, k) {
			dropped.add(path + "." + k)
		}
	}
}

// hintOption returns "" for a value outside allowed. Clients add effort levels, including
// numeric ones, faster than every upstream accepts them.
func hintOption(raw json.RawMessage, path string, dropped *Dropped, allowed ...string) (string, error) {
	if isNull(raw) {
		return "", nil
	}

	var value any
	if err := json.Unmarshal(raw, &value); err != nil {
		return "", err
	}

	switch v := value.(type) {
	case string:
		if slices.Contains(allowed, v) {
			return v, nil
		}
	case float64:
	default:
		return "", fmt.Errorf("%s must be a string", path)
	}

	dropped.add(path)

	return "", nil
}
