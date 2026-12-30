package proxy

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/neutree-ai/neutree/internal/icp/protocol"
	"github.com/neutree-ai/neutree/internal/icp/state"
)

type windowHook struct {
	pending []protocol.Event
}

func TestStreamHeartbeatStopDisarmsFutureResets(t *testing.T) {
	h := streamHeartbeat{
		interval:  time.Second,
		nextFlush: func() time.Time { return time.Now() },
		onFlush:   func() error { return nil },
	}
	h.reset()
	h.resetFlush()
	h.stop()
	h.reset()
	h.resetFlush()
	if h.interval != 0 || h.nextFlush != nil || h.onFlush != nil || h.tick != nil || h.flushTick != nil {
		t.Fatalf("heartbeat remained armed after stop: %+v", h)
	}
}

func (h *windowHook) OnStreamEvent(rc *RequestContext, ev *protocol.Event, emit func(protocol.Event) error) error {
	h.pending = append(h.pending, *ev)
	if len(h.pending) == 2 {
		return h.OnStreamEnd(rc, emit)
	}
	return nil
}

func (h *windowHook) OnStreamEnd(_ *RequestContext, emit func(protocol.Event) error) error {
	for _, ev := range h.pending {
		ev.Raw = bytes.ReplaceAll(ev.Raw, []byte("original"), []byte("edited"))
		if err := emit(ev); err != nil {
			return err
		}
	}
	h.pending = nil
	return nil
}

type editHook struct{}

func (editHook) OnCanonicalResponse(_ *RequestContext, r *protocol.Response) error {
	r.Blocks[0].Text = "edited"
	return nil
}
func (editHook) OnStreamEvent(_ *RequestContext, ev *protocol.Event, emit func(protocol.Event) error) error {
	ev.Delta.Text = "edited"
	return emit(*ev)
}
func (editHook) OnStreamEnd(*RequestContext, func(protocol.Event) error) error { return nil }

type textCodec struct{ protocol.Codec }

func (textCodec) DecodeResponse(b []byte) (protocol.Response, error) {
	return protocol.Response{Blocks: []protocol.Block{{Text: string(b)}}}, nil
}
func (textCodec) EncodeResponse(r protocol.Response, _ protocol.EncodeOpts) ([]byte, error) {
	return []byte(r.Blocks[0].Text), nil
}
func (textCodec) NewStreamDecoder() protocol.StreamDecoder                    { return textCodec{} }
func (textCodec) NewStreamEncoder(protocol.EncodeOpts) protocol.StreamEncoder { return textEncoder{} }
func (textCodec) Push(f protocol.Frame, emit func(protocol.Event) error) error {
	if string(f.Data) == "[DONE]" {
		return emit(protocol.Event{Kind: "end"})
	}
	return emit(protocol.Event{Kind: "block", Delta: protocol.Delta{Text: string(f.Data)}})
}
func (textCodec) Finish() error { return nil }

type textEncoder struct{}

func (textEncoder) Push(ev protocol.Event, emit func(protocol.Frame) error) error {
	if ev.Kind == "end" {
		return emit(protocol.Frame{Raw: []byte("data: [DONE]\n\n")})
	}
	return emit(protocol.Frame{Raw: []byte("data: " + ev.Delta.Text + "\n\n"), GeneratedBytes: len(ev.Delta.Text)})
}

type responseHookFunc func(*RequestContext, *protocol.Response) error

func (f responseHookFunc) OnCanonicalResponse(rc *RequestContext, r *protocol.Response) error {
	return f(rc, r)
}

func TestResponseTransforms(t *testing.T) {
	const frame = "id: 1\ndata: {\"choices\":[{\"text\":\"original\"}]}\n\n"
	const end = "data: [DONE]\n\n"
	const native = "{ \"model\": \"original\" }"
	var observed string
	observe := responseHookFunc(func(_ *RequestContext, r *protocol.Response) error {
		observed, r.Model = r.Model, "edited"
		return nil
	})
	for _, tc := range []struct {
		name, media, body, want string
		hook                    any
		codec                   bool
	}{
		{"native json", "application/json", native, native, nil, true},
		{"edited json", "application/json", native, "edited", editHook{}, true},
		{"observed json without codec", "application/json", native, native, observe, false},
		{"native stream", "text/event-stream", frame + end, frame + end, nil, true},
		{"encoded stream", "text/event-stream", frame + end, "data: edited\n\n" + end, editHook{}, true},
		{"native window", "text/event-stream", strings.Repeat(frame, 3) + end, strings.Repeat(strings.ReplaceAll(frame, "original", "edited"), 3) + end, &windowHook{}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			kong := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != chatPath {
					t.Error(r.URL.Path)
				}
				w.Header().Set("Content-Type", tc.media)
				io.WriteString(w, tc.body)
			}))
			defer kong.Close()
			s := appFor(t, kong.URL)
			if tc.codec {
				s.Codecs[protocol.OpenAIChat] = textCodec{}
			} else {
				delete(s.Codecs, protocol.OpenAIChat)
			}
			s.Plugins = []Plugin{func(*IngressContext) any { return tc.hook }}
			rec := httptest.NewRecorder()
			s.ServeHTTP(rec, post(chatPath, `{"model":"m","stream":true}`))
			if rec.Code != 200 || rec.Body.String() != tc.want {
				t.Fatal(rec.Code, rec.Body.String())
			}
		})
	}
	if observed != "original" {
		t.Errorf("native response hook observed model %q", observed)
	}
}

