package proxy

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"reflect"
	"slices"
	"time"

	"github.com/neutree-ai/neutree/internal/icp/protocol"
)

func (x *exchange) metadata(id, model, finish string, usage *protocol.Usage) {
	if id != "" {
		x.MessageID = id
	}

	if model != "" {
		x.ResponseModel = model
	}

	if finish != "" {
		x.FinishReason = finish
	}

	if usage != nil {
		value := *usage
		x.Usage = &value
	}
}

func (x *exchange) responseCodecs(transform bool, native protocol.Codec) (protocol.Codec, protocol.Codec) {
	if x.clientCodec != nil {
		return x.upstreamCodec, x.clientCodec
	}

	if transform {
		return protocol.Strict(native), native
	}

	return nil, nil
}

func (x *exchange) jsonResponse(body io.Reader, maxBytes int64, decode, encode protocol.Codec) ([]byte, bool, error) {
	raw, err := readBounded(body, maxBytes, http.StatusBadGateway, "upstream response body exceeds limit")
	if err != nil {
		return nil, false, err
	}

	var r protocol.Response
	var upErr *protocol.UpstreamError

	if decode != nil {
		r, err = decode.DecodeResponse(raw)
		if err != nil {
			if x.clientCodec == nil && errors.As(err, &upErr) && len(r.Blocks) == 0 {
				x.metadata(r.ID, r.Model, r.FinishReason, r.Usage)
				return raw, false, nil
			}

			failure := &HTTPError{Status: http.StatusBadGateway, Code: "upstream_error", Message: "upstream request failed"}
			if errors.As(err, &upErr) {
				failure.Message = cmp.Or(upErr.Message, failure.Message)

				if upErr.Code == protocol.ContextOverflow {
					failure.Status, failure.Code = http.StatusBadRequest, upErr.Code
				}
			}

			return nil, false, failure
		}
	} else {
		r, err = x.observer.ObserveResponse(raw)
		if err != nil && !errors.As(err, &upErr) {
			r, _ = (protocol.RawJSONObserver{}).ObserveResponse(raw)
		}
	}

	sameWireHooks := x.clientCodec == nil && len(x.responseHooks) > 0
	origBlocks := slices.Clone(r.Blocks)

	for _, hook := range x.responseHooks {
		if err := hook.OnCanonicalResponse(&x.RequestContext, &r); err != nil {
			return nil, false, err
		}
	}

	x.metadata(r.ID, r.Model, r.FinishReason, r.Usage)

	if encode != nil {
		if sameWireHooks && reflect.DeepEqual(origBlocks, r.Blocks) {
			return raw, false, nil
		}

		encoded, err := encode.EncodeResponse(r, protocol.EncodeOpts{ID: x.ID, Created: x.started.Unix(), Model: x.Model, ToolRefs: x.toolRefs})

		return encoded, true, err
	}

	return raw, false, nil
}

type streamChain []StreamHook

func (chain streamChain) push(rc *RequestContext, ev protocol.Event, sink func(protocol.Event) error) error {
	if len(chain) == 0 {
		return sink(ev)
	}

	return chain[0].OnStreamEvent(rc, &ev, func(next protocol.Event) error { return chain[1:].push(rc, next, sink) })
}

func (chain streamChain) finish(rc *RequestContext, sink func(protocol.Event) error) error {
	for i, hook := range chain {
		if err := hook.OnStreamEnd(rc, func(ev protocol.Event) error { return chain[i+1:].push(rc, ev, sink) }); err != nil {
			return err
		}
	}

	return nil
}

func (chain streamChain) flush(rc *RequestContext, sink func(protocol.Event) error) error {
	if len(chain) == 0 {
		return nil
	}

	if h, ok := chain[0].(StreamFlushHook); ok {
		if err := h.FlushStream(rc, func(ev protocol.Event) error { return chain[1:].push(rc, ev, sink) }); err != nil {
			return err
		}
	}

	return chain[1:].flush(rc, sink)
}

func (chain streamChain) configureFlush(rc *RequestContext, ioState *streamHeartbeat, sink func(protocol.Event) error) {
	var timed []StreamFlushHook

	for _, h := range chain {
		if t, ok := h.(StreamFlushHook); ok {
			timed = append(timed, t)
		}
	}

	if len(timed) > 0 {
		ioState.nextFlush = func() time.Time {
			var first time.Time

			for _, t := range timed {
				d := t.FlushDeadline()
				if !d.IsZero() && (first.IsZero() || d.Before(first)) {
					first = d
				}
			}

			return first
		}
		ioState.onFlush = func() error { return chain.flush(rc, sink) }
	}
}

