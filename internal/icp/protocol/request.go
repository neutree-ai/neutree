package protocol

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"
)

const (
	optionAuto          = "auto"
	optionNone          = "none"
	inputImage          = "input_image"
	responsesMaxTokens  = "max_output_tokens"
	maxTokens           = "max_tokens"
	completionMaxTokens = "max_completion_tokens"
	stopSequences       = "stop_sequences"
	paramStop           = "stop"
	choiceRequired      = "required"
)

var canonicalParamKeys = map[string]string{
	responsesMaxTokens:  maxTokens,
	completionMaxTokens: maxTokens,
	stopSequences:       paramStop,
}

type UnsupportedError struct{ Feature string }

func (e *UnsupportedError) Error() string {
	return "unsupported stateless gateway feature: " + e.Feature
}

var nullableReferences = [...]string{"previous_response_id", "conversation"}

func validateStateless(e Envelope) error {
	if _, ok := e.Fields["item_reference"]; ok {
		return &UnsupportedError{"item_reference"}
	}

	for _, k := range nullableReferences {
		if !isNull(e.Fields[k]) {
			return &UnsupportedError{k}
		}
	}

	for _, k := range []string{"store", "background"} {
		if raw := e.Fields[k]; !isNull(raw) {
			var b bool
			if err := json.Unmarshal(raw, &b); err != nil {
				return err
			}

			if b {
				return &UnsupportedError{k}
			}
		}
	}

	return nil
}

func parseTools(wire ID, raw json.RawMessage) ([]Tool, error) {
	if isNull(raw) {
		return nil, nil
	}
	var defs []struct {
		Tool
		Type        string
		Function    *Tool
		InputSchema json.RawMessage `json:"input_schema"`
	}

	if err := json.Unmarshal(raw, &defs); err != nil {
		return nil, err
	}

	tools := make([]Tool, 0, len(defs))

	for _, d := range defs {
		t := d.Tool

		switch {
		case wire == AnthropicMessages && (d.Type == "" || d.Type == "custom"):
			t.Parameters = d.InputSchema
		case wire == OpenAIResponses && d.Type == typeFunction:
		case wire == OpenAIChat && d.Type == typeFunction && d.Function != nil:
			t = *d.Function
		default:
			return nil, &UnsupportedError{"tool type " + d.Type}
		}

		if t.Name == "" {
			return nil, errors.New("tool name is required")
		}

		tools = append(tools, t)
	}

	return tools, nil
}

// Same-wire forwarding preserves native content blocks. Inspect only the fields
// which affect the gateway's stateless contract and the supported image sources.
func ValidateRequest(wire ID, e Envelope) error {
	if err := validateStateless(e); err != nil {
		return err
	}

	var items []struct {
		Type            string
		Content, Output json.RawMessage
	}

	key := "messages"
	if wire == OpenAIResponses {
		key = "input"
	}

	raw := e.Fields[key]
	if len(raw) == 0 || raw[0] != '[' {
		return nil
	}

	if err := json.Unmarshal(raw, &items); err != nil {
		return err
	}

	for _, it := range items {
		if it.Type == "item_reference" {
			return &UnsupportedError{it.Type}
		}

		content := it.Content

		if wire == OpenAIResponses {
			switch it.Type {
			case "", itemMessage:
			case itemOutput:
				content = it.Output
			default:
				continue
			}
		}

		if err := validateNativeParts(wire, content, false); err != nil {
			return err
		}
	}

	return nil
}

func validateNativeParts(wire ID, v json.RawMessage, nested bool) error {
	if len(v) == 0 || v[0] != '[' {
		return nil
	}

	var parts []validationPart
	if err := json.Unmarshal(v, &parts); err != nil {
		return err
	}

	for _, p := range parts {
		if err := p.validateFileReference(wire); err != nil {
			return err
		}

		switch p.Type {
		case blockImage, "image_url", inputImage:
			if err := p.validateImage(wire); err != nil {
				return err
			}
		case blockResult:
			if wire == AnthropicMessages && !nested {
				if err := validateNativeParts(wire, p.Content, true); err != nil {
					return err
				}
			}
		case "item_reference":
			return &UnsupportedError{p.Type}
		}
	}

	return nil
}