func TestSameWireResponseHookPreservesRawAndRejectsChatMultipleChoices(t *testing.T) {
	const body = `{"id":"upstream-id","created":123,"model":"m","system_fingerprint":"fp","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"},{"index":1,"message":{"role":"assistant","content":"also ok"},"finish_reason":"stop"}],"logprobs":{"custom":true}}`
	var calls atomic.Int32
	kong := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Length", fmt.Sprintf("%d", len(body)))
		_, _ = io.WriteString(w, body)
	}))
	defer kong.Close()

	withoutHook := appFor(t, kong.URL)
	rec := httptest.NewRecorder()
	withoutHook.ServeHTTP(rec, post(chatPath, `{"model":"m","n":2}`))
	if rec.Code != http.StatusOK || rec.Body.String() != body || rec.Header().Get("Content-Length") != fmt.Sprintf("%d", len(body)) {
		t.Fatalf("no-hook response: status=%d body=%q headers=%v", rec.Code, rec.Body.String(), rec.Header())
	}

	withHook := appFor(t, kong.URL)
	withHook.Plugins = []Plugin{func(*IngressContext) any {
		return responseHookFunc(func(*RequestContext, *protocol.Response) error { return nil })
	}}
	rec = httptest.NewRecorder()
	withHook.ServeHTTP(rec, post(chatPath, `{"model":"m","n":2}`))
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), `"code":"unsupported_feature"`) {
		t.Fatalf("hooked n=2 response: status=%d body=%q", rec.Code, rec.Body.String())
	}
	if calls.Load() != 1 {
		t.Fatalf("hooked request reached upstream, calls=%d", calls.Load())
	}
}

func TestStreamDeadlines(t *testing.T) {
	const delta = "data: {\"choices\":[{\"text\":\"hello\"}]}\n\n"
	for _, mode := range []string{"total before data", "total after data", "client cancel"} {
		t.Run(mode, func(t *testing.T) {
			kong := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				w.Header().Set(internal+"Consumer-Id", "key")
				io.WriteString(w, ": upstream ping\n\n")
				if mode == "total after data" || mode == "client cancel" {
					io.WriteString(w, delta)
				}
				w.(http.Flusher).Flush()
				<-r.Context().Done()
			}))
			defer kong.Close()
			s := appFor(t, kong.URL)
			s.Options.KeepAlive = 10 * time.Millisecond
			s.Options.Total = 250 * time.Millisecond
			sink := make(recordSink, 1)
			s.Sink = sink
			front := httptest.NewServer(s)
			defer front.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			req, _ := http.NewRequestWithContext(ctx, "POST", front.URL+chatPath, strings.NewReader(`{"model":"m","stream":true,"prompt":"hi"}`))
			req.Header.Set("Content-Type", "application/json")
			resp, err := front.Client().Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			if mode == "total before data" {
				if resp.StatusCode != 504 {
					t.Fatal(resp.Status)
				}
				rec := <-sink
				trace := rec["ai"].(Record)["trace"].(Record)
				if trace["stream_state"] != "gateway_failed" || trace["termination_signal"] != "upstream_timeout" {
					t.Fatalf("unexpected pre-commit timeout trace: %+v", trace)
				}
				if _, ok := rec["ai"].(Record)["statistics"]; ok {
					t.Fatalf("pre-commit 504 must not emit usage statistics: %+v", rec["ai"])
				}
				return
			}
			br := bufio.NewReader(resp.Body)
			for _, want := range []string{delta, ": ping\n\n"} {
				one, _ := br.ReadString('\n')
				two, _ := br.ReadString('\n')
				if one+two != want {
					t.Fatal(one, two)
				}
			}
			if mode == "client cancel" {
				cancel()
			} else {
				rest, err := io.ReadAll(br)
				if err != nil || !bytes.Contains(rest, []byte("upstream_error")) {
					t.Fatal(string(rest), err)
				}
			}
			select {
			case rec := <-sink:
				ai := rec["ai"].(Record)
				trace := ai["trace"].(Record)
				if strings.Contains(trace["response_body"].(string), ": ping") {
					t.Fatal(ai)
				}
				est, ok := trace["estimated_usage"].(*EstimatedUsage)
				if !ok || est.Prompt != 1 || est.Completion != 2 || est.Total != 3 || trace["usage_source"] != "gateway_estimate" || trace["usage"] != nil {
					t.Fatalf("expected isolated gateway estimate on trace, got %+v", trace)
				}
				wantState := "upstream_incomplete"
				if mode == "client cancel" {
					wantState = "downstream_interrupted"
				}
				if trace["stream_state"] != wantState {
					t.Fatalf("stream_state=%v want %s (trace=%+v)", trace["stream_state"], wantState, trace)
				}
				stats, ok := ai["statistics"].(Record)
				if !ok || stats["usage_source"] != "unsettled" || stats["usage_amount"] != (*int64)(nil) || stats["usage"] != nil {
					t.Fatalf("expected unsettled ledger record without estimated tokens, got %+v", ai)
				}
			case <-time.After(time.Second):
				t.Fatal("missing completion")
			}
		})
	}
}