func (x *exchange) streamResponse(w http.ResponseWriter, reader *protocol.FrameReader, cancel context.CancelCauseFunc,
	deliver func([]byte, bool) error, keepAlive time.Duration, native protocol.Codec,
) error {
	decode, encode := x.responseCodecs(len(x.streamHooks) > 0, native)
	var encoder protocol.StreamEncoder
	var decoder protocol.StreamDecoder
	var observer protocol.StreamObserver
	var finish func() error

	if decode != nil {
		decoder = decode.NewStreamDecoder()
		encoder = encode.NewStreamEncoder(protocol.EncodeOpts{ID: x.ID, Created: x.started.Unix(), Model: x.Model, IncludeUsage: x.Envelope.ClientUsage, ToolRefs: x.toolRefs})
		finish = decoder.Finish
	} else {
		observer = x.observer.NewStreamObserver(protocol.StreamOptions{IncludeUsage: x.Envelope.ClientUsage})
		finish = observer.Finish
	}

	var ioState streamHeartbeat
	sequence := 0
	write := func(f protocol.Frame) error {
		if err := deliver(f.Raw, true); err != nil {
			return err
		}

		x.outputBytes += int64(f.GeneratedBytes)

		if encoder != nil {
			sequence++
		}

		ioState.reset()

		return nil
	}
	sink := func(ev protocol.Event) error {
		if encoder != nil {
			return encoder.Push(ev, write)
		}

		frame, err := x.nativeFrame(ev)
		if err != nil {
			return err
		}

		return write(frame)
	}
	chain := streamChain(x.streamHooks)
	ioState = streamHeartbeat{interval: keepAlive}
	chain.configureFlush(&x.RequestContext, &ioState, sink)

	defer ioState.stop()

	route := func(ev protocol.Event) error {
		switch ev.Kind {
		case streamEnd:
			if err := chain.finish(&x.RequestContext, sink); err != nil {
				return err
			}
		case errorType:
			x.FinishReason = errorType
		default:
			return chain.push(&x.RequestContext, ev, sink)
		}

		if err := sink(ev); err != nil {
			return err
		}

		x.terminal = true

		ioState.stop()

		return nil
	}
	observe := func(ev protocol.Event) {
		x.metadata(ev.ID, ev.Model, ev.FinishReason, ev.Usage)
		x.usageFinal = x.usageFinal || ev.UsageFinal
	}
	var tail *time.Timer
	consume := func(f protocol.Frame) error {
		if x.terminal {
			return nil
		}

		if err := x.Request.Context().Err(); err != nil {
			return err
		}

		if !x.committed && !f.HasData {
			return nil
		}

		var err error

		if decoder != nil {
			err = decoder.Push(f, func(ev protocol.Event) error { observe(ev); return route(ev) })
		} else {
			raw := protocol.Event{Kind: "chunk", Raw: f.Raw}
			var forward bool

			forward, err = observer.Push(f, func(ev protocol.Event) error {
				observe(ev)
				n := raw.GeneratedBytes + ev.GeneratedBytes
				raw = ev
				raw.Raw = f.Raw
				raw.GeneratedBytes = n

				return nil
			})
			if err == nil && forward {
				err = route(raw)
				if err == nil {
					sequence = nextNativeSequence(x.Wire, f, sequence)
				}
			}
		}

		if x.terminal {
			tail = time.AfterFunc(100*time.Millisecond, func() { cancel(context.DeadlineExceeded) })
		}

		return err
	}

	err := ioState.scan(w, reader, cancel, consume)

	if tail != nil {
		tail.Stop()
		return nil
	}

	if err == io.EOF {
		err = finish()
		if err == nil {
			err = io.ErrUnexpectedEOF
		}
	}

	if err != nil && x.committed && !x.terminal && x.downstream.Err() == nil {
		x.FinishReason = errorType
		code, message := "upstream_error", "upstream stream interrupted"
		var terminal *HTTPError

		if errors.As(err, &terminal) && terminal.Terminal {
			code, message = terminal.Code, terminal.Message
		}

		_ = deliver(protocol.ErrorFrameWithCode(x.Wire, sequence, code, message), true)
	}

	return err
}

const streamEnd = "end"

func (x *exchange) nativeFrame(ev protocol.Event) (protocol.Frame, error) {
	// Native hooks own their frames and may change the emitted payload.
	// Count the emitted delta, including when a retained frame is replayed.
	if len(x.streamHooks) > 0 && ev.Kind != streamEnd && ev.Kind != errorType {
		frame, err := protocol.ParseFrame(ev.Raw)
		if err != nil {
			return protocol.Frame{}, err
		}

		ev.GeneratedBytes = 0

		_, err = x.observer.NewStreamObserver(protocol.StreamOptions{}).Push(frame, func(meta protocol.Event) error { ev.GeneratedBytes += meta.GeneratedBytes; return nil })
		if err != nil {
			return protocol.Frame{}, err
		}
	}

	return protocol.Frame{Raw: ev.Raw, GeneratedBytes: ev.GeneratedBytes}, nil
}

func nextNativeSequence(wire protocol.ID, f protocol.Frame, current int) int {
	if wire != protocol.OpenAIResponses || !f.HasData {
		return current
	}

	var frame struct {
		Sequence *int `json:"sequence_number"`
	}

	if json.Unmarshal(f.Data, &frame) == nil && frame.Sequence != nil {
		return *frame.Sequence + 1
	}

	return current
}
