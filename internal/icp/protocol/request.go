package protocol

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"slices"
	"strings"
)

const (
	optionAuto          = "auto"
	optionNone          = "none"
	inputImage          = "input_image"
	responsesMaxTokens  = "max_output_tokens"
	fieldMessages       = "messages"
	fieldInput          = "input"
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
	if _, ok := e.Fields[itemReference]; ok {
		return &UnsupportedError{itemReference}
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

// Same-wire forwarding preserves native content blocks. Inspect only the fields
// which affect the gateway's stateless contract and the supported image sources.
func ValidateRequest(wire ID, e Envelope) error {
	// A Chat upstream decides itself which references and image sources it accepts.
	if wire == OpenAIChat {
		return validateNoLocalImage(e.Fields[fieldMessages])
	}

	if err := validateStateless(e); err != nil {
		return err
	}

	var items []struct {
		Type            string
		Content, Output json.RawMessage
	}

	key := fieldMessages
	if wire == OpenAIResponses {
		key = fieldInput
	}

	raw := e.Fields[key]
	if len(raw) == 0 || raw[0] != '[' {
		return nil
	}

	if err := json.Unmarshal(raw, &items); err != nil {
		return err
	}

	for _, it := range items {
		if it.Type == itemReference {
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

// validateNoLocalImage rejects an image in a file of the upstream host. Some inference servers can open it.
// It reads exact keys, because a struct also accepts other spellings, which could hide the real field.
func validateNoLocalImage(raw json.RawMessage) error {
	// An escaped key also matches, and most requests skip the parsing.
	if !bytes.Contains(raw, []byte("image_url")) && !bytes.Contains(raw, []byte(`\u00`)) {
		return nil
	}

	var messages []map[string]json.RawMessage
	if json.Unmarshal(raw, &messages) != nil {
		return nil
	}

	for _, message := range messages {
		content := message["content"]
		if len(content) == 0 || content[0] != '[' {
			continue
		}

		var parts []json.RawMessage
		if json.Unmarshal(content, &parts) != nil {
			continue
		}

		for _, part := range parts {
			var fields, image map[string]json.RawMessage
			if json.Unmarshal(part, &fields) != nil || isNull(fields["image_url"]) {
				continue
			}

			link := fields["image_url"]
			if json.Unmarshal(link, &image) == nil {
				link = image["url"]
			}

			var url string
			if json.Unmarshal(link, &url) == nil && isFileURL(url) {
				return &UnsupportedError{"image_url file URL"}
			}
		}
	}

	return nil
}

func isFileURL(link string) bool {
	scheme, _, _ := strings.Cut(link, ":")

	// URL parsers ignore spaces and control characters here.
	return strings.EqualFold(strings.Join(strings.Fields(scheme), ""), "file")
}

// ValidateChatReferences rejects content that is stored at the upstream, which a request policy cannot read.
func ValidateChatReferences(e Envelope) error {
	for _, k := range nullableReferences {
		if !isNull(e.Fields[k]) {
			return &UnsupportedError{k}
		}
	}

	var items []struct {
		Type    string
		Content json.RawMessage
	}

	if raw := e.Fields[fieldMessages]; !isNull(raw) {
		if err := json.Unmarshal(raw, &items); err != nil {
			return err
		}
	}

	for _, it := range items {
		if it.Type == itemReference {
			return &UnsupportedError{it.Type}
		}

		if len(it.Content) == 0 || it.Content[0] != '[' {
			continue
		}

		var parts []struct {
			Type string
			File struct {
				ID string `json:"file_id"`
			}
		}

		if err := json.Unmarshal(it.Content, &parts); err != nil {
			return err
		}

		for _, p := range parts {
			if p.Type == itemReference {
				return &UnsupportedError{p.Type}
			}

			if p.File.ID != "" {
				return &UnsupportedError{"file.file_id"}
			}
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
		source, err := p.source(wire)
		if err != nil {
			return err
		}

		if err := p.validateFileReference(wire, source); err != nil {
			return err
		}

		switch p.Type {
		case blockImage, inputImage:
			if err := p.validateImage(wire, source); err != nil {
				return err
			}
		case blockResult:
			if wire == AnthropicMessages && !nested {
				if err := validateNativeParts(wire, p.Content, true); err != nil {
					return err
				}
			}
		case itemReference:
			return &UnsupportedError{p.Type}
		}
	}

	return nil
}

type validationPart struct {
	Type     string
	Content  json.RawMessage
	FileID   string          `json:"file_id"`
	ImageURL json.RawMessage `json:"image_url"`
	// Blocks other than images and documents give source another type.
	Source json.RawMessage
}

type validationSource struct {
	Type      string
	URL       string
	Data      json.RawMessage
	FileID    string `json:"file_id"`
	MediaType string `json:"media_type"`
}

func (p validationPart) source(wire ID) (s validationSource, err error) {
	if wire == AnthropicMessages && (p.Type == "document" || p.Type == blockImage) && !isNull(p.Source) {
		err = json.Unmarshal(p.Source, &s)
	}

	return s, err
}

func (p validationPart) validateFileReference(wire ID, source validationSource) error {
	switch {
	case wire == OpenAIResponses && (p.Type == "input_file" || p.Type == inputImage) && p.FileID != "":
		return &UnsupportedError{"file_id"}
	case source.FileID != "" || source.Type == "file":
		return &UnsupportedError{"source.file_id"}
	}

	return nil
}

func (p validationPart) validateImage(wire ID, source validationSource) error {
	switch wire {
	case AnthropicMessages:
		switch source.Type {
		case "url":
			return validateImageLink(source.URL)
		case "base64":
			data := bytes.TrimSpace(source.Data)
			if !strings.HasPrefix(source.MediaType, "image/") || strings.Contains(source.MediaType, ",") || len(data) <= 2 || data[0] != '"' || data[len(data)-1] != '"' {
				return validateImageLink("")
			}

			return validateImageLink("data:" + source.MediaType + ";base64,x")
		default:
			return validateImageLink("")
		}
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
	r := Request{Dropped: new(Dropped), Model: e.Model, Stream: e.Stream, Params: make(map[string]json.RawMessage)}

	if wire == OpenAIResponses {
		if err := validateStateless(e); err != nil {
			return r, err
		}
	}

	if err := checkCrossOptions(wire, e.Fields, r.Dropped); err != nil {
		return r, err
	}

	if err := r.readOutputOptions(wire, e.Fields); err != nil {
		return r, err
	}

	tools := toolSet{wire: wire, dropped: r.Dropped}
	if _, err := tools.add(e.Fields["tools"], ""); err != nil {
		return r, err
	}

	for _, key := range []string{"temperature", "top_p", maxTokens, completionMaxTokens, responsesMaxTokens, paramStop, stopSequences} {
		v := e.Fields[key]
		if isNull(v) || string(v) == "[]" {
			continue
		}

		canonical := key
		if mapped, ok := canonicalParamKeys[key]; ok {
			canonical = mapped
		}

		r.Params[canonical] = v
	}

	if wire != AnthropicMessages {
		for _, key := range openAIFields {
			r.Params[key] = e.Fields[key]
		}
	}

	decoder := contentDecoder{wire: wire, dropped: r.Dropped, tools: &tools}

	system, items := e.Fields["system"], e.Fields[fieldMessages]
	if wire == OpenAIResponses {
		system, items = e.Fields["instructions"], e.Fields[fieldInput]
	}

	if !isNull(system) {
		parts, err := decoder.parts(system, false)
		if err != nil {
			return r, err
		}

		r.Messages = append(r.Messages, Message{roleSystem, parts})
	}

	if len(items) > 0 && items[0] == '"' && wire == OpenAIResponses {
		parts, err := decoder.parts(items, false)
		if err != nil {
			return r, err
		}

		r.Messages = append(r.Messages, Message{roleUser, parts})
	} else {
		msgs, err := decoder.messages(items)
		if err != nil {
			return r, err
		}

		r.Messages = append(r.Messages, msgs...)
	}

	// Input items can declare tools too.
	r.Tools = tools.tools

	return r, r.readChoice(wire, e.Fields)
}

func (r *Request) readChoice(wire ID, fields map[string]json.RawMessage) error {
	if raw := fields["parallel_tool_calls"]; !isNull(raw) {
		if err := json.Unmarshal(raw, &r.Parallel); err != nil {
			return err
		}
	}

	if len(r.Tools) == 0 {
		// Upstreams reject tool options when the request declares no tools.
		r.Parallel = nil
		return nil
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
			namedTool
			allowedTools
			Allowed allowedTools `json:"allowed_tools"`
			Disable *bool        `json:"disable_parallel_tool_use"`
		}

		if err := json.Unmarshal(raw, &c); err != nil {
			return err
		}

		r.ToolChoice, r.ToolName = c.Type, c.upstreamName(wire)

		switch c.Type {
		case toolCustom, toolSearch:
			r.ToolChoice = typeFunction
		case "allowed_tools":
			allowed := c.allowedTools
			if !isNull(c.Allowed.Tools) {
				allowed = c.Allowed
			}

			if err := r.keepTools(wire, allowed.Tools); err != nil {
				return err
			}

			if len(r.Tools) == 0 {
				r.Parallel = nil
				r.dropChoice()

				return nil
			}

			r.ToolChoice = cmp.Or(c.Mode, c.Allowed.Mode)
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

		if !slices.ContainsFunc(r.Tools, func(t Tool) bool { return t.Name == r.ToolName }) {
			r.dropChoice()
		}
	case optionAuto, optionNone, choiceRequired:
	default:
		r.dropChoice()
	}

	return nil
}

// namedTool is a reference to a tool in tool_choice.
type namedTool struct {
	Type, Name, Namespace string
	Function, Custom      struct{ Name string }
}

func (n namedTool) upstreamName(wire ID) string {
	name := n.Name

	switch n.Type {
	case typeFunction:
		name = cmp.Or(n.Function.Name, name)
	case toolCustom:
		name = cmp.Or(n.Custom.Name, name)
	case toolSearch:
		return toolSearch
	}

	return requestToolName(wire, n.Type, n.Namespace, name)
}

type allowedTools struct {
	Mode  string
	Tools json.RawMessage
}

// keepTools removes the tools that an allowlist does not name.
func (r *Request) keepTools(wire ID, allowlist json.RawMessage) error {
	allowed := make(map[string]bool)

	if !isNull(allowlist) {
		entries, err := decodeList[namedTool](allowlist, knownTools)
		if err != nil {
			return err
		}

		for _, entry := range entries {
			// A hosted tool can have the name of a function.
			switch entry.Type {
			case typeFunction, toolCustom, toolSearch:
				allowed[entry.upstreamName(wire)] = true
			}
		}
	}

	r.Tools = slices.DeleteFunc(r.Tools, func(t Tool) bool { return !allowed[t.Name] })

	return nil
}

func (r *Request) dropChoice() {
	r.Dropped.add("tool_choice")
	r.ToolChoice, r.ToolName = "", ""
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
			if isNull(schema) {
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

// splitSystem joins the leading system messages. Later ones keep their position, because moving them
// to the front would change the prefix of a cached conversation. Chat templates can reject a system
// message there and Anthropic has no such role, so both receive it as user text.
func (r Request) splitSystem(wire ID) (string, []Message) {
	n := 0
	var instruction []string

	for ; n < len(r.Messages) && r.Messages[n].Role == roleSystem; n++ {
		for _, b := range r.Messages[n].Blocks {
			switch {
			case b.Kind != blockText:
				r.Dropped.add("system." + b.Kind)
			case b.Text != "":
				instruction = append(instruction, b.Text)
			}
		}
	}

	msgs := r.Messages[n:]
	if wire != OpenAIResponses {
		msgs = systemAsUser(msgs)
	}

	return strings.Join(instruction, "\n\n"), msgs
}

// systemAsUser holds a message back while tool calls wait for their results, which must come first.
// A message that is not a result ends the wait, because a call can lose its result.
func systemAsUser(in []Message) []Message {
	var held []Message

	msgs := make([]Message, 0, len(in))
	waiting := map[string]bool{}

	for _, m := range in {
		if m.Role == roleSystem {
			m.Role = roleUser
			if len(waiting) > 0 {
				held = append(held, m)
				continue
			}
		} else if m.Role == roleAssistant || !slices.ContainsFunc(m.Blocks, func(b Block) bool { return b.Kind == blockResult }) {
			msgs = append(msgs, held...)
			held = nil

			clear(waiting)
		}

		for _, b := range m.Blocks {
			switch b.Kind {
			case blockCall:
				waiting[b.ID] = true
			case blockResult:
				delete(waiting, b.ID)
			}
		}

		msgs = append(msgs, m)

		if len(waiting) == 0 {
			msgs = append(msgs, held...)
			held = nil
		}
	}

	return append(msgs, held...)
}

func (w wireCodec) EncodeRequest(r Request, opts EncodeOpts) ([]byte, error) {
	wire := ID(w)

	model := r.Model
	if opts.Model != "" {
		model = opts.Model
	}

	out := wireObject{"model": model, "stream": r.Stream}
	instruction, msgs := r.splitSystem(wire)

	if instruction != "" {
		switch wire {
		case OpenAIChat:
			msgs = append([]Message{{roleSystem, []Block{{Kind: blockText, Text: instruction}}}}, msgs...)
		case OpenAIResponses:
			out["instructions"] = instruction
		default:
			out["system"] = instruction
		}
	}

	body, err := renderMessages(wire, msgs, true)
	if err != nil {
		return nil, err
	}

	if wire == OpenAIResponses {
		out[fieldInput] = body
		out["store"] = false
	} else {
		out[fieldMessages] = body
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

		if !acceptsField(wire, k) {
			r.Dropped.add(k)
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

	skipDefaultFormat, skipDefaultReasoning, err := r.encodeOptions(wire, fields, opts.Defaults)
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

func (r Request) encodeOptions(wire ID, fields, defaults map[string]json.RawMessage) (bool, bool, error) {
	reasoning, format := r.Reasoning, r.OutputFormat
	skipDefaultFormat := false
	skipDefaultReasoning := false

	switch wire {
	case OpenAIChat:
		// Chat templates accept different effort levels and can reject the ones a Messages client sends by default.
		if reasoning.source != "" && reasoning.Effort != optionNone {
			r.Dropped.add(reasoning.source)

			reasoning = Reasoning{}
		}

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
			text["format"] = raw
			fields[blockText], _ = json.Marshal(text)
		}
	case AnthropicMessages:
		output := map[string]json.RawMessage{}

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

			if err := reasoning.writeAnthropic(fields, manual, output); err != nil {
				return false, false, err
			}

			if isNull(fields[blockThink]) {
				r.Dropped.add(blockThink)
			}

			if len(output) > 0 && isNull(fields[outputConfig]) {
				fields[outputConfig], _ = json.Marshal(output)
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