func TestDelayedHeaderAndFirstSSEData(t *testing.T) {
	const delta = "data: {\"choices\":[{\"text\":\"hello\"}]}\n\n"
	const end = "data: [DONE]\n\n"

	kong := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(30 * time.Millisecond)
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		io.WriteString(w, ": upstream ping\n\n")
		w.(http.Flusher).Flush()
		time.Sleep(30 * time.Millisecond)
		io.WriteString(w, delta+end)
		w.(http.Flusher).Flush()
	}))
	defer kong.Close()

	s := appFor(t, kong.URL)
	s.Options.KeepAlive = 10 * time.Millisecond
	front := httptest.NewServer(s)
	defer front.Close()

	resp, err := front.Client().Post(front.URL+chatPath, "application/json", strings.NewReader(`{"model":"m","stream":true}`))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK || string(body) != delta+end {
		t.Fatalf("unexpected response: status=%d body=%q", resp.StatusCode, string(body))
	}
}

func TestInterruptedUsageKeepsReported(t *testing.T) {
	for _, tc := range []struct {
		name              string
		chunk             string
		wantTraceSource   string
		wantLedgerSource  string
		wantExactPrompt   *int64
		wantExactComp     *int64
		wantLedgerAmount  *int64
		wantEstPrompt     int64
		wantEstCompletion int64
		wantMessageID     string
	}{
		{
			name:              "partial provider usage preserved without estimate overwrite",
			chunk:             `data: {"choices":[{"delta":{"content":"hi"}}],"usage":{"prompt_tokens":100,"completion_tokens":50,"total_tokens":150}}` + "\n\n",
			wantTraceSource:   "provider_partial",
			wantLedgerSource:  "provider_partial",
			wantExactPrompt:   i64(100),
			wantExactComp:     i64(50),
			wantLedgerAmount:  i64(150),
			wantEstPrompt:     1,
			wantEstCompletion: 1,
		},
		{
			name:              "larger estimate stays in estimated_usage and never overwrites partial provider usage",
			chunk:             `data: {"choices":[{"delta":{"content":"` + strings.Repeat("a", 400) + `"}}],"usage":{"prompt_tokens":100,"completion_tokens":1,"total_tokens":101}}` + "\n\n",
			wantTraceSource:   "provider_partial",
			wantLedgerSource:  "provider_partial",
			wantExactPrompt:   i64(100),
			wantExactComp:     i64(1),
			wantLedgerAmount:  i64(101),
			wantEstPrompt:     1,
			wantEstCompletion: 100,
		},
		{
			name:              "without provider usage records gateway_estimate on trace and unsettled in ledger",
			chunk:             `data: {"choices":[{"delta":{"content":"hello"}}],"id":"gen-1"}` + "\n\n",
			wantTraceSource:   "gateway_estimate",
			wantLedgerSource:  "unsettled",
			wantEstPrompt:     1,
			wantEstCompletion: 2,
			wantMessageID:     "gen-1",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			kong := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				w.Header().Set(internal+"Consumer-Id", "key")
				w.Header().Set("X-Request-Id", "prov-req-99")
				io.WriteString(w, tc.chunk)
				w.(http.Flusher).Flush()
			}))
			defer kong.Close()

			s := appFor(t, kong.URL)
			logs := make(recordSink, 1)
			s.Sink = logs

			rec := httptest.NewRecorder()
			s.ServeHTTP(rec, post(chatPath, `{"model":"m","stream":true,"prompt":"hi"}`))

			select {
			case record := <-logs:
				ai := record["ai"].(Record)
				trace := ai["trace"].(Record)
				if trace["stream_state"] != "upstream_incomplete" || trace["termination_signal"] != "upstream_eof" {
					t.Fatalf("unexpected stream state: %+v", trace)
				}
				if trace["usage_source"] != tc.wantTraceSource || trace["provider_request_id"] != "prov-req-99" || trace["message_id"] != tc.wantMessageID {
					t.Fatalf("unexpected trace metadata: %+v", trace)
				}
				est := trace["estimated_usage"].(*EstimatedUsage)
				if est.Prompt != tc.wantEstPrompt || est.Completion != tc.wantEstCompletion || est.Total != tc.wantEstPrompt+tc.wantEstCompletion {
					t.Fatalf("estimated=%+v", est)
				}
				stats := ai["statistics"].(Record)
				if stats["usage_source"] != tc.wantLedgerSource {
					t.Fatalf("ledger usage_source=%v want %s", stats["usage_source"], tc.wantLedgerSource)
				}
				gotAmt := stats["usage_amount"].(*int64)
				if (gotAmt == nil) != (tc.wantLedgerAmount == nil) || (gotAmt != nil && *gotAmt != *tc.wantLedgerAmount) {
					t.Fatalf("ledger usage_amount=%v want %v", gotAmt, tc.wantLedgerAmount)
				}
				if tc.wantExactPrompt == nil {
					if trace["usage"] != nil || stats["usage"] != nil {
						t.Fatalf("expected nil exact usage, got trace=%v stats=%v", trace["usage"], stats["usage"])
					}
				} else {
					u := stats["usage"].(*RecordedUsage)
					if u.Prompt == nil || *u.Prompt != *tc.wantExactPrompt || u.Completion == nil || *u.Completion != *tc.wantExactComp || u.Total != nil {
						t.Fatalf("exact usage=%+v", u)
					}
				}
			case <-time.After(time.Second):
				t.Fatal("missing completion record")
			}
		})
	}
}

