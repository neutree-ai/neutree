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
	Usage     json.RawMessage
	Duration  *float64
}

func (m nativeResult) response(u *Usage) Response {
	if m.Duration != nil {
		if u == nil {
			u = &Usage{}
		}

		hasDuration := false

		for _, measure := range u.Measures {
			if measure.Metric == "audio_duration" {
				hasDuration = true
				break
			}
		}

		if !hasDuration {
			u.Measures = append(u.Measures, Measure{"audio_duration", "seconds", *m.Duration})
		}
	}

	return Response{ID: m.ID, Model: m.Model, Usage: u}
}

func (m nativeResult) decodeResponse() (Response, bool) {
	u, _, err := decodeUsage(OpenAIChat, m.Usage, nil)
	if err != nil {
		return Response{}, false
	}

	return m.response(u), true
}

func (RawJSONObserver) ObserveResponse(b []byte) (Response, error) {
	var meta nativeResult
	if json.Unmarshal(b, &meta) != nil {
		return Response{}, nil
	}

	r, ok := meta.decodeResponse()
	if !ok {
		return Response{}, nil
	}

	return r, nil
}

func (openAIObserver) ObserveResponse(b []byte) (Response, error) {
	var v struct {
		nativeResult
		Choices []struct {
			Finish string `json:"finish_reason"`
		}
	}

	if json.Unmarshal(b, &v) != nil {
		return Response{}, nil
	}

	r, ok := v.decodeResponse()
	if !ok {
		return Response{}, nil
	}

	if len(v.Choices) > 0 {
		r.FinishReason = v.Choices[0].Finish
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

		var u *Usage
		var hasOutput bool

		if !isNull(chunk.Usage) {
			var err error

			u, hasOutput, err = decodeUsage(OpenAIChat, chunk.Usage, nil)
			if err != nil {
				if s.strictJSON {
					return false, err
				}

				return true, emit(ev)
			}
		}

		ev.ID, ev.Model, ev.Usage = chunk.ID, chunk.Model, chunk.response(u).Usage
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

		if chunk.Type == streamError || chunk.Type == responseFailed || !isNull(chunk.Error) {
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