type validationPart struct {
	Type     string
	Content  json.RawMessage
	File     json.RawMessage
	FileID   string          `json:"file_id"`
	ImageURL json.RawMessage `json:"image_url"`
	Source   struct {
		Type      string
		URL       string
		Data      json.RawMessage
		FileID    string `json:"file_id"`
		MediaType string `json:"media_type"`
	}
}

func (p validationPart) validateFileReference(wire ID) error {
	return validateFileReference(wire, fileReference{
		Type:         p.Type,
		File:         p.File,
		FileID:       p.FileID,
		SourceType:   p.Source.Type,
		SourceFileID: p.Source.FileID,
	})
}

func (p validationPart) validateImage(wire ID) error {
	switch wire {
	case AnthropicMessages:
		switch p.Source.Type {
		case "url":
			return validateImageLink(p.Source.URL)
		case "base64":
			data := bytes.TrimSpace(p.Source.Data)
			if !strings.HasPrefix(p.Source.MediaType, "image/") || strings.Contains(p.Source.MediaType, ",") || len(data) <= 2 || data[0] != '"' || data[len(data)-1] != '"' {
				return validateImageLink("")
			}

			return validateImageLink("data:" + p.Source.MediaType + ";base64,x")
		default:
			return validateImageLink("")
		}
	case OpenAIChat:
		var image struct {
			URL string `json:"url"`
		}

		if err := json.Unmarshal(p.ImageURL, &image); err != nil {
			return err
		}

		return validateImageLink(image.URL)
	case OpenAIResponses:
		var link string
		if err := json.Unmarshal(p.ImageURL, &link); err != nil {
			return err
		}

		return validateImageLink(link)
	default:
		return nil
	}
}

func (w wireCodec) DecodeRequest(e Envelope) (Request, error) {
	wire := ID(w)

	r := Request{Model: e.Model, Stream: e.Stream, Params: make(map[string]json.RawMessage)}
	if err := validateStateless(e); err != nil {
		return r, err
	}

	if err := validateCrossOptions(e.Fields); err != nil {
		return r, err
	}

	if err := r.readOutputOptions(wire, e.Fields); err != nil {
		return r, err
	}

	tools, err := parseTools(wire, e.Fields["tools"])
	if err != nil {
		return r, err
	}

	r.Tools = tools
	if err = r.readChoice(e.Fields); err != nil {
		return r, err
	}

	for _, key := range []string{"temperature", "top_p", maxTokens, completionMaxTokens, responsesMaxTokens, paramStop, stopSequences} {
		v := e.Fields[key]
		if isNull(v) {
			continue
		}

		canonical := key
		if mapped, ok := canonicalParamKeys[key]; ok {
			canonical = mapped
		}

		r.Params[canonical] = v
	}

	system, items := e.Fields["system"], e.Fields["messages"]
	if wire == OpenAIResponses {
		system, items = e.Fields["instructions"], e.Fields["input"]
	}

	if !isNull(system) {
		parts, err := decodeParts(wire, system, false)
		if err != nil {
			return r, err
		}

		r.Messages = append(r.Messages, Message{roleSystem, parts})
	}

	if len(items) > 0 && items[0] == '"' && wire == OpenAIResponses {
		parts, err := decodeParts(wire, items, false)
		r.Messages = append(r.Messages, Message{roleUser, parts})

		return r, err
	}

	msgs, err := decodeMessages(wire, items)
	r.Messages = append(r.Messages, msgs...)

	return r, err
}

