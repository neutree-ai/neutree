package protocol

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	v1 "github.com/neutree-ai/neutree/api/v1"
)

type ID string

const (
	OpenAICompletions         ID = "openai.completions"
	OpenAIEmbeddings          ID = "openai.embeddings"
	OpenAIRerank              ID = "openai.rerank"
	OpenAIChat                ID = v1.ProtocolOpenAIChat
	AnthropicMessages         ID = v1.ProtocolAnthropicMessages
	OpenAIResponses           ID = v1.ProtocolOpenAIResponses
	anthropicDefaultMaxTokens    = "4096"
)

// Path returns the upstream inference path for a conversational protocol.
func (id ID) Path() string {
	switch id {
	case OpenAIChat:
		return v1.RouteTypeChatCompletions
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
	case v1.RouteTypeEmbeddings:
		return OpenAIEmbeddings
	case v1.RouteTypeRerank:
		return OpenAIRerank
	case OpenAIChat.Path():
		return OpenAIChat
	case "/anthropic/v1/messages", AnthropicMessages.Path():
		return AnthropicMessages
	case OpenAIResponses.Path():
		return OpenAIResponses
	}

	return ""
}

// Envelope holds read-only field slices backed by Raw. Replace field values
// rather than changing their bytes in place.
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

func rawMapsEqual(a, b map[string]json.RawMessage) bool {
	return maps.EqualFunc(a, b, func(a, b json.RawMessage) bool { return bytes.Equal(a, b) })
}

// MarshalNoEscape encodes JSON without HTML-escaping '<', '>', or '&'.
func MarshalNoEscape(v any) ([]byte, error) {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)

	if err := enc.Encode(v); err != nil {
		return nil, err
	}

	return bytes.TrimSuffix(b.Bytes(), []byte{'\n'}), nil
}

// valueEnd returns the offset of the comma or bracket that follows the value at i. The text around
// it must be valid JSON.
func valueEnd(raw []byte, i int) int {
	for depth := 0; ; i++ {
		switch raw[i] {
		case '"':
			i = stringEnd(raw, i)
		case '{', '[':
			depth++
		case '}', ']', ',':
			if depth == 0 {
				return i
			}

			if raw[i] != ',' {
				depth--
			}
		}
	}
}

// stringEnd returns the offset of the quote that closes the string that starts at i.
func stringEnd(raw []byte, i int) int {
	for {
		i += 1 + bytes.IndexByte(raw[i+1:], '"')

		first := i
		for raw[first-1] == '\\' {
			first--
		}

		if (i-first)%2 == 0 {
			return i
		}
	}
}

// Inspect validates the whole body and then only locates its fields, because a json.Decoder
// allocates more than twice the size of the body.
func Inspect(raw []byte) (Envelope, error) {
	e := Envelope{Raw: raw, Fields: map[string]json.RawMessage{}}

	if start := bytes.TrimLeft(raw, " \t\r\n"); len(start) == 0 || start[0] != '{' {
		return e, errors.New("expected JSON object")
	}

	if !json.Valid(raw) {
		return e, json.Unmarshal(raw, new(json.RawMessage))
	}

	for next := bytes.IndexByte(raw, '{'); ; {
		quote := bytes.IndexByte(raw[next:], '"')
		if quote < 0 {
			break
		}

		quote += next
		colon := stringEnd(raw, quote) + 1

		var k string
		if err := json.Unmarshal(raw[quote:colon], &k); err != nil {
			return e, err
		}

		if _, exists := e.Fields[k]; exists {
			return e, fmt.Errorf("duplicate field %q", k)
		}

		if strings.EqualFold(k, "model") && k != "model" || strings.EqualFold(k, "stream") && k != "stream" {
			return e, fmt.Errorf("invalid field spelling %q", k)
		}

		colon += bytes.IndexByte(raw[colon:], ':')
		next = valueEnd(raw, colon+1)
		e.Fields[k] = slices.Clip(bytes.TrimSpace(raw[colon+1 : next]))
	}

	if val := e.Fields["model"]; !isNull(val) {
		if err := json.Unmarshal(val, &e.Model); err != nil {
			return e, fmt.Errorf("model: %w", err)
		}
	}

	if val := e.Fields["stream"]; !isNull(val) {
		if err := json.Unmarshal(val, &e.Stream); err != nil {
			return e, fmt.Errorf("stream: %w", err)
		}
	}

	if val := e.Fields["stream_options"]; !isNull(val) {
		var opts struct {
			Include bool `json:"include_usage"`
		}

		if err := json.Unmarshal(val, &opts); err != nil {
			return e, fmt.Errorf("stream_options: %w", err)
		}

		e.ClientUsage = opts.Include
	}

	return e, nil
}

