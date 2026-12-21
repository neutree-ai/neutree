package protocol

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"strings"
)

type ID string

const (
	OpenAICompletions ID = "openai.completions"
	OpenAIEmbeddings  ID = "openai.embeddings"
	OpenAIRerank      ID = "openai.rerank"
	OpenAIChat        ID = "openai.chat"
	AnthropicMessages ID = "anthropic.messages"
	OpenAIResponses   ID = "openai.responses"
)

// Path returns the upstream inference path for a conversational protocol.
func (id ID) Path() string {
	switch id {
	case OpenAIChat:
		return "/v1/chat/completions"
	case AnthropicMessages:
		return "/v1/messages"
	case OpenAIResponses:
		return "/v1/responses"
	default:
		return ""
	}
}

func Detect(path string) ID {
	switch strings.TrimSuffix(path, "/") {
	case "/v1/completions":
		return OpenAICompletions
	case "/v1/embeddings":
		return OpenAIEmbeddings
	case "/v1/rerank":
		return OpenAIRerank
	case "/v1/chat/completions":
		return OpenAIChat
	case "/anthropic/v1/messages", "/v1/messages":
		return AnthropicMessages
	case "/v1/responses":
		return OpenAIResponses
	}

	return ""
}

type Envelope struct {
	Raw         []byte
	Fields      map[string]json.RawMessage
	Model       string
	Stream      bool
	ClientUsage bool
}

func isNull(raw json.RawMessage) bool {
	return len(raw) == 0 || bytes.Equal(bytes.TrimSpace(raw), []byte("null"))
}

func Inspect(raw []byte) (Envelope, error) {
	e := Envelope{Raw: raw, Fields: map[string]json.RawMessage{}}
	d := json.NewDecoder(bytes.NewReader(raw))

	tok, err := d.Token()
	if err != nil || tok != json.Delim('{') {
		return e, errors.New("expected JSON object")
	}

	for d.More() {
		token, err := d.Token()
		if err != nil {
			return e, err
		}

		k, ok := token.(string)
		if !ok {
			return e, errors.New("expected JSON field name")
		}

		if _, exists := e.Fields[k]; exists {
			return e, fmt.Errorf("duplicate field %q", k)
		}

		if strings.EqualFold(k, "model") && k != "model" || strings.EqualFold(k, "stream") && k != "stream" {
			return e, fmt.Errorf("invalid field spelling %q", k)
		}

		var val json.RawMessage
		if err = d.Decode(&val); err != nil {
			return e, err
		}

		e.Fields[k] = val
	}

	if _, err = d.Token(); err != nil {
		return e, err
	}

	if _, err := d.Token(); err != io.EOF {
		return e, errors.New("unexpected trailing input")
	}

	for _, key := range []string{"model", "stream", "stream_options"} {
		val := e.Fields[key]
		if isNull(val) {
			continue
		}

		switch key {
		case "model":
			err = json.Unmarshal(val, &e.Model)
		case "stream":
			err = json.Unmarshal(val, &e.Stream)
		case "stream_options":
			var opts struct {
				Include bool `json:"include_usage"`
			}
			err = json.Unmarshal(val, &opts)
			e.ClientUsage = opts.Include
		}

		if err != nil {
			return e, fmt.Errorf("%s: %w", key, err)
		}
	}

	return e, nil
}

func applyModelDefaults(wire ID, fields, defaults map[string]json.RawMessage, reasoning Reasoning, format OutputFormat) (bool, error) {
	changed := false

	for k, v := range defaults {
		if isNull(v) || (wire.Path() != "" && (isReasoningDefault(k) || k == responseFormat || k == blockText)) {
			continue
		}

		if wire == OpenAIChat && (k == maxTokens || k == completionMaxTokens || k == responsesMaxTokens) {
			if !isNull(fields[maxTokens]) || !isNull(fields[completionMaxTokens]) {
				continue
			}

			if k == responsesMaxTokens {
				k = maxTokens
			}
		} else if wire.Path() != "" {
			var err error

			k, v, err = wireParam(wire, k, v)
			if err != nil {
				return false, err
			}
		}

		if isNull(fields[k]) {
			fields[k] = v
			changed = true
		}
	}

	switch wire {
	case AnthropicMessages:
		updated, err := applyAnthropicReasoning(fields, defaults, reasoning, format)
		if err != nil {
			return false, err
		}

		if isNull(fields[maxTokens]) {
			fields[maxTokens] = json.RawMessage("4096")
			updated = true
		}

		return changed || updated, nil
	case OpenAIChat, OpenAIResponses:
		updated, err := applyOpenAIReasoning(wire, fields, defaults, reasoning)
		if err != nil {
			return false, err
		}

		formatted, err := applyOpenAIFormat(wire, fields, defaults, format)

		return changed || updated || formatted, err
	}

	return changed, nil
}

