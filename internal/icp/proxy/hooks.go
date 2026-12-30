package proxy

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"os"
	"time"
	"unicode/utf8"

	"github.com/neutree-ai/neutree/internal/icp/protocol"
	"github.com/neutree-ai/neutree/internal/icp/state"
)

type Record map[string]any

const (
	providerErrorSignal   = "provider_error"
	providerFinalSource   = "provider_final"
	providerPartialSource = "provider_partial"
)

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

type RecordedUsage struct {
	Prompt     *int64   `json:"prompt_tokens,omitempty"`
	Completion *int64   `json:"completion_tokens,omitempty"`
	Total      *int64   `json:"total_tokens,omitempty"`
	CacheRead  *int64   `json:"cache_read_tokens,omitempty"`
	CacheWrite *int64   `json:"cache_creation_tokens,omitempty"`
	Reasoning  *int64   `json:"reasoning_tokens,omitempty"`
	Cost       *float64 `json:"cost,omitempty"`
}

type EstimatedUsage struct {
	Prompt     int64 `json:"prompt_tokens"`
	Completion int64 `json:"completion_tokens"`
	Total      int64 `json:"total_tokens"`
}

type exchange struct {
	RequestContext
	Upstream, UpstreamModel                string
	ResponseModel, MessageID, FinishReason string
	ProviderRequestID                      string
	Usage                                  *protocol.Usage
	Status                                 int
	Unmetered                              bool

	downstream                        context.Context
	downstreamErr, streamErr, hookErr error
	termSignal                        string
	streamHooks                       []StreamHook
	responseHooks                     []ResponseHook
	outputBytes                       int64
	usageFinal, streaming             bool
	connectErr, streamCompleted       bool
	clientCodec, upstreamCodec        protocol.Codec
	hooks                             []any
	observer                          protocol.Observer
	managed, committed, terminal      bool
	requestBody, responseBody         []byte
	started                           time.Time
	traceLimit                        int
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

func countTokens(n *int64) int64 {
	if n == nil || *n <= 0 {
		return 0
	}

	return *n
}

func (x *exchange) classifyStream() (string, string) {
	if !x.streaming && !x.Envelope.Stream {
		return "", ""
	}

	if x.streamCompleted {
		return "completed", x.termSignal
	}

	if x.downstreamErr != nil {
		return "downstream_interrupted", "downstream_write_error"
	}

	if x.downstream.Err() != nil || x.Status == 499 {
		return "downstream_interrupted", "downstream_cancelled"
	}

	if !x.committed {
		if x.Status >= 400 && x.Status < 500 {
			return "", ""
		}

		if x.Status == http.StatusGatewayTimeout || errors.Is(x.Request.Context().Err(), context.DeadlineExceeded) {
			return "gateway_failed", "upstream_timeout"
		}

		if x.hookErr != nil || (x.streaming && !x.connectErr) {
			return "gateway_failed", "gateway_error"
		}

		if x.Status >= 500 || x.connectErr {
			return "gateway_failed", "connect_error"
		}

		return "", ""
	}

	if !x.streaming {
		if x.Status >= 500 {
			return "gateway_failed", "connect_error"
		}

		return "", ""
	}

	if x.termSignal == providerErrorSignal {
		return "upstream_incomplete", providerErrorSignal
	}

	if x.hookErr != nil {
		return "gateway_failed", "gateway_error"
	}

	if errors.Is(x.streamErr, context.DeadlineExceeded) || os.IsTimeout(x.streamErr) || errors.Is(x.Request.Context().Err(), context.DeadlineExceeded) {
		return "upstream_incomplete", "upstream_timeout"
	}

	if x.streamErr != nil {
		return "upstream_incomplete", "upstream_eof"
	}

	return "incomplete_unknown", "unknown"
}

type usageResolution struct {
	traceSource  string
	ledgerSource string
	exact        *RecordedUsage
	estimated    *EstimatedUsage
	ledgerAmount *int64
}

func hasReportedUsage(u *protocol.Usage) bool {
	return u != nil && (u.Prompt != nil || u.Completion != nil || u.Total > 0 ||
		u.CacheRead != nil || u.CacheWrite != nil || u.Reasoning != nil || u.Cost != nil)
}

func (x *exchange) classifyUsage() usageResolution {
	var res usageResolution

	if x.Unmetered || x.Status != http.StatusOK {
		return res
	}

	if x.streaming && !x.usageFinal && x.outputBytes > 0 {
		estPrompt := (x.Envelope.PromptBytes() + 3) / 4
		estComp := (x.outputBytes + 3) / 4
		res.estimated = &EstimatedUsage{
			Prompt:     estPrompt,
			Completion: estComp,
			Total:      estPrompt + estComp,
		}
	}

	if (!x.streaming && hasReportedUsage(x.Usage)) || (x.streaming && x.usageFinal && hasReportedUsage(x.Usage)) {
		total := x.Usage.Total
		res.exact = &RecordedUsage{
			Prompt:     x.Usage.Prompt,
			Completion: x.Usage.Completion,
			Total:      &total,
			CacheRead:  x.Usage.CacheRead,
			CacheWrite: x.Usage.CacheWrite,
			Reasoning:  x.Usage.Reasoning,
			Cost:       x.Usage.Cost,
		}
		res.traceSource = providerFinalSource

		if total > 0 || (x.Usage.Cost != nil && *x.Usage.Cost > 0) {
			res.ledgerSource = providerFinalSource
			res.ledgerAmount = &total
		}

		return res
	}

	if x.streaming && !x.usageFinal && x.Usage != nil {
		var prompt, completion *int64

		if x.Usage.Prompt != nil && *x.Usage.Prompt > 0 {
			v := *x.Usage.Prompt
			prompt = &v
		}

		if x.Usage.Completion != nil && *x.Usage.Completion > 0 {
			v := *x.Usage.Completion
			completion = &v
		}

		if prompt != nil || completion != nil || (x.Usage.Cost != nil && *x.Usage.Cost > 0) {
			var reasoning *int64
			if completion != nil {
				reasoning = x.Usage.Reasoning
			}

			lowerBound := countTokens(prompt) + countTokens(completion)
			res.exact = &RecordedUsage{
				Prompt:     prompt,
				Completion: completion,
				CacheRead:  x.Usage.CacheRead,
				CacheWrite: x.Usage.CacheWrite,
				Reasoning:  reasoning,
				Cost:       x.Usage.Cost,
			}
			res.traceSource = providerPartialSource
			res.ledgerSource = providerPartialSource
			res.ledgerAmount = &lowerBound

			return res
		}
	}

	if res.estimated != nil {
		res.traceSource = "gateway_estimate"
		if x.Wire != "" {
			res.ledgerSource = "unsettled"
		}

		return res
	}

	if x.Wire != "" {
		res.traceSource = "unsettled"
		res.ledgerSource = "unsettled"
	}

	return res
}

func (x *exchange) record() Record {
	streamState, termSignal := x.classifyStream()
	usage := x.classifyUsage()

	trace := Record{
		"request_model": x.Model, "response_model": x.ResponseModel, "stream": x.Envelope.Stream,
		"finish_reason": x.FinishReason, "stream_state": streamState, "termination_signal": termSignal,
		"usage_source": usage.traceSource, "message_id": x.MessageID, "provider_request_id": x.ProviderRequestID,
		"request_body": traceText(x.requestBody, x.traceLimit), "response_body": traceText(x.responseBody, x.traceLimit),
		"upstream": x.Upstream, "upstream_model": x.UpstreamModel,
	}

	if usage.exact != nil {
		trace["usage"] = usage.exact
	}

	if usage.estimated != nil {
		trace["estimated_usage"] = usage.estimated
	}

	ai := maps.Clone(x.AuditAI)
	if ai == nil {
		ai = Record{}
	}

	delete(ai, "trace")
	delete(ai, "statistics")
	ai["trace"] = trace

	if x.Status == http.StatusOK && x.Consumer != "" && !x.Unmetered && usage.ledgerSource != "" {
		stats := Record{
			"metered":      true,
			"usage_amount": usage.ledgerAmount,
			"usage_source": usage.ledgerSource,
			"meta": Record{
				"request_model":       x.Model,
				"response_model":      x.ResponseModel,
				"message_id":          x.MessageID,
				"provider_request_id": x.ProviderRequestID,
				"stream_state":        streamState,
			},
		}

		if usage.exact != nil {
			stats["usage"] = usage.exact
		}

		ai["statistics"] = stats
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
	runCleanup(x.cleanup)

	if (x.managed || x.AuditRequired) && !x.Unmetered && sink != nil {
		sink.Enqueue(x.record())
	}
}
