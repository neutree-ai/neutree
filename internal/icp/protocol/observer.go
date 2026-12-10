package protocol

import (
	"bytes"
	"encoding/json"
	"io"
)

type StreamOptions struct{ IncludeUsage bool }

// Observer extracts native response metadata without rewriting the wire payload.
type Observer interface {
	ObserveResponse([]byte) (Response, error)
	NewStreamObserver(StreamOptions) StreamObserver
}

type StreamObserver interface {
	// Push emits semantic events, then reports whether to relay this original frame.
	Push(Frame, func(Event) error) (forward bool, err error)
	Finish() error
}

const streamError = "error"
const responseFailed = "response.failed"

// RawJSONObserver reads provider metadata without imposing a content schema.
type RawJSONObserver struct{}
type openAIObserver ID

func Observers() map[ID]Observer {
	return map[ID]Observer{
		AnthropicMessages: wireCodec(AnthropicMessages), OpenAIResponses: wireCodec(OpenAIResponses),
		OpenAIChat: openAIObserver(OpenAIChat), OpenAICompletions: openAIObserver(OpenAICompletions),
		OpenAIEmbeddings: openAIObserver(OpenAIEmbeddings), OpenAIRerank: openAIObserver(OpenAIRerank),
	}
}

type nativeResult struct {
	ID, Model string
	Usage     *Usage
	Duration  *float64
}

func (m nativeResult) response() Response {
	if m.Duration != nil {
		if m.Usage == nil {
			m.Usage = &Usage{}
		}

		hasDuration := false

		for _, measure := range m.Usage.Measures {
			if measure.Metric == "audio_duration" {
				hasDuration = true
				break
			}
		}

		if !hasDuration {
			m.Usage.Measures = append(m.Usage.Measures, Measure{"audio_duration", "seconds", *m.Duration})
		}
	}

	return Response{ID: m.ID, Model: m.Model, Usage: m.Usage}
}

func (RawJSONObserver) ObserveResponse(b []byte) (Response, error) {
	var meta nativeResult
	if json.Unmarshal(b, &meta) != nil {
		return Response{}, nil
	}

	return meta.response(), nil
}

func (openAIObserver) ObserveResponse(b []byte) (Response, error) {
	var v struct {
		nativeResult
		Choices []struct {
			Finish  string `json:"finish_reason"`
			Message struct{ Content json.RawMessage }
		}
	}

	if json.Unmarshal(b, &v) != nil {
		return Response{}, nil
	}

	r := v.response()
	if len(v.Choices) > 0 {
		r.FinishReason = v.Choices[0].Finish
	}

	for _, c := range v.Choices {
		if len(c.Message.Content) > 0 {
			r.Blocks = append(r.Blocks, Block{Kind: "message", Data: c.Message.Content})
		}
	}

	return r, nil
}

func (RawJSONObserver) NewStreamObserver(opts StreamOptions) StreamObserver {
	return &nativeStream{}
}
func (o openAIObserver) NewStreamObserver(opts StreamOptions) StreamObserver {
	return &nativeStream{strictJSON: true, hideUsage: !opts.IncludeUsage && (ID(o) == OpenAIChat || ID(o) == OpenAICompletions)}
}

type nativeStream struct{ strictJSON, hideUsage, ended bool }

func (s *nativeStream) Push(f Frame, emit func(Event) error) (bool, error) {
	if !f.HasData {
		return true, nil
	}

	ev := Event{Kind: "chunk", Raw: f.Raw}
	var chunk struct {
		nativeResult
		Usage   json.RawMessage
		Choices []struct {
			Text  string
			Delta struct {
				Content, Refusal, Reasoning string
				ReasoningContent            string                                          `json:"reasoning_content"`
				ToolCalls                   []struct{ Function struct{ Arguments string } } `json:"tool_calls"`
			}
			Finish string `json:"finish_reason"`
		}
		Type  string
		Error json.RawMessage
	}
	hide := false

	switch {
	case f.Name == streamError || f.Name == responseFailed:
		ev.Kind = streamError
	case bytes.Equal(f.Data, []byte("[DONE]")):
		ev.Kind = "end"
	default:
		if err := json.Unmarshal(f.Data, &chunk); err != nil {
			if s.strictJSON && !json.Valid(f.Data) {
				return false, err
			}

			return true, emit(ev)
		}

		var hasOutput bool

		if hasValue(chunk.Usage) {
			var u Usage

			var err error

			hasOutput, err = u.decode(chunk.Usage)
			if err != nil {
				if s.strictJSON {
					return false, err
				}

				return true, emit(ev)
			}

			chunk.nativeResult.Usage = &u
		}

		ev.ID, ev.Model, ev.Usage = chunk.ID, chunk.Model, chunk.response().Usage
		if len(chunk.Choices) > 0 {
			ev.FinishReason = chunk.Choices[0].Finish
		}

		finished := len(chunk.Choices) == 0
		for _, c := range chunk.Choices {
			finished = finished || c.Finish != ""

			ev.GeneratedBytes += len(c.Text) + len(c.Delta.Content) + len(c.Delta.Refusal) + len(c.Delta.ReasoningContent) + len(c.Delta.Reasoning)
			for _, call := range c.Delta.ToolCalls {
				ev.GeneratedBytes += len(call.Function.Arguments)
			}
		}

		ev.UsageFinal = hasOutput && finished

		if chunk.Type == streamError || chunk.Type == responseFailed || hasValue(chunk.Error) {
			ev.Kind = streamError
		}

		hide = s.hideUsage && chunk.Choices != nil && len(chunk.Choices) == 0 && ev.Usage != nil && ev.Kind == "chunk"
	}

	s.ended = ev.Kind == streamError || ev.Kind == "end"

	return !hide, emit(ev)
}
func (s *nativeStream) Finish() error {
	if !s.ended {
		return io.ErrUnexpectedEOF
	}

	return nil
}

func hasValue(v json.RawMessage) bool { return len(v) != 0 && string(v) != "null" }