func applyScalarDefaults(wire ID, fields, defaults map[string]json.RawMessage) error {
	for _, k := range slices.Sorted(maps.Keys(defaults)) {
		v := defaults[k]
		if isNull(v) || (wire.Path() != "" && (isReasoningDefault(k) || k == responseFormat || k == blockText)) {
			continue
		}

		// Responses cannot express stop sequences. Only an explicit client request should fail conversion.
		if wire == OpenAIResponses && (k == paramStop || k == stopSequences) {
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
				return err
			}
		}

		if isNull(fields[k]) {
			fields[k] = v
		}
	}

	return nil
}

func applyOutputDefaults(wire ID, fields, defaults map[string]json.RawMessage, skipDefaultFormat, skipDefaultReasoning bool) error {
	switch wire {
	case AnthropicMessages:
		if err := applyAnthropicReasoning(fields, defaults, skipDefaultFormat); err != nil {
			return err
		}

		if isNull(fields[maxTokens]) {
			fields[maxTokens] = json.RawMessage(anthropicDefaultMaxTokens)
		}

		return nil
	case OpenAIChat, OpenAIResponses:
		if err := applyOpenAIReasoning(wire, fields, defaults, skipDefaultReasoning); err != nil {
			return err
		}

		return applyOpenAIFormat(wire, fields, defaults)
	}

	return nil
}

func RewriteSame(wire ID, e Envelope, defaults map[string]json.RawMessage) ([]byte, error) {
	orig := e.Fields
	e.Fields = maps.Clone(orig)

	if err := applyScalarDefaults(wire, e.Fields, defaults); err != nil {
		return nil, err
	}

	if err := applyOutputDefaults(wire, e.Fields, defaults, false, false); err != nil {
		return nil, err
	}

	if wire == AnthropicMessages || wire == OpenAIResponses {
		if err := ValidateRequest(wire, e); err != nil {
			return nil, err
		}
		// Validation accepts references only when null. Omit those SDK placeholders on the wire.
		for _, key := range nullableReferences {
			if _, ok := e.Fields[key]; ok {
				delete(e.Fields, key)
			}
		}
	}

	if wire == OpenAIResponses {
		if err := applyResponseDefaults(e.Fields); err != nil {
			return nil, err
		}
	}

	if (wire == OpenAIChat || wire == OpenAICompletions) && e.Stream && !e.ClientUsage {
		opts := map[string]json.RawMessage{}
		if v := e.Fields["stream_options"]; !isNull(v) {
			if err := json.Unmarshal(v, &opts); err != nil {
				return nil, err
			}
		}

		opts["include_usage"] = json.RawMessage("true")
		e.Fields["stream_options"], _ = MarshalNoEscape(opts)
	}

	changed := !rawMapsEqual(orig, e.Fields)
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

	return MarshalNoEscape(e.Fields)
}

func ValidateOpenAIChatN(e Envelope, defaults map[string]json.RawMessage) error {
	fields := maps.Clone(e.Fields)
	if err := applyScalarDefaults(OpenAIChat, fields, defaults); err != nil {
		return err
	}

	if isNull(fields["n"]) {
		return nil
	}

	return checkIntOption("n", fields["n"], 1)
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
func applyResponseDefaults(fields map[string]json.RawMessage) error {
	if isNull(fields["store"]) {
		fields["store"] = json.RawMessage("false")
	}

	if raw := fields["tools"]; !isNull(raw) {
		var tools []map[string]json.RawMessage
		if err := json.Unmarshal(raw, &tools); err != nil {
			return err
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
			fields["tools"], _ = MarshalNoEscape(tools)
		}
	}

	return nil
}
