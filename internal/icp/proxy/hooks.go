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

type Record map[string]any

type UsageSink interface {
	Enqueue(Record) bool
	Drain(context.Context) error
}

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

// Defer schedules request-scoped cleanup in LIFO order before usage reporting.
func (ic *IngressContext) Defer(fn func()) {
	if fn != nil {
		ic.cleanup = append(ic.cleanup, fn)
	}
}

// RequestContext extends IngressContext with Stage 2 inspected request state before OnRequest.
// Model and Envelope are populated for managed JSON requests. Passthrough requests leave
// these fields empty.
type RequestContext struct {
	IngressContext
	Model    string
	Envelope protocol.Envelope
	// PromptInspected is set when a request policy reads the conversation.
	PromptInspected bool

	rewrite func(map[string]json.RawMessage) error
}

func runCleanup(fns []func()) {
	if n := len(fns); n > 0 {
		defer runCleanup(fns[:n-1])

		fns[n-1]()
	}
}

// Plugin creates a per-request hook instance implementing one or more hook interfaces
// below (or returns nil to opt out of this request). Every hook interface method runs
// in FIFO registration order; request-scoped resource cleanups use ic.Defer and
// unwind in LIFO order before usage reporting.
//
// Request & plugin lifecycle:
//
//	Request (once per client request)
//	├── Plugin(ic)                   FIFO: instantiate hooks (IngressContext ready)
//	├── OnIngress(ic)                FIFO: before body read (auth, admission, rate limit)
//	├── [inspect body]               managed JSON -> Model+Envelope; passthrough -> skipped
//	├── OnRequest(rc)                FIFO: after inspection when applicable; Stage 2 fields may be empty
//	├── [upstream round-trip]
//	│   ├── ResponseHook(rc, resp)   FIFO: inspect/mutate managed JSON before commit
//	│   ├── StreamHook(rc, ...)      FIFO: inspect/mutate managed SSE events before delivery
//	│   └── [write body to client]
//	├── ic.Defer(...)                LIFO: request-scoped cleanup, including on early rejection
//	└── UsageSink.Enqueue            Record managed requests when a sink is configured
type Plugin func(*IngressContext) any

// IngressHook runs before reading the request body (Stage 1 fields ready).
type IngressHook interface {
	OnIngress(*IngressContext) error
}

// RequestHook runs after request inspection when applicable. For passthrough requests
// Model and Envelope.Fields are empty.
type RequestHook interface {
	OnRequest(*RequestContext) error
}

// ResponseHook inspects or mutates a decoded non-streaming managed AI response before commit.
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
	RequestContext
	Upstream, UpstreamModel                string
	ResponseModel, MessageID, FinishReason string
	Usage                                  *protocol.Usage
	Status                                 int
	Unmetered                              bool

	downstream                   context.Context
	streamHooks                  []StreamHook
	responseHooks                []ResponseHook
	outputBytes                  int64
	usageFinal, streaming        bool
	clientCodec, upstreamCodec   protocol.Codec
	toolRefs                     map[string]protocol.ToolRef
	hooks                        []any
	observer                     protocol.Observer
	managed, committed, terminal bool
	requestBody, responseBody    []byte
	started                      time.Time
	traceLimit                   int
}

const defaultTraceBodyLimit = 2 << 20

// Trim only once, after the last chunk: a rune may span two upstream reads.
func traceText(b []byte, limit int) string {
	if limit > 0 && len(b) == limit {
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
	if x.traceLimit <= 0 {
		return
	}

	x.responseBody = append(x.responseBody, b[:min(len(b), x.traceLimit-len(x.responseBody))]...)
}

func (x *exchange) record() Record {
	trace := Record{
		"request_model": x.Model, "response_model": x.ResponseModel, "stream": x.Envelope.Stream,
		"finish_reason": x.FinishReason, "request_body": traceText(x.requestBody, x.traceLimit), "response_body": traceText(x.responseBody, x.traceLimit),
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
	case IngressHook, RequestHook, StreamHook, ResponseHook:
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
			if u.Completion != nil && *u.Completion > completion {
				completion = *u.Completion
			}

			u.Completion = &completion
			u.Total = *u.Prompt + *u.Completion
			x.Usage = &u
		}
	}

	runCleanup(x.cleanup)

	if (x.managed || x.AuditRequired) && !x.Unmetered && sink != nil {
		sink.Enqueue(x.record())
	}
}
