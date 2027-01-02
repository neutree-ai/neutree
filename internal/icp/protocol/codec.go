package protocol

import (
	"encoding/json"
	"slices"
)

type Block struct {
	Kind, Text, ID, Name string
	Data                 json.RawMessage
	Image                Image
	Opaque               Opaque
	Content              []Block // tool result content, including images
	IsError              bool
	Tool                 ToolRef
}

type Delta struct {
	Kind, Text, ID, Name string
	Arguments            string
	Tool                 ToolRef
	Opaque               Opaque
}

type Image struct {
	URL, MediaType, Data, Detail string
}

func (i Image) DataURL() string {
	if i.Data == "" {
		return i.URL
	}

	return "data:" + i.MediaType + ";base64," + i.Data
}

type Opaque struct {
	Wire ID
	Data string
}

func (o Opaque) For(wire ID) (string, bool) {
	return o.Data, o.Wire == wire && o.Data != ""
}

type Message struct {
	Role   string
	Blocks []Block
}

type OutputFormat struct {
	Type        string          `json:"type,omitempty"`
	Name        string          `json:"name,omitempty"`
	Description string          `json:"description,omitempty"`
	Schema      json.RawMessage `json:"schema,omitempty"`
	Strict      *bool           `json:"strict,omitempty"`
}

// Dropped lists the names of client features a conversion left out. It never holds their values.
type Dropped []string

const (
	maxDropped     = 32
	maxDroppedName = 64
)

func (d *Dropped) add(feature string) {
	// Names of unknown fields come from the client, so bound what reaches the log.
	feature = feature[:min(len(feature), maxDroppedName)]
	if d != nil && len(*d) < maxDropped && !slices.Contains(*d, feature) {
		*d = append(*d, feature)
	}
}

type Request struct {
	Dropped      *Dropped
	OutputFormat OutputFormat
	Reasoning    Reasoning
	Model        string
	Stream       bool
	Messages     []Message
	Tools        []Tool
	ToolChoice   string
	ToolName     string
	Parallel     *bool
	Params       map[string]json.RawMessage // canonical keys: temperature, top_p, max_tokens, stop and openAIFields
}

type Tool struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters,omitempty"`
	Strict      *bool           `json:"strict,omitempty"`
	Client      ToolRef         `json:"-"`
}

type Response struct {
	ID, Model, FinishReason string
	Blocks                  []Block
	Usage                   *Usage
}

type Event struct {
	ID, Model, FinishReason string
	Kind                    string
	Index                   int
	Delta                   Delta
	Err                     string
	ErrCode                 string // a wireError kind
	Usage                   *Usage
	Raw                     []byte // Complete native SSE frame when no codec is selected.
	GeneratedBytes          int
	UsageFinal              bool // Upstream has reported complete token usage.
}

type EncodeOpts struct {
	Created      int64
	ID, Model    string
	IncludeUsage bool
	Defaults     map[string]json.RawMessage
	ToolRefs     map[string]ToolRef // from the converted request, to restore client tool calls
}

type wireCodec ID

type Codec interface {
	DecodeRequest(Envelope) (Request, error)
	EncodeRequest(Request, EncodeOpts) ([]byte, error)
	DecodeResponse([]byte) (Response, error)
	EncodeResponse(Response, EncodeOpts) ([]byte, error)
	NewStreamDecoder() StreamDecoder
	NewStreamEncoder(EncodeOpts) StreamEncoder
}

type StreamDecoder interface {
	Push(Frame, func(Event) error) error
	Finish() error
}

type StreamEncoder interface {
	Push(Event, func(Frame) error) error
}

type Usage struct {
	Prompt     *int64   `json:"prompt_tokens,omitempty"`
	Completion *int64   `json:"completion_tokens,omitempty"`
	Total      int64    `json:"total_tokens"`
	CacheRead  *int64   `json:"cache_read_tokens,omitempty"`
	CacheWrite *int64   `json:"cache_creation_tokens,omitempty"`
	Reasoning  *int64   `json:"reasoning_tokens,omitempty"`
	Cost       *float64 `json:"cost,omitempty"`
}

const upstreamError = "upstream_error"

func ErrorFrame(id ID, sequence int, message string) []byte {
	return ErrorFrameWithCode(id, sequence, upstreamError, message)
}

func ErrorFrameWithCode(id ID, sequence int, code, message string) []byte {
	if code == overloadedError && id != AnthropicMessages {
		code = upstreamError // only Messages defines this type
	}

	var body any

	name := ""

	switch id {
	case AnthropicMessages:
		name = "event: error\n"
		kind := "api_error"

		switch code {
		case ContextOverflow:
			kind, message = invalidRequest, anthropicOverflowMessage(message)
		case overloadedError:
			kind = overloadedError
		}

		body = map[string]any{"type": "error", "error": map[string]string{"type": kind, "message": message}}
	case OpenAIResponses:
		name = "event: error\n"
		event := map[string]any{"type": "error", "code": code, "message": message, "param": nil, "sequence_number": sequence}

		if code == ContextOverflow {
			// Codex ignores the documented top-level code and reads only a nested error object.
			event["error"] = map[string]string{"type": invalidRequest, "code": code, "message": message}
		}

		body = event
	default:
		kind := "server_error"
		if code == ContextOverflow {
			kind = invalidRequest
		}

		body = map[string]any{"error": map[string]string{"type": kind, "code": code, "message": message}}
	}

	b, _ := json.Marshal(body)

	return append(append([]byte(name+"data: "), b...), '\n', '\n')
}

// ErrorEnvelope renders a local rejection in the client's protocol.
func ErrorEnvelope(wire ID, status int, code, message string) []byte {
	if wire == AnthropicMessages && code == ContextOverflow {
		message = anthropicOverflowMessage(message)
	}

	detail := map[string]string{"code": code, "type": code, "message": message}
	body := map[string]any{"error": detail}

	if wire == AnthropicMessages {
		body["type"] = evError

		detail["type"] = httpErrorType(status, invalidRequest)
		if code != "unsupported_feature" {
			delete(detail, "code")
		}
	}

	b, _ := json.Marshal(body)

	return b
}
