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

// RequestContext carries shared state across a single gateway request lifecycle.
// Fields populate progressively by stage; plugins should only read fields at or
// after the stage that populates them.
type RequestContext struct {
	// Stage 1 — Ingress (populated before Plugin init and OnIngress):
	Request                                         *http.Request
	Config                                          *state.ConfigSnapshot
	ID                                              string
	Wire                                            protocol.ID
	RouteKey, Workspace, EndpointType, EndpointName string
	PathSuffix                                      string

	// Stage 2 — Request (populated after JSON/multipart inspection, before OnRequest):
	Model    string
	Envelope protocol.Envelope

	// Stage 3 — Upstream / Complete (populated during attempt/response, finalized before OnComplete):
	Consumer, Upstream, UpstreamModel      string
	ResponseModel, MessageID, FinishReason string
	Usage                                  *protocol.Usage
	AuditRequired                          bool
	AuditAI                                Record
	Status                                 int
	Err                                    error

	rewrite func(map[string]json.RawMessage) error
	cleanup []func()
}

// Defer schedules request-scoped cleanup in LIFO order before CompleteHook observers run.
func (rc *RequestContext) Defer(fn func()) { rc.cleanup = append(rc.cleanup, fn) }

type Attempt struct {
	Request          *RequestContext
	Target           AttemptTarget
	UpstreamProtocol protocol.ID
	// CanRetry allows another attempt after a retryable failure with a replayable body.
	CanRetry bool
	Number   int
	Err      error
}

type AttemptTarget struct{ URL string }

// Plugin creates a per-request hook instance implementing one or more hook interfaces
// below (or returns nil to opt out of this request).
//
// Request & plugin lifecycle (FIFO registration order unless noted):
//
//	Request (once per client request)
//	├── Plugin(rc)                 instantiate hooks (Stage 1 fields ready)
//	├── OnIngress(rc)              before body read (auth, admission, rate limit)
//	├── [inspect body]             extract Model / Envelope (Stage 2 fields ready)
//	├── OnRequest(rc)              after body inspection (model ACL, quota, rewrite)
//	├── Attempt #1..N (repeatable while uncommitted and CanRetry is true)
//	│   ├── OnAttemptStart(a)      before upstream round-trip (select target/wire/retry)
//	│   ├── [upstream round-trip]
//	│   ├── ResponseHook           (non-streaming managed JSON) inspect/mutate AI body before commit
//	│   ├── StreamHook             (streaming managed SSE) inspect/mutate events; commits on first emit
//	│   ├── OnAttemptResponse(a,r) commit gate right before writing HTTP status/headers to client
//	│   ├── [write body to client]
//	│   └── OnAttemptDone(a)       LIFO unwind for hooks whose OnAttemptStart succeeded
//	├── rc.Defer(...)              LIFO request-scoped resource cleanup (runs before OnComplete)
//	└── OnComplete(rc)             unconditional FIFO outcome observer (Stage 3 fields ready)
type Plugin func(*RequestContext) any

// IngressHook runs before reading the request body (Stage 1 fields ready).
type IngressHook interface {
	OnIngress(*RequestContext) error
}

// RequestHook runs after Model and Envelope are extracted (Stage 2 fields ready).
type RequestHook interface {
	OnRequest(*RequestContext) error
}

// CompleteHook observes the final outcome unconditionally (FIFO), even when an
// earlier stage rejected the request. Use rc.Defer (LIFO) for resource cleanup.
type CompleteHook interface {
	OnComplete(*RequestContext)
}

// AttemptHook wraps each upstream attempt. OnAttemptResponse is the commit gate
// right before writing HTTP headers; OnAttemptDone unwinds entered hooks in LIFO order.
type AttemptHook interface {
	OnAttemptStart(*Attempt) error
	OnAttemptResponse(*Attempt, *http.Response) error
	OnAttemptDone(*Attempt)
}

// ResponseHook inspects or mutates a decoded non-streaming managed AI response
// inside an attempt, before OnAttemptResponse commits HTTP headers.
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
