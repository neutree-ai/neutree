package proxy

import (
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"time"
	"unicode/utf8"

	"github.com/neutree-ai/neutree/internal/icp/protocol"
	"github.com/neutree-ai/neutree/internal/icp/router"
	"github.com/neutree-ai/neutree/internal/icp/state"
)

type RequestContext struct {
	APIKey                                          *state.APIKey
	Request                                         *http.Request
	Config                                          *state.ConfigSnapshot
	Signals                                         router.RouteSignals
	Wire                                            protocol.ID
	Envelope                                        protocol.Envelope
	ID                                              string
	Model, ResponseModel, MessageID, FinishReason   string
	Consumer, Upstream, UpstreamModel               string
	RouteKey, Workspace, EndpointType, EndpointName string
	PathSuffix                                      string
	Usage                                           *protocol.Usage
	AuditRequired                                   bool
	AuditAI                                         Record
	rewrite                                         func(map[string]json.RawMessage) error
	cleanup                                         []func()
	Status                                          int
	Err                                             error
}

// Defer schedules request-scoped cleanup before completion observers run.
func (rc *RequestContext) Defer(fn func()) { rc.cleanup = append(rc.cleanup, fn) }

type Attempt struct {
	provider         *state.Upstream
	reserveRetry     func(string) bool
	model            string
	release          func()
	Request          *RequestContext
	Target           state.PodTarget
	UpstreamProtocol protocol.ID
	// CanRetry allows another attempt after a retryable failure with a replayable body.
	CanRetry bool
	Number   int
	Err      error
}

type Plugin func(*RequestContext) any

type IngressHook interface {
	OnIngress(*RequestContext) error
}

type RequestHook interface {
	OnRequest(*RequestContext) error
}

// CompleteHook observes the final outcome even when an earlier stage rejected the request.
type CompleteHook interface {
	OnComplete(*RequestContext)
}

type AttemptHook interface {
	OnAttemptStart(*Attempt) error
	OnAttemptResponse(*Attempt, *http.Response) error
	OnAttemptDone(*Attempt)
}

type ResponseHook interface {
	OnCanonicalResponse(*protocol.Response) error
}

// StreamHook emits synchronously in wire order. Flush a block's pending deltas
// before forwarding its close. OnStreamEnd flushes only on normal completion.
type StreamHook interface {
	OnStreamEvent(*protocol.Event, func(protocol.Event) error) error
	OnStreamEnd(func(protocol.Event) error) error
}

type StreamOpenHook interface {
	OnStreamOpen() (active bool, release func(), err error)
}

type StreamFlushHook interface {
	FlushDeadline() time.Time
	FlushStream(func(protocol.Event) error) error
}

type exchange struct {
	RequestContext
	downstream                   context.Context
	streamHooks                  []StreamHook
	responseHooks                []ResponseHook
	outputBytes                  int64
	usageFinal, streaming        bool
	clientCodec, upstreamCodec   protocol.Codec
	hooks                        []any
	observer                     protocol.Observer
	managed, committed, terminal bool
	requestBody, responseBody    []byte
	started                      time.Time
	replay                       []byte // original request bytes
	requestIR                    *protocol.Request
	encodedWire                  protocol.ID
	encodedModel                 string
	encodedBody                  []byte
}

func (x *exchange) resetResponse(consumer string) {
	x.Consumer, x.Upstream, x.UpstreamModel = consumer, "", ""
	x.MessageID, x.ResponseModel, x.FinishReason = "", "", ""
	x.Usage, x.clientCodec, x.upstreamCodec = nil, nil, nil
	x.usageFinal, x.terminal, x.streaming = false, false, false
	x.outputBytes, x.responseBody = 0, nil
}

const traceLimit = 2 << 20

// Trim only once, after the last chunk: a rune may span two upstream reads.
func traceText(b []byte) string {
	if len(b) == traceLimit {
		i := len(b) - 1
		for i > len(b)-utf8.UTFMax && !utf8.RuneStart(b[i]) {
			i--
		}

		if !utf8.FullRune(b[i:]) {
			b = b[:i]
		}
	}

	return string(b)
}

