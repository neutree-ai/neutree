package protocol

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
)

const (
	responseFormat          = "response_format"
	jsonObject              = "json_object"
	jsonSchema              = "json_schema"
	defaultOutputFormatName = "output"
)

func (f *OutputFormat) decode(wire ID, path string, raw json.RawMessage) error {
	if isNull(raw) {
		return nil
	}

	var spec map[string]json.RawMessage
	if err := json.Unmarshal(raw, &spec); err != nil {
		return err
	}

	if isNull(spec["type"]) {
		return fmt.Errorf("%s.type is required", path)
	}

	if err := json.Unmarshal(spec["type"], &f.Type); err != nil {
		return err
	}

	switch f.Type {
	case blockText, jsonObject:
		if wire == AnthropicMessages {
			return &UnsupportedError{path + ".type"}
		}

		return checkOptionKeys(spec, path, "type")
	case jsonSchema:
	default:
		return &UnsupportedError{path + ".type"}
	}

	var err error

	switch wire {
	case OpenAIChat:
		if err := checkOptionKeys(spec, path, "type", jsonSchema); err != nil {
			return err
		}

		path += "." + jsonSchema
		spec, err = optionObject(spec[jsonSchema], path, "schema", "name", "description", "strict")
	case OpenAIResponses:
		err = checkOptionKeys(spec, path, "type", "schema", "name", "description", "strict")
	case AnthropicMessages:
		err = checkOptionKeys(spec, path, "type", "schema")
	}

	if err != nil {
		return err
	}

	f.Schema = spec["schema"]
	if len(f.Schema) == 0 || f.Schema[0] != '{' {
		return fmt.Errorf("%s.schema must be a JSON object", path)
	}

	if wire == AnthropicMessages {
		strict := true
		f.Strict = &strict

		return nil
	}

	if err := json.Unmarshal(spec["name"], &f.Name); err != nil || f.Name == "" {
		return fmt.Errorf("%s.name must be a non-empty string", path)
	}

	if desc := spec["description"]; !isNull(desc) {
		if err := json.Unmarshal(desc, &f.Description); err != nil {
			return err
		}
	}

	if strict := spec["strict"]; !isNull(strict) {
		return json.Unmarshal(strict, &f.Strict)
	}

	return nil
}

func (f OutputFormat) marshal(wire ID) (json.RawMessage, error) {
	if wire == AnthropicMessages {
		if f.Type != jsonSchema {
			return nil, &UnsupportedError{f.Type + " on Anthropic"}
		}

		schema, err := f.anthropicSchema()
		if err != nil {
			return nil, err
		}

		return json.Marshal(wireObject{"type": jsonSchema, "schema": schema})
	}

	if f.Type == jsonSchema {
		if f.Name == "" {
			f.Name = defaultOutputFormatName
		}

		if wire == OpenAIChat {
			f.Type = ""

			return json.Marshal(wireObject{"type": jsonSchema, jsonSchema: f})
		}
	}

	return json.Marshal(f)
}

func (f OutputFormat) anthropicSchema() (json.RawMessage, error) {
	if f.Description == "" {
		return f.Schema, nil
	}

	var root map[string]json.RawMessage
	if err := json.Unmarshal(f.Schema, &root); err != nil {
		return nil, err
	}

	if raw, ok := root["description"]; ok {
		var description string
		if err := json.Unmarshal(raw, &description); err != nil || description != f.Description {
			return nil, &UnsupportedError{"output format description conflicts with schema.description"}
		}

		return f.Schema, nil
	}

	// Insert only the root annotation. Keep the original schema bytes and key order.
	description, _ := json.Marshal(f.Description)
	schema := append(json.RawMessage(`{"description":`), description...)

	if len(root) != 0 {
		schema = append(schema, ',')
	}

	return append(schema, bytes.TrimSpace(f.Schema)[1:]...), nil
}

func applyOpenAIFormat(wire ID, fields, defaults map[string]json.RawMessage, format OutputFormat) error {
	if wire == OpenAIChat {
		if format.Type != "" {
			raw, err := format.marshal(wire)
			if err != nil {
				return err
			}

			fields[responseFormat] = raw

			return nil
		}

		if isNull(fields[responseFormat]) && !isNull(defaults[responseFormat]) {
			fields[responseFormat] = defaults[responseFormat]
		}

		return nil
	}

	if format.Type == "" && isNull(defaults[blockText]) {
		return nil
	}

	text := make(map[string]json.RawMessage)
	if raw := fields[blockText]; !isNull(raw) {
		if err := json.Unmarshal(raw, &text); err != nil {
			return err
		}
	}

	before := maps.Clone(text)

	if err := mergeOutputDefaults(wire, text, defaults[blockText], format, false); err != nil {
		return err
	}

	if !maps.EqualFunc(before, text, func(a, b json.RawMessage) bool {
		return bytes.Equal(a, b)
	}) {
		fields[blockText], _ = json.Marshal(text)
	}

	return nil
}

// Responses text and Anthropic output_config both default their sibling fields independently.
func mergeOutputDefaults(wire ID, output map[string]json.RawMessage, raw json.RawMessage, format OutputFormat, clientReasoning bool) error {
	if format.Type != "" && !(wire == AnthropicMessages && format.Type == blockText) {
		value, err := format.marshal(wire)
		if err != nil {
			return err
		}

		output["format"] = value
	}

	if isNull(raw) {
		return nil
	}

	var defaults map[string]json.RawMessage
	if err := json.Unmarshal(raw, &defaults); err != nil {
		return err
	}

	for k, v := range defaults {
		if k == "format" && format.Type != "" || k == "effort" && clientReasoning {
			continue
		}

		if !isNull(v) && isNull(output[k]) {
			output[k] = v
		}
	}

	return nil
}
