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
				if _, ok := ai["statistics"]; !ok {
					t.Fatal(ai)
				}
				u := ai["statistics"].(Record)["usage"].(*protocol.Usage)
				if u.Prompt == nil || *u.Prompt != 1 || u.Completion == nil || *u.Completion != 2 || strings.Contains(ai["trace"].(Record)["response_body"].(string), ": ping") {
					t.Fatal(ai)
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
		name           string
		chunk          string
		wantPrompt     int64
		wantCompletion int64
	}{
		{
			name:           "reported larger than estimate",
			chunk:          `data: {"choices":[{"delta":{"content":"hi"}}],"usage":{"prompt_tokens":100,"completion_tokens":50,"total_tokens":150}}` + "\n\n",
			wantPrompt:     100,
			wantCompletion: 50,
		},
		{
			name:           "estimate larger than reported",
			chunk:          `data: {"choices":[{"delta":{"content":"` + strings.Repeat("a", 400) + `"}}],"usage":{"prompt_tokens":100,"completion_tokens":1,"total_tokens":101}}` + "\n\n",
			wantPrompt:     100,
			wantCompletion: 100,
		},
		{
			name:           "without usage falls back to estimate",
			chunk:          `data: {"choices":[{"delta":{"content":"hello"}}],"id":"1"}` + "\n\n",
			wantPrompt:     1,
			wantCompletion: 2,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			kong := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				w.Header().Set(internal+"Consumer-Id", "key")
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
				u := record["ai"].(Record)["statistics"].(Record)["usage"].(*protocol.Usage)
				if u.Prompt == nil || *u.Prompt != tc.wantPrompt || u.Completion == nil || *u.Completion != tc.wantCompletion || u.Total != tc.wantPrompt+tc.wantCompletion {
					t.Fatalf("usage=%+v want prompt=%d completion=%d", u, tc.wantPrompt, tc.wantCompletion)
				}
			case <-time.After(time.Second):
				t.Fatal("missing completion record")
			}
		})
	}
}
