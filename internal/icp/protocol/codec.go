package protocol

import "encoding/json"

type Block struct {
	Kind, Text, ID, Name, Signature string
	Data                            json.RawMessage
}

type Message struct {
	Role   string
	Blocks []Block
}

type Request struct {
	Model    string
	Stream   bool
	Messages []Message
	Tools    []json.RawMessage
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
	Block                   Block
	Usage                   *Usage
	Raw                     []byte // Complete native SSE frame when no codec is selected.
	GeneratedBytes          int
	UsageFinal              bool // Upstream has reported complete token usage.
}

type EncodeOpts struct {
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

func (u *Usage) UnmarshalJSON(b []byte) error {
	_, err := u.decode(b)
	return err
}

func (u *Usage) decode(b []byte) (hasOutput bool, err error) {
	type wire Usage
	var v struct {
		wire
		ReportedCompletion *int64 `json:"completion_tokens"`
		Type               string
		Input              *int64 `json:"input_tokens"`
		Output             *int64 `json:"output_tokens"`
		Seconds            *float64
		ImageCount         *int64 `json:"image_count"`
		PromptDetails      struct {
			Cached   *int64 `json:"cached_tokens"`
			Creation *int64 `json:"cache_creation_tokens"`
			Write    *int64 `json:"cache_write_tokens"`
		} `json:"prompt_tokens_details"`
		CompletionDetails struct {
			Reasoning *int64 `json:"reasoning_tokens"`
		} `json:"completion_tokens_details"`
	}

	if err := json.Unmarshal(b, &v); err != nil {
		return false, err
	}

	*u = Usage(v.wire)
	hasOutput = v.Output != nil || v.ReportedCompletion != nil || (v.Input == nil && u.Prompt == 0 && u.Total > 0)

	if v.ReportedCompletion != nil {
		u.Completion = *v.ReportedCompletion
	}

	if v.Input != nil {
		u.Prompt = *v.Input
	}

	if v.Output != nil {
		u.Completion = *v.Output
	}

	if v.Type == "duration" && v.Seconds != nil {
		u.Measures = append(u.Measures, Measure{"audio_duration", "seconds", *v.Seconds})
	}

	if v.ImageCount != nil {
		u.Measures = append(u.Measures, Measure{"image_count", "images", float64(*v.ImageCount)})
	}

	if v.PromptDetails.Cached != nil {
		u.CacheRead = v.PromptDetails.Cached
	}

	if v.PromptDetails.Creation != nil {
		u.CacheWrite = v.PromptDetails.Creation
	}

	if v.PromptDetails.Write != nil {
		u.CacheWrite = v.PromptDetails.Write
	}

	if v.CompletionDetails.Reasoning != nil {
		u.Reasoning = v.CompletionDetails.Reasoning
	}

	if u.Total == 0 {
		u.Total = u.Prompt + u.Completion
	}

	return hasOutput, nil
}

func ErrorFrame(id ID, sequence int, message string) []byte {
	var body any

	name := ""

	switch id {
	case AnthropicMessages:
		name = "event: error\n"
		body = map[string]any{"type": "error", "error": map[string]string{"type": "api_error", "message": message}}
	case OpenAIResponses:
		name = "event: error\n"
		body = map[string]any{"type": "error", "code": "upstream_error", "message": message, "param": nil, "sequence_number": sequence}
	default:
		body = map[string]any{"error": map[string]string{"type": "server_error", "code": "upstream_error", "message": message}}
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
			kind = "permission_error"
		case status == 429:
			kind = "rate_limit_error"
		case status >= 500:
			kind = "api_error"
		}

		body["type"] = "error"
		detail["type"] = kind
		delete(detail, "code")
	}

	b, _ := json.Marshal(body)

	return b
}