func i64(v int64) *int64 { return &v }

type failingStreamWriter struct {
	header  http.Header
	status  int
	writes  int
	failAt  int
	written bytes.Buffer
}

func (w *failingStreamWriter) Header() http.Header {
	if w.header == nil {
		w.header = make(http.Header)
	}
	return w.header
}

func (w *failingStreamWriter) WriteHeader(code int) { w.status = code }

func (w *failingStreamWriter) Write(b []byte) (int, error) {
	w.writes++
	if w.writes >= w.failAt {
		return 0, io.ErrClosedPipe
	}
	return w.written.Write(b)
}

func (w *failingStreamWriter) Flush() {}

func TestStreamOutcomesAndWriteErrors(t *testing.T) {
	t.Run("downstream write failure suppresses synthetic error frame", func(t *testing.T) {
		kong := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.Header().Set(internal+"Consumer-Id", "key")
			io.WriteString(w, "data: {\"id\":\"chat-1\",\"choices\":[{\"delta\":{\"content\":\"first\"}}]}\n\n")
			io.WriteString(w, "data: {\"id\":\"chat-1\",\"choices\":[{\"delta\":{\"content\":\"second\"}}]}\n\n")
			w.(http.Flusher).Flush()
		}))
		defer kong.Close()

		s := appFor(t, kong.URL)
		logs := make(recordSink, 1)
		s.Sink = logs

		fw := &failingStreamWriter{failAt: 2}
		s.ServeHTTP(fw, post(chatPath, `{"model":"m","stream":true,"prompt":"hi"}`))

		if strings.Contains(fw.written.String(), "upstream_error") {
			t.Fatalf("wrote synthetic error frame to broken downstream: %s", fw.written.String())
		}
		record := <-logs
		trace := record["ai"].(Record)["trace"].(Record)
		if trace["stream_state"] != "downstream_interrupted" || trace["termination_signal"] != "downstream_write_error" {
			t.Fatalf("unexpected trace state: %+v", trace)
		}
	})

	for _, tc := range []struct {
		name, path, proto, frames string
		status                    int
		streamReq                 bool
		wantState, wantSignal     string
		wantTraceUsage            string
		wantLedgerUsage           string
	}{
		{
			name: "openai completed", path: chatPath, proto: "openai.chat", streamReq: true, status: 200,
			frames:    "data: {\"id\":\"c1\",\"choices\":[{\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\ndata: {\"choices\":[],\"usage\":{\"prompt_tokens\":4,\"completion_tokens\":2,\"total_tokens\":6}}\n\ndata: [DONE]\n\n",
			wantState: "completed", wantSignal: "done",
			wantTraceUsage: "provider_final", wantLedgerUsage: "provider_final",
		},
		{
			name: "responses incomplete is protocol completed", path: "/workspace/ws/endpoint/ep/v1/responses", proto: "openai.responses", streamReq: true, status: 200,
			frames:    "data: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_1\",\"model\":\"m\"}}\n\ndata: {\"type\":\"response.incomplete\",\"response\":{\"incomplete_details\":{\"reason\":\"max_output_tokens\"},\"usage\":{\"input_tokens\":5,\"output_tokens\":10}}}\n\n",
			wantState: "completed", wantSignal: "response_incomplete",
			wantTraceUsage: "provider_final", wantLedgerUsage: "provider_final",
		},
		{
			name: "upstream sse error event", path: chatPath, proto: "openai.chat", streamReq: true, status: 200,
			frames:    "data: {\"error\":{\"message\":\"rate_limit_midstream\"}}\n\n",
			wantState: "upstream_incomplete", wantSignal: "provider_error",
			wantTraceUsage: "unsettled", wantLedgerUsage: "unsettled",
		},
		{
			name: "zero output interrupted stream is unsettled", path: chatPath, proto: "openai.chat", streamReq: true, status: 200,
			frames:    "data: {\"id\":\"c0\",\"choices\":[{\"delta\":{\"role\":\"assistant\"}}]}\n\n",
			wantState: "upstream_incomplete", wantSignal: "upstream_eof",
			wantTraceUsage: "unsettled", wantLedgerUsage: "unsettled",
		},
		{
			name: "non-streaming text 200 without usage is unsettled", path: chatPath, proto: "openai.chat", streamReq: false, status: 200,
			frames:    `{"id":"ns-1","choices":[{"message":{"role":"assistant","content":"hi"},"finish_reason":"stop"}]}`,
			wantState: "", wantSignal: "",
			wantTraceUsage: "unsettled", wantLedgerUsage: "unsettled",
		},
		{
			name: "pre-commit 400 rejection keeps empty stream_state and no ledger", path: chatPath, proto: "openai.chat", streamReq: true, status: 400,
			frames:    `{"error":{"message":"bad prompt"}}`,
			wantState: "", wantSignal: "",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			kong := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set(internal+"Consumer-Id", "key")
				w.Header().Set("Request-Id", "req_provider_42")
				if tc.streamReq && tc.status == 200 {
					w.Header().Set("Content-Type", "text/event-stream")
				} else {
					w.Header().Set("Content-Type", "application/json")
				}
				w.WriteHeader(tc.status)
				io.WriteString(w, tc.frames)
			}))
			defer kong.Close()

			s := appFor(t, kong.URL)
			_ = s.Store.Apply(state.RouteUpsertEvent("/workspace/ws/endpoint/ep", state.Route{SupportedProtocols: []string{tc.proto}}))
			logs := make(recordSink, 1)
			s.Sink = logs

			rec := httptest.NewRecorder()
			s.ServeHTTP(rec, post(tc.path, fmt.Sprintf(`{"model":"m","stream":%t,"input":"hi","messages":[{"role":"user","content":"hi"}]}`, tc.streamReq)))

			record := <-logs
			ai := record["ai"].(Record)
			trace := ai["trace"].(Record)
			if trace["stream_state"] != tc.wantState || trace["termination_signal"] != tc.wantSignal || trace["usage_source"] != tc.wantTraceUsage {
				t.Fatalf("trace=%+v", trace)
			}
			if trace["provider_request_id"] != "req_provider_42" {
				t.Fatalf("provider_request_id=%v", trace["provider_request_id"])
			}
			stats, hasStats := ai["statistics"].(Record)
			if hasStats != (tc.wantLedgerUsage != "") {
				t.Fatalf("hasStats=%v want=%v ai=%+v", hasStats, tc.wantLedgerUsage != "", ai)
			}
			if hasStats && stats["usage_source"] != tc.wantLedgerUsage {
				t.Fatalf("stats=%+v", stats)
			}
		})
	}
}