func (r *Request) readChoice(fields map[string]json.RawMessage) error {
	if raw := fields["parallel_tool_calls"]; !isNull(raw) {
		if err := json.Unmarshal(raw, &r.Parallel); err != nil {
			return err
		}
	}

	raw := fields["tool_choice"]
	if isNull(raw) {
		return nil
	}

	if raw[0] == '"' {
		if err := json.Unmarshal(raw, &r.ToolChoice); err != nil {
			return err
		}
	} else {
		var c struct {
			Type, Name string
			Function   struct{ Name string }
			Disable    *bool `json:"disable_parallel_tool_use"`
		}

		if err := json.Unmarshal(raw, &c); err != nil {
			return err
		}

		r.ToolChoice, r.ToolName = c.Type, c.Name
		if c.Type == typeFunction && c.Function.Name != "" {
			r.ToolName = c.Function.Name
		}

		if c.Disable != nil {
			allow := !*c.Disable
			r.Parallel = &allow
		}
	}

	switch r.ToolChoice {
	case "any":
		r.ToolChoice = choiceRequired
	case roleTool, typeFunction:
		r.ToolChoice = typeFunction
		if r.ToolName == "" {
			return errors.New("tool_choice requires a name")
		}
	case optionAuto, optionNone, choiceRequired:
	default:
		return &UnsupportedError{"tool_choice " + r.ToolChoice}
	}

	return nil
}

func (r Request) writeTools(wire ID, out wireObject) {
	if len(r.Tools) > 0 {
		defs := make([]wireObject, 0, len(r.Tools))

		for _, t := range r.Tools {
			obj := wireObject{"name": t.Name}
			if t.Description != "" {
				obj["description"] = t.Description
			}

			schema := t.Parameters
			if len(schema) == 0 {
				schema = json.RawMessage(`{"type":"object","properties":{}}`)
			}

			if wire == AnthropicMessages {
				obj["input_schema"] = schema
			} else {
				obj["parameters"] = schema
			}

			if t.Strict != nil && wire != OpenAIResponses {
				obj["strict"] = *t.Strict
			}

			if wire == OpenAIResponses {
				obj["type"] = typeFunction
				obj["strict"] = t.Strict != nil && *t.Strict
			}

			if wire == OpenAIChat {
				obj = wireObject{"type": typeFunction, "function": obj}
			}

			defs = append(defs, obj)
		}

		out["tools"] = defs
	}

	mode := r.ToolChoice
	if wire == AnthropicMessages {
		if mode == "" && r.Parallel == nil {
			return
		}

		if mode == "" {
			mode = optionAuto
		}

		if mode == choiceRequired {
			mode = "any"
		}

		choice := wireObject{"type": mode}
		if mode == typeFunction {
			choice["type"], choice["name"] = roleTool, r.ToolName
		}

		if r.Parallel != nil && mode != optionNone {
			choice["disable_parallel_tool_use"] = !*r.Parallel
		}

		out["tool_choice"] = choice

		return
	}

	if r.Parallel != nil {
		out["parallel_tool_calls"] = *r.Parallel
	}

	if mode == typeFunction {
		choice := wireObject{"type": mode}
		if wire == OpenAIChat {
			choice["function"] = wireObject{"name": r.ToolName}
		} else {
			choice["name"] = r.ToolName
		}

		out["tool_choice"] = choice
	} else if mode != "" {
		out["tool_choice"] = mode
	}
}

