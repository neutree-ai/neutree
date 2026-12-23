package proxy

import (
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"time"
	"unicode/utf8"

	"github.com/neutree-ai/neutree/internal/icp/protocol"
	"github.com/neutree-ai/neutree/internal/icp/state"
)

// IngressContext carries Stage 1 ingress state populated before Plugin init and OnIngress.
type IngressContext struct {
	Request                                         *http.Request
	Config                                          *state.ConfigSnapshot
	ID                                              string
	Wire                                            protocol.ID
	RouteKey, Workspace, EndpointType, EndpointName string
	PathSuffix                                      string
	Consumer                                        string
	AuditRequired                                   bool
	AuditAI                                         Record

	cleanup []func()
}

// Defer schedules request-scoped cleanup in LIFO order before CompleteHook observers run.
func (ic *IngressContext) Defer(fn func()) {
	if fn != nil {
		ic.cleanup = append(ic.cleanup, fn)
	}
}

// RequestContext extends IngressContext with Stage 2 inspected request state before OnRequest.
// Model is set for managed JSON and multipart requests; Envelope is set only for managed
// JSON (Envelope.Fields is nil for multipart and passthrough).
type RequestContext struct {
	IngressContext
	Model    string
	Envelope protocol.Envelope

	rewrite func(map[string]json.RawMessage) error
}

// CompleteContext extends RequestContext with Stage 3 final outcome metadata before OnComplete.
// Upstream metadata and Usage remain empty if the request is rejected before receiving an
// upstream response.
type CompleteContext struct {
	RequestContext
	Upstream, UpstreamModel                string
	ResponseModel, MessageID, FinishReason string
	Usage                                  *protocol.Usage
	Status                                 int
	Err                                    error
}

type Attempt struct {
	Request          *RequestContext
	Target           AttemptTarget
	UpstreamProtocol protocol.ID
	// CanRetry allows another attempt after a retryable failure with a replayable body.
	CanRetry bool
	Number   int
	Err      error

	cleanup []func()
}

// Defer schedules attempt-scoped cleanup in LIFO order when the attempt finishes.
func (a *Attempt) Defer(fn func()) {
	if fn != nil {
		a.cleanup = append(a.cleanup, fn)
	}
}

func (a *Attempt) finish(err error) {
	a.Err = err
	runCleanup(a.cleanup)
}

func runCleanup(fns []func()) {
	if n := len(fns); n > 0 {
		defer runCleanup(fns[:n-1])

		fns[n-1]()
	}
}

type AttemptTarget struct{ URL string }

// Plugin creates a per-request hook instance implementing one or more hook interfaces
// below (or returns nil to opt out of this request). Every hook interface method runs
// in FIFO registration order; paired resource cleanups use ic.Defer (request-scoped)
// or a.Defer (attempt-scoped) and unwind in LIFO order.
//
// Request & plugin lifecycle:
//
//	Request (once per client request)
//	├── Plugin(ic)                   FIFO: instantiate hooks (IngressContext ready)
//	├── OnIngress(ic)                FIFO: before body read (auth, admission, rate limit)
//	├── [inspect body]               managed JSON -> Model+Envelope; multipart -> Model; passthrough -> skipped
//	├── OnRequest(rc)                FIFO: after inspection when applicable; Stage 2 fields may be empty
//	├── Attempt #1..N (repeatable while uncommitted and CanRetry is true)
//	│   ├── OnAttemptStart(a)        FIFO: before upstream round-trip (select target/wire/retry, a.Defer)
//	│   ├── [upstream round-trip]
//	│   ├── ResponseHook(rc, resp)   FIFO: (non-streaming managed JSON) inspect/mutate AI body before commit
//	│   ├── StreamHook(rc, ...)      FIFO: (streaming managed SSE) inspect/mutate events; commits on first emit
//	│   ├── OnAttemptResponse(a, r)  FIFO: commit gate right before writing HTTP status/headers to client
//	│   ├── [write body to client]
//	│   └── a.Defer(...)             LIFO: attempt-scoped cleanup (a.Err populated before callbacks run)
//	├── ic.Defer(...)                LIFO: request-scoped resource cleanup (runs before OnComplete)
//	└── OnComplete(cc)               FIFO: unconditional outcome observer (upstream metadata empty on early reject)
type Plugin func(*IngressContext) any

// IngressHook runs before reading the request body (Stage 1 fields ready).
type IngressHook interface {
	OnIngress(*IngressContext) error
}

// RequestHook runs after request inspection when applicable. For passthrough
// requests Model is empty; for multipart and passthrough Envelope.Fields is nil.
type RequestHook interface {
	OnRequest(*RequestContext) error
}

// CompleteHook observes the final outcome unconditionally (FIFO), even when an
// earlier stage rejected the request. Use ic.Defer (LIFO) for resource cleanup.
type CompleteHook interface {
	OnComplete(*CompleteContext)
}

// AttemptHook wraps each upstream attempt in FIFO order. OnAttemptResponse is the commit
// gate right before writing HTTP headers; register attempt-scoped unwind via a.Defer (LIFO).
type AttemptHook interface {
	OnAttemptStart(*Attempt) error
	OnAttemptResponse(*Attempt, *http.Response) error
}

// ResponseHook inspects or mutates a decoded non-streaming managed AI response
// inside an attempt, before OnAttemptResponse commits HTTP headers.
type ResponseHook interface {
	OnCanonicalResponse(*RequestContext, *protocol.Response) error
}

// StreamHook emits synchronously in wire order. Flush a block's pending deltas
// before forwarding its close. OnStreamEnd flushes only on normal completion.
type StreamHook interface {
	OnStreamEvent(*RequestContext, *protocol.Event, func(protocol.Event) error) error
	OnStreamEnd(*RequestContext, func(protocol.Event) error) error
}

type StreamOpenHook interface {
	OnStreamOpen(*RequestContext) (active bool, release func(), err error)
}

type StreamFlushHook interface {
	FlushDeadline() time.Time
	FlushStream(*RequestContext, func(protocol.Event) error) error
}

type exchange struct {
	CompleteContext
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

		if err := x.appendHook(newHook(&x.IngressContext)); err != nil && firstErr == nil {
			firstErr = err
		}
	}

	return firstErr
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

			if u.Prompt == nil || *u.Prompt == 0 {
				prompt := (x.Envelope.PromptBytes() + 3) / 4
				u.Prompt = &prompt
			}

			completion := (x.outputBytes + 3) / 4
			u.Completion = &completion
			u.Total = *u.Prompt + *u.Completion
			x.Usage = &u
		}
	}

	runCleanup(x.cleanup)

	for _, h := range x.hooks {
		if hook, ok := h.(CompleteHook); ok {
			hook.OnComplete(&x.CompleteContext)
		}
	}

	if (x.managed || x.AuditRequired) && sink != nil {
		sink.Enqueue(x.record())
	}
}