func (x *exchange) captureResponse(b []byte) {
	x.responseBody = append(x.responseBody, b[:min(len(b), traceLimit-len(x.responseBody))]...)
}

func (x *exchange) record() Record {
	trace := Record{
		"request_model": x.Model, "response_model": x.ResponseModel, "stream": x.Envelope.Stream,
		"finish_reason": x.FinishReason, "request_body": traceText(x.requestBody), "response_body": traceText(x.responseBody),
		"upstream": x.Upstream, "upstream_model": x.UpstreamModel,
	}

	ai := maps.Clone(x.AuditAI)
	if ai == nil {
		ai = Record{}
	}

	delete(ai, "trace")
	delete(ai, "statistics")
	ai["trace"] = trace

	if x.Status == 200 && x.Consumer != "" && x.Usage != nil && x.Usage.Total > 0 {
		ai["statistics"] = Record{
			"meta":  Record{"request_model": x.Model, "response_model": x.ResponseModel, "message_id": x.MessageID},
			"usage": x.Usage,
		}
	}

	return Record{
		"request":    Record{"id": x.ID, "uri": traceURI(x.Request.URL), "headers": Record{"user-agent": x.Request.UserAgent()}},
		"started_at": x.started.UnixMilli(), "latencies": Record{"request": time.Since(x.started).Milliseconds()},
		"consumer": Record{"custom_id": x.Consumer}, "response": Record{"status": x.Status}, "ai": ai,
	}
}

func (x *exchange) appendHook(value any) error {
	if value == nil {
		return nil
	}

	if hooks, ok := value.([]any); ok {
		var firstErr error

		for _, hook := range hooks {
			if hook == nil {
				continue
			}

			var err error
			if _, nested := hook.([]any); nested {
				err = &HTTPError{Status: 500, Code: "invalid_plugin", Message: "nested plugin hook list"}
			} else {
				err = x.appendHookValue(hook)
			}

			if firstErr == nil {
				firstErr = err
			}
		}

		return firstErr
	}

	return x.appendHookValue(value)
}

func (x *exchange) appendHookValue(h any) error {
	switch h.(type) {
	case IngressHook, RequestHook, AttemptHook, StreamHook, ResponseHook, CompleteHook:
		x.hooks = append(x.hooks, h)
		if stream, ok := h.(StreamHook); ok {
			x.streamHooks = append(x.streamHooks, stream)
		}

		if response, ok := h.(ResponseHook); ok {
			x.responseHooks = append(x.responseHooks, response)
		}

		return nil
	default:
		return &HTTPError{Status: 500, Code: "invalid_plugin", Message: "plugin implements no gateway hook"}
	}
}

func (x *exchange) initHooks(plugins []Plugin) error {
	var firstErr error

	for _, newHook := range plugins {
		if newHook == nil {
			continue
		}

		if err := x.appendHook(newHook(&x.RequestContext)); err != nil && firstErr == nil {
			firstErr = err
		}
	}

	return firstErr
}

func (x *exchange) runIngress() error {
	for _, h := range x.hooks {
		if hook, ok := h.(IngressHook); ok {
			if err := hook.OnIngress(&x.RequestContext); err != nil {
				return err
			}
		}
	}

	return nil
}

func (x *exchange) complete(sink UsageSink) {
	if x.streaming && !x.usageFinal && (!x.terminal || x.FinishReason == errorType) {
		if x.outputBytes == 0 {
			x.Usage = nil
		} else {
			var u protocol.Usage
			if x.Usage != nil {
				u = *x.Usage
			}

			if u.Prompt == 0 {
				u.Prompt = (x.Envelope.PromptBytes() + 3) / 4
			}

			u.Completion = (x.outputBytes + 3) / 4
			u.Total = u.Prompt + u.Completion
			x.Usage = &u
		}
	}

	for i := len(x.cleanup) - 1; i >= 0; i-- {
		x.cleanup[i]()
	}

	for _, h := range x.hooks {
		if hook, ok := h.(CompleteHook); ok {
			hook.OnComplete(&x.RequestContext)
		}
	}

	if (x.managed || x.AuditRequired) && sink != nil {
		sink.Enqueue(x.record())
	}
}