func (w wireCodec) EncodeRequest(r Request, opts EncodeOpts) ([]byte, error) {
	wire := ID(w)

	model := r.Model
	if opts.Model != "" {
		model = opts.Model
	}

	out := wireObject{"model": model, "stream": r.Stream}
	msgs := r.Messages

	if wire != OpenAIChat {
		var instruction []string
		msgs = make([]Message, 0, len(r.Messages))

		for _, m := range r.Messages {
			if m.Role == roleSystem {
				for _, b := range m.Blocks {
					if b.Kind != blockText {
						return nil, &UnsupportedError{"non-text system message"}
					}

					instruction = append(instruction, b.Text)
				}
			} else {
				msgs = append(msgs, m)
			}
		}

		if len(instruction) > 0 {
			key := "system"
			if wire == OpenAIResponses {
				key = "instructions"
			}

			out[key] = strings.Join(instruction, "\n\n")
		}
	}

	body, err := renderMessages(wire, msgs)
	if err != nil {
		return nil, err
	}

	if wire == OpenAIResponses {
		out["input"] = body
		out["store"] = false
	} else {
		out["messages"] = body
	}

	r.writeTools(wire, out)

	if wire == OpenAIChat && r.Stream && opts.IncludeUsage {
		out["stream_options"] = wireObject{"include_usage": true}
	}

	fields := make(map[string]json.RawMessage, len(r.Params))

	for k, v := range r.Params {
		if isNull(v) {
			continue
		}

		k, v, err = wireParam(wire, k, v)
		if err != nil {
			return nil, err
		}

		fields[k] = v
	}

	if err := applyScalarDefaults(wire, fields, opts.Defaults); err != nil {
		return nil, err
	}

	skipDefaultFormat, skipDefaultReasoning, err := encodeRequestOptions(wire, fields, opts.Defaults, r.Reasoning, r.OutputFormat)
	if err != nil {
		return nil, err
	}

	if err := applyOutputDefaults(wire, fields, opts.Defaults, skipDefaultFormat, skipDefaultReasoning); err != nil {
		return nil, err
	}

	for k, v := range fields {
		if _, alreadySet := out[k]; !alreadySet {
			out[k] = v
		}
	}

	return json.Marshal(out)
}

func encodeRequestOptions(wire ID, fields, defaults map[string]json.RawMessage, reasoning Reasoning, format OutputFormat) (bool, bool, error) {
	skipDefaultFormat := false
	skipDefaultReasoning := false

	switch wire {
	case OpenAIChat:
		if reasoning.Effort != "" {
			fields[effortKey], _ = json.Marshal(reasoning.Effort)
		} else if reasoning != (Reasoning{}) {
			skipDefaultReasoning = true
		}

		if format.Type != "" {
			raw, err := format.marshal(wire)
			if err != nil {
				return false, false, err
			}

			fields[responseFormat] = raw
		}
	case OpenAIResponses:
		if reasoning != (Reasoning{}) {
			fields[itemReason], _ = json.Marshal(reasoning)
		}

		if format.Type != "" {
			raw, err := format.marshal(wire)
			if err != nil {
				return false, false, err
			}

			text := map[string]json.RawMessage{}
			if existing := fields[blockText]; !isNull(existing) {
				if err := json.Unmarshal(existing, &text); err != nil {
					return false, false, err
				}
			}

			text["format"] = raw
			fields[blockText], _ = json.Marshal(text)
		}
	case AnthropicMessages:
		output := map[string]json.RawMessage{}
		if existing := fields[outputConfig]; !isNull(existing) {
			if err := json.Unmarshal(existing, &output); err != nil {
				return false, false, err
			}
		}

		if format.Type == blockText {
			skipDefaultFormat = true
		} else if format.Type != "" {
			raw, err := format.marshal(wire)
			if err != nil {
				return false, false, err
			}

			output["format"] = raw
		}

		if reasoning != (Reasoning{}) {
			manual, err := anthropicManualDefault(defaults[blockThink])
			if err != nil {
				return false, false, err
			}

			if len(output) > 0 {
				fields[outputConfig], _ = json.Marshal(output)
			}

			if err := reasoning.writeAnthropic(fields, manual, output); err != nil {
				return false, false, err
			}
		} else if len(output) > 0 {
			fields[outputConfig], _ = json.Marshal(output)
		}
	}

	return skipDefaultFormat, skipDefaultReasoning, nil
}

func wireParam(wire ID, k string, v json.RawMessage) (string, json.RawMessage, error) {
	switch k {
	case maxTokens, completionMaxTokens, responsesMaxTokens:
		k = maxTokens
		if wire == OpenAIResponses {
			k = responsesMaxTokens
		}
	case paramStop, stopSequences:
		if wire == OpenAIResponses {
			return "", nil, &UnsupportedError{"stop sequences on Responses"}
		}

		k = paramStop
		if wire == AnthropicMessages {
			k = stopSequences
		}
	}

	if k == stopSequences && len(v) > 0 && v[0] == '"' {
		// The value is already a JSON string; Anthropic expects an array of strings.
		v = append(append(json.RawMessage{'['}, v...), ']')
	}

	return k, v, nil
}
