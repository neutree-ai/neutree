package protocol

import "encoding/json"

type Block struct {
	Kind, Text, ID, Name string
	Data                 json.RawMessage
	Image                Image
	Opaque               Opaque
	Content              []Block // tool result content, including images
	IsError              bool
}

type Delta struct {
	Kind, Text, ID, Name string
	Data                 json.RawMessage
	Source               ID
	Signature            string
}

type Image struct {
	URL, MediaType, Data string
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

type Request struct {
	OutputFormat OutputFormat
	Reasoning    Reasoning
	Model        string
	Stream       bool
	Messages     []Message
	Tools        []Tool
	ToolChoice   string
	ToolName     string
	Parallel     *bool
	Params       map[string]json.RawMessage // canonical keys: temperature, top_p, max_tokens, stop
}

type Tool struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters,omitempty"`
	Strict      *bool           `json:"strict,omitempty"`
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
}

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

type Measure struct {
	Metric string  `json:"metric"`
	Unit   string  `json:"unit"`
	Value  float64 `json:"value"`
}

type Usage struct {
	Measures   []Measure `json:"measures,omitempty"`
	Prompt     int64     `json:"prompt_tokens"`
	Completion int64     `json:"completion_tokens"`
	Total      int64     `json:"total_tokens"`
	CacheRead  *int64    `json:"cache_read_tokens,omitempty"`
	CacheWrite *int64    `json:"cache_creation_tokens,omitempty"`
	Reasoning  *int64    `json:"reasoning_tokens,omitempty"`
	Cost       *float64  `json:"cost,omitempty"`
}

func ErrorFrame(id ID, sequence int, message string) []byte {
	return ErrorFrameWithCode(id, sequence, "upstream_error", message)
}

func ErrorFrameWithCode(id ID, sequence int, code, message string) []byte {
	var body any

	name := ""

	switch id {
	case AnthropicMessages:
		name = "event: error\n"
		body = map[string]any{"type": "error", "error": map[string]string{"type": "api_error", "message": message}}
	case OpenAIResponses:
		name = "event: error\n"
		body = map[string]any{"type": "error", "code": code, "message": message, "param": nil, "sequence_number": sequence}
	default:
		body = map[string]any{"error": map[string]string{"type": "server_error", "code": code, "message": message}}
	}

	b, _ := json.Marshal(body)

	return append(append([]byte(name+"data: "), b...), '\n', '\n')
}

// ErrorEnvelope renders a local rejection in the client's protocol.
func ErrorEnvelope(wire ID, status int, code, message string) []byte {
	detail := map[string]string{"code": code, "type": code, "message": message}
	body := map[string]any{"error": detail}

	if wire == AnthropicMessages {
		kind := "invalid_request_error"

		switch {
		case status == 401:
			kind = "authentication_error"
		case status == 403:
			kind = permissionError
		case status == 429:
			kind = "rate_limit_error"
		case status >= 500:
			kind = "api_error"
		}

		body["type"] = evError

		detail["type"] = kind
		if code != "unsupported_feature" {
			delete(detail, "code")
		}
	}

	b, _ := json.Marshal(body)

	return b
}