func RewriteSame(wire ID, e Envelope, defaults map[string]json.RawMessage) ([]byte, error) {
	e.Fields = maps.Clone(e.Fields)

	changed, err := applyModelDefaults(wire, e.Fields, defaults, Reasoning{}, OutputFormat{})
	if err != nil {
		return nil, err
	}

	if wire.Path() != "" {
		if err := ValidateRequest(wire, e); err != nil {
			return nil, err
		}
		// Validation accepts references only when null. Omit those SDK placeholders on the wire.
		for _, key := range nullableReferences {
			if _, ok := e.Fields[key]; ok {
				delete(e.Fields, key)

				changed = true
			}
		}
	}

	if wire == OpenAIResponses {
		updated, err := applyResponseDefaults(e.Fields)
		if err != nil {
			return nil, err
		}

		changed = changed || updated
	}

	if (wire == OpenAIChat || wire == OpenAICompletions) && e.Stream && !e.ClientUsage {
		opts := map[string]json.RawMessage{}
		if v := e.Fields["stream_options"]; !isNull(v) {
			if err := json.Unmarshal(v, &opts); err != nil {
				return nil, err
			}
		}

		opts["include_usage"] = json.RawMessage("true")
		e.Fields["stream_options"], _ = json.Marshal(opts)
		changed = true
	}

	if !changed {
		return e.Raw, nil
	}

	if wire == OpenAIChat {
		for _, key := range [...]string{maxTokens, completionMaxTokens} {
			if isNull(e.Fields[key]) {
				delete(e.Fields, key)
			}
		}
	}

	return json.Marshal(e.Fields)
}

// PromptBytes estimates input only from text-bearing fields of the client request.
func (e Envelope) PromptBytes() int64 {
	var n textBytes

	for _, key := range []string{"system", "instructions", "messages", "input", "prompt"} {
		var value textBytes
		if json.Unmarshal(e.Fields[key], &value) == nil {
			n += value
		}
	}

	return int64(n)
}

type textBytes int64

func (n *textBytes) UnmarshalJSON(b []byte) error {
	b = bytes.TrimSpace(b)
	if len(b) == 0 {
		return errors.New("empty JSON value")
	}

	switch b[0] {
	case '"':
		var s string
		if err := json.Unmarshal(b, &s); err != nil {
			return err
		}

		*n = textBytes(len(s))
	case '[':
		var values []textBytes

		if err := json.Unmarshal(b, &values); err != nil {
			return err
		}

		var total textBytes
		for _, value := range values {
			total += value
		}

		*n = total
	case '{':
		var value struct {
			Content   textBytes `json:"content"`
			Text      textBytes `json:"text"`
			Thinking  textBytes `json:"thinking"`
			Output    textBytes `json:"output"`
			Arguments textBytes `json:"arguments"`
			ToolCalls textBytes `json:"tool_calls"`
			Function  textBytes `json:"function"`
		}

		if err := json.Unmarshal(b, &value); err != nil {
			return err
		}

		*n = value.Content + value.Text + value.Thinking + value.Output + value.Arguments + value.ToolCalls + value.Function
	default:
		*n = 0
	}

	return nil
}

// Responses enables storage and strict function schemas when those flags are omitted.
func applyResponseDefaults(fields map[string]json.RawMessage) (bool, error) {
	changed := false

	if isNull(fields["store"]) {
		fields["store"] = json.RawMessage("false")
		changed = true
	}

	if raw := fields["tools"]; !isNull(raw) {
		var tools []map[string]json.RawMessage
		if err := json.Unmarshal(raw, &tools); err != nil {
			return false, err
		}

		rewrite := false

		for _, tool := range tools {
			var kind string
			if err := json.Unmarshal(tool["type"], &kind); err == nil && kind == typeFunction && isNull(tool["strict"]) {
				tool["strict"] = json.RawMessage("false")
				rewrite = true
			}
		}

		if rewrite {
			fields["tools"], _ = json.Marshal(tools)
			changed = true
		}
	}

	return changed, nil
}
