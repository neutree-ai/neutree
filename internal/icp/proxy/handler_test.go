package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/neutree-ai/neutree/internal/icp/protocol"
	"github.com/neutree-ai/neutree/internal/icp/state"
)

func appFor(t *testing.T, url string, flags ...string) *Server {
	t.Helper()
	o, err := ParseOptions(flags)
	if err != nil {
		t.Fatal(err)
	}
	cfg := &state.Store{}
	if err = cfg.Apply(state.ConfigReplaceEvent(state.ConfigSnapshot{Kong: url})); err != nil {
		t.Fatal(err)
	}
	app := NewServer(o, cfg)
	t.Cleanup(app.transport.CloseIdleConnections)
	return app
}

const chatPath = "/workspace/ws/endpoint/ep/v1/chat/completions"

func post(path, body string) *http.Request {
	r := httptest.NewRequest("POST", path, strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	return r
}

func TestFrontOwnsMeteringAndIdentity(t *testing.T) {
	for _, tc := range []struct {
		path        string
		status      int
		clientUsage bool
	}{
		{chatPath, 200, false}, {chatPath, 429, false},
		{"/workspace/ws/endpoint/ep/v1/completions", 200, false},
		{"/workspace/ws/endpoint/ep/v1/completions", 200, true},
	} {
		status := tc.status
		t.Run(fmt.Sprint(tc.path, "/", status, "/", tc.clientUsage), func(t *testing.T) {
			var calls atomic.Int32
			kong := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				if r.Header.Get(internal+"Model") != "client-model" || r.Header.Get("kong_apikey") != "" || r.URL.RawQuery != "keep=1" {
					t.Error("incorrect outbound auth or routing dimensions")
				}
				if r.Header.Get("Authorization") != "Bearer client" {
					t.Error("lost client credentials")
				}
				var env struct {
					StreamOptions struct {
						Include bool `json:"include_usage"`
					} `json:"stream_options"`
				}
				if err := json.NewDecoder(r.Body).Decode(&env); err != nil || !env.StreamOptions.Include {
					t.Error("missing upstream usage request", err)
				}
				w.Header().Set(internal+"Consumer-Id", "consumer")
				w.Header().Set(internal+"Selected-Upstream", "selected")
				w.Header().Set("Content-Type", "text/event-stream")
				w.WriteHeader(status)
				if status == 200 {
					io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\ndata: {\"choices\":[],\"usage\":{\"prompt_tokens\":12,\"completion_tokens\":3,\"total_tokens\":15}}\n\ndata: [DONE]\n\n")
				}
			}))
			defer kong.Close()
			records := make(chan map[string]any, 1)
			vector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var rec map[string]any
				if err := json.NewDecoder(r.Body).Decode(&rec); err != nil {
					t.Error(err)
				}
				records <- rec
			}))
			defer vector.Close()
			app := appFor(t, kong.URL)
			app.Sink = NewVectorSink(vector.URL, 2, 0, 0, 0)
			payload := `{"model":"client-model","stream":true}`
			if tc.clientUsage {
				payload = `{"model":"client-model","stream":true,"stream_options":{"include_usage":true}}`
			}
			req := post(tc.path+"?kong_apikey=bad&keep=1", payload)
			req.Header.Set("kong_apikey", "bad")
			req.Header.Set(internal+"Model", "spoof")
			req.Header.Set("Authorization", "Bearer client")
			rec := httptest.NewRecorder()
			app.ServeHTTP(rec, req)
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			if err := app.Sink.Drain(ctx); err != nil {
				t.Fatal(err)
			}
			if rec.Code != status || calls.Load() != 1 || rec.Header().Get(internal+"Consumer-Id") != "" {
				t.Fatal(rec.Code, calls.Load(), rec.Header())
			}
			if status == 200 && (strings.Contains(rec.Body.String(), "prompt_tokens") != tc.clientUsage || !strings.Contains(rec.Body.String(), "[DONE]")) {
				t.Fatal(rec.Body.String())
			}
			select {
			case r := <-records:
				ai := r["ai"].(map[string]any)
				u, ok := ai["statistics"]
				if ok != (status == 200) {
					t.Fatal(ai)
				}
				if ok && u.(map[string]any)["usage"].(map[string]any)["total_tokens"] != float64(15) {
					t.Fatal(u)
				}
				if r["consumer"].(map[string]any)["custom_id"] != "consumer" || r["request"].(map[string]any)["uri"] != tc.path+"?keep=1" {
					t.Fatal(r)
				}
			case <-ctx.Done():
				t.Fatal("missing Vector record")
			}
		})
	}
}

func TestZeroUsageEmitsTraceOnly(t *testing.T) {
	x := exchange{
		RequestContext: RequestContext{IngressContext: IngressContext{Request: httptest.NewRequest("GET", "/", nil), Consumer: "consumer"}},
		Status:         200,
		Usage:          &protocol.Usage{},
	}
	ai := x.record()["ai"].(Record)
	if _, ok := ai["statistics"]; ok || ai["trace"] == nil {
		t.Fatal(ai)
	}
}

func TestUnmeteredResponseSkipsTrace(t *testing.T) {
	kong := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set(internal+"Unmetered", "1")
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"id":"response","choices":[]}`)
	}))
	defer kong.Close()

	s := appFor(t, kong.URL)
	sink := make(recordSink, 1)
	s.Sink = sink
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, post(chatPath, `{"model":"m"}`))

	if rec.Code != http.StatusOK {
		t.Fatalf("unexpected status %d: %s", rec.Code, rec.Body.String())
	}
	select {
	case record := <-sink:
		t.Fatalf("unmetered request produced a trace: %#v", record)
	default:
	}
}

func TestFrontSSETerminalDrainsConnection(t *testing.T) {
	const done = "data: [DONE]\n\n"
	peers := make(chan string, 3)
	kong := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		peers <- r.RemoteAddr
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, done)
		w.(http.Flusher).Flush()
		if r.URL.Query().Has("hang") {
			<-r.Context().Done()
		} else {
			// Deliver the chunked terminator in a later read than the SSE terminator.
			time.Sleep(10 * time.Millisecond)
		}
	}))
	defer kong.Close()
	app := appFor(t, kong.URL)
	for i, query := range []string{"", "", "?hang=1"} {
		rec := httptest.NewRecorder()
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		app.ServeHTTP(rec, post(chatPath+query, `{"model":"m","stream":true}`).WithContext(ctx))
		err := ctx.Err()
		cancel()
		if err != nil || rec.Code != 200 || rec.Body.String() != done {
			t.Fatalf("request %d: %v, %d, %q", i, err, rec.Code, rec.Body.String())
		}
	}
	first, second := <-peers, <-peers
	if first != second {
		t.Fatalf("normal streams used different upstream connections: %s, %s", first, second)
	}
}

func TestFrontInterruptedFrame(t *testing.T) {
	const delta = "data: {\"choices\":[{\"delta\":{\"content\":\"answer\"}}]}\n\n"
	const interim = `data: {"choices":[{"delta":{"content":"answer"}}],"usage":{"prompt_tokens":%d,"completion_tokens":0,"total_tokens":%d}}` + "\n\n"
	const auth = "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":12,\"completion_tokens\":3,\"total_tokens\":15}}\n\n"
	for _, tc := range []struct {
		name, visible, hidden          string
		status                         int
		wantState, wantTraceSource     string
		wantLedgerSource               string
		wantExactPrompt, wantExactComp *int64
		wantLedgerAmount               *int64
		wantEstComp                    int64
	}{
		{"comment", "", ":live\n\n", 502, "gateway_failed", "", "", nil, nil, nil, 0},
		{"partial", delta, "", 200, "upstream_incomplete", "gateway_estimate", "unsettled", nil, nil, nil, 2},
		{"reported prompt", delta, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":11}}\n\n", 200, "upstream_incomplete", "provider_partial", "provider_partial", i64(11), nil, i64(11), 2},
		{"interim usage", fmt.Sprintf(interim, 11, 11), "", 200, "upstream_incomplete", "provider_partial", "provider_partial", i64(11), nil, i64(11), 2},
		{"interim zeros", fmt.Sprintf(interim, 0, 0), "", 200, "upstream_incomplete", "gateway_estimate", "unsettled", nil, nil, nil, 2},
		{"authoritative", delta, auth, 200, "upstream_incomplete", "provider_final", "provider_final", i64(12), i64(3), i64(15), 0},
		{"withheld", "", delta, 502, "gateway_failed", "", "", nil, nil, nil, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			kong := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				w.Header().Set(internal+"Consumer-Id", "key")
				io.WriteString(w, tc.visible+tc.hidden+"data: incomplete")
			}))
			defer kong.Close()
			rec := httptest.NewRecorder()
			s := appFor(t, kong.URL)
			if tc.name == "withheld" {
				delete(s.Codecs, protocol.OpenAIChat) // Exercise the native frame window.
				s.Plugins = []Plugin{func(*IngressContext) any { return &windowHook{} }}
			}
			records := make(recordSink, 1)
			s.Sink = records
			s.ServeHTTP(rec, post(chatPath, `{"model":"m","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
			ai := (<-records)["ai"].(Record)
			trace := ai["trace"].(Record)
			if rec.Code != tc.status || trace["stream_state"] != tc.wantState || trace["usage_source"] != tc.wantTraceSource {
				t.Fatalf("code=%d trace=%+v", rec.Code, trace)
			}
			stats, ok := ai["statistics"].(Record)
			if ok != (tc.wantLedgerSource != "") {
				t.Fatal(rec.Code, ai)
			}
			if ok {
				want := tc.visible + string(protocol.ErrorFrame(protocol.OpenAIChat, 0, "upstream stream interrupted"))
				if rec.Body.String() != want || stats["usage_source"] != tc.wantLedgerSource {
					t.Fatalf("stats=%+v body=%q want=%q", stats, rec.Body.String(), want)
				}
				amt := stats["usage_amount"].(*int64)
				if (amt == nil) != (tc.wantLedgerAmount == nil) || (amt != nil && *amt != *tc.wantLedgerAmount) {
					t.Fatalf("usage_amount=%v want %v", amt, tc.wantLedgerAmount)
				}
				if tc.wantExactPrompt != nil {
					u := stats["usage"].(*RecordedUsage)
					if u.Prompt == nil || *u.Prompt != *tc.wantExactPrompt {
						t.Fatalf("exact prompt=%+v", u)
					}
					if (u.Completion == nil) != (tc.wantExactComp == nil) || (u.Completion != nil && *u.Completion != *tc.wantExactComp) {
						t.Fatalf("exact completion=%+v", u)
					}
				} else if stats["usage"] != nil {
					t.Fatalf("unexpected exact usage on unsettled record: %+v", stats["usage"])
				}
			}
			if tc.wantEstComp > 0 {
				est := trace["estimated_usage"].(*EstimatedUsage)
				if est.Completion != tc.wantEstComp {
					t.Fatalf("estimated=%+v", est)
				}
			}
		})
	}
}

type recordSink chan Record

func (s recordSink) Enqueue(r Record) bool       { s <- r; return true }
func (s recordSink) Drain(context.Context) error { return nil }

func TestProxyResponseRequestID(t *testing.T) {
	for _, tc := range []struct {
		media, body string
		stream      bool
	}{
		{"application/json", `{"choices":[]}`, false},
		{"text/event-stream", "data: {\"choices\":[]}\n\ndata: [DONE]\n\n", true},
	} {
		t.Run(tc.media, func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Add("X-Request-Id", "upstream-1")
				w.Header().Add("X-Request-Id", "upstream-2")
				w.Header().Set("request-id", "vendor-id")
				w.Header().Set("Content-Type", tc.media)
				io.WriteString(w, tc.body)
			}))
			defer upstream.Close()
			s := appFor(t, upstream.URL)
			records := make(recordSink, 1)
			s.Sink = records
			rec := httptest.NewRecorder()
			s.ServeHTTP(rec, post(chatPath, fmt.Sprintf(`{"model":"m","stream":%t}`, tc.stream)))
			if rec.Code != http.StatusOK {
				t.Fatal(rec.Code, rec.Body.String())
			}
			headers := rec.Result().Header
			select {
			case record := <-records:
				want := record["request"].(Record)["id"].(string)
				if got := headers.Values("X-Request-Id"); want == "" || !slices.Equal(got, []string{want}) {
					t.Fatalf("X-Request-Id = %q, recorded ID = %q", got, want)
				}
			default:
				t.Fatal("missing request record")
			}
			if got := headers.Get("request-id"); got != "vendor-id" {
				t.Fatalf("request-id = %q, want vendor-id", got)
			}
		})
	}
}

func TestFrontManagedInferenceRoutes(t *testing.T) {
	const usage = `{"model":"served","usage":{"total_tokens":12}}`
	for _, tc := range []struct {
		path, media, reply string
		status             int
	}{
		{"completions", "application/json", usage, 200},
		{"embeddings", "application/json", usage, 200},
		{"rerank", "application/json", usage, 200},
		{"images/generations", "application/json", usage, 200},
		{"audio/transcriptions", "application/json", "vendor payload", 200},
		{"audio/transcriptions", "application/vendor+json; charset=utf-8", usage, 200},
		{"audio/transcriptions", "application/json", `{"text":"ok","usage":{"type":"duration","seconds":1}}`, 200},
		{"audio/transcriptions", "text/plain", "backend unavailable", 503},
	} {
		t.Run(tc.path+"/"+tc.media, func(t *testing.T) {
			path := "/workspace/ws/endpoint/ep/v1/" + tc.path
			kong := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != path || r.Header.Get(internal+"Unpacked") != "1" || r.Header.Get(internal+"Model") != "m" {
					t.Error(r.URL, r.Header)
				}
				raw, _ := io.ReadAll(r.Body)
				if bytes.Contains(raw, []byte("stream_options")) != (tc.path == "completions") {
					t.Errorf("unexpected stream options: %s", raw)
				}
				w.Header().Set(internal+"Consumer-Id", "consumer")
				w.Header().Set("Content-Type", tc.media)
				w.WriteHeader(tc.status)
				if tc.path == "embeddings" {
					io.WriteString(w, tc.reply[:1])
					w.(http.Flusher).Flush()
					time.Sleep(200 * time.Millisecond)
					io.WriteString(w, tc.reply[1:])
					return
				}
				io.WriteString(w, tc.reply)
			}))
			defer kong.Close()
			s := appFor(t, kong.URL)
			logs := make(recordSink, 1)
			s.Sink = logs
			r := post(path, `{"model":"m","stream":true}`)
			if tc.path == "audio/transcriptions" {
				var body bytes.Buffer
				m := multipart.NewWriter(&body)
				m.WriteField("model", "m")
				m.Close()
				r = httptest.NewRequest("POST", path, &body)
				r.Header.Set("Content-Type", m.FormDataContentType())
			}
			rec := httptest.NewRecorder()
			s.ServeHTTP(rec, r)
			if rec.Code != tc.status || rec.Body.String() != tc.reply {
				t.Fatal(rec.Code, rec.Body.String())
			}
			select {
			case log := <-logs:
				ai := log["ai"].(Record)
				trace := ai["trace"].(Record)
				if trace["response_body"] != tc.reply {
					t.Fatal(trace)
				}
				stats, billed := ai["statistics"].(Record)
				if billed != (tc.reply == usage) {
					t.Fatal(ai)
				}
				if billed {
					u := stats["usage"].(*RecordedUsage)
					amt := stats["usage_amount"].(*int64)
					if u.Total == nil || *u.Total != 12 || amt == nil || *amt != 12 || stats["usage_source"] != "provider_final" || trace["response_model"] != "served" {
						t.Fatal(ai)
					}
				}
			default:
				t.Fatal("missing AI trace")
			}
		})
	}
}

func TestTraceUTF8Limit(t *testing.T) {
	for _, spill := range []int{0, 1, 2} {
		prefix := strings.Repeat("a", defaultTraceBodyLimit-3+spill)
		raw := []byte(prefix + "界tail")
		x := exchange{
			RequestContext: RequestContext{IngressContext: IngressContext{Request: post("/", "")}},
			requestBody:    raw[:defaultTraceBodyLimit],
			traceLimit:     defaultTraceBodyLimit,
		}
		x.captureResponse(raw[:len(prefix)+1])
		x.captureResponse(raw[len(prefix)+1:])
		trace := x.record()["ai"].(Record)["trace"].(Record)
		want := prefix
		if spill == 0 {
			want += "界"
		}
		if trace["request_body"] != want || trace["response_body"] != want {
			t.Fatalf("split rune at %d", spill)
		}
	}

	disabled := exchange{
		RequestContext: RequestContext{IngressContext: IngressContext{Request: post("/", "")}},
		traceLimit:     0,
	}
	disabled.captureResponse([]byte("secret"))
	trace := disabled.record()["ai"].(Record)["trace"].(Record)
	if trace["request_body"] != "" || trace["response_body"] != "" {
		t.Fatalf("expected empty trace body when limit=0: %+v", trace)
	}
}

type ingressFunc func(*IngressContext) error

func (f ingressFunc) OnIngress(ic *IngressContext) error { return f(ic) }

func TestEarlyRejectionLifecycle(t *testing.T) {
	for _, tc := range []struct {
		name, path, query string
		wire              protocol.ID
		status            int
	}{
		{"auth", "anthropic/v1/messages", "", protocol.AnthropicMessages, 401},
		{"quota", "v1/responses", "", protocol.OpenAIResponses, 429},
		{"invalid query", "anthropic/v1/messages", "?%zz=x", protocol.AnthropicMessages, 400},
		{"invalid plugin", "v1/responses", "", protocol.OpenAIResponses, 500},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := appFor(t, "")
			logs := make(recordSink, 1)
			s.Sink = logs
			var order []string
			s.Plugins = []Plugin{
				func(ic *IngressContext) any {
					if ic.Wire != tc.wire {
						t.Fatalf("early route %v", ic.Wire)
					}
					if tc.status == 500 {
						return struct{}{}
					}
					return ingressFunc(func(ic *IngressContext) error {
						order = append(order, "auth")
						ic.Defer(func() { order = append(order, "release A") })
						ic.Defer(func() { order = append(order, "release B") })
						return &HTTPError{Status: tc.status, Code: "denied", Message: "policy rejected request", Header: http.Header{"Retry-After": {"10"}}}
					})
				},
				func(*IngressContext) any {
					return ingressFunc(func(*IngressContext) error { t.Fatal("quota ran after rejection"); return nil })
				},
			}
			rec := httptest.NewRecorder()
			s.ServeHTTP(rec, post("/workspace/ws/endpoint/%E6%B5%8B%E8%AF%95/"+tc.path+tc.query, "invalid body"))
			select {
			case record := <-logs:
				if got := record["response"].(Record)["status"]; got != tc.status {
					t.Fatalf("recorded status=%v want=%d", got, tc.status)
				}
			default:
				t.Fatal("missing rejection record")
			}
			var want []string
			if tc.status == 401 || tc.status == 429 {
				want = []string{"auth", "release B", "release A"}
				if rec.Header().Get("Retry-After") != "10" {
					t.Fatal(rec.Header())
				}
			}
			var envelope struct {
				Type  string
				Error struct{ Code, Type, Message string }
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &envelope); err != nil {
				t.Fatal(err)
			}
			if (envelope.Type == "error") != (tc.wire == protocol.AnthropicMessages) || envelope.Error.Message == "" {
				t.Fatal(rec.Body.String())
			}
			if tc.status == 401 && envelope.Error.Type != "authentication_error" ||
				tc.status == 429 && envelope.Error.Code != "denied" ||
				tc.status == 500 && envelope.Error.Code != "invalid_plugin" {
				t.Fatal(rec.Body.String())
			}
			if rec.Code != tc.status || rec.Header().Get("X-Request-Id") == "" || !slices.Equal(order, want) {
				t.Fatalf("HTTP %d, order %v", rec.Code, order)
			}
		})
	}
}

func TestJSONBodyLimits(t *testing.T) {
	largeReply := `{"id":"1","choices":[{"message":{"content":"` + strings.Repeat("a", 64) + `"}}]}`
	largeErr := `{"error":"` + strings.Repeat("e", 64) + `"}`
	reqBody := `{"model":"m","prompt":"` + strings.Repeat("x", 64) + `"}`

	for _, tc := range []struct {
		name           string
		flags          []string
		upstreamStatus int
		upstreamBody   string
		wantStatus     int
	}{
		{"request exceeds limit", []string{"--max-json-request-bytes=32"}, 200, largeReply, http.StatusRequestEntityTooLarge},
		{"request unlimited", []string{"--max-json-request-bytes=0"}, 200, largeReply, http.StatusOK},
		{"response default unlimited", nil, 200, largeReply, http.StatusOK},
		{"response 200 exceeds limit", []string{"--max-json-response-bytes=32"}, 200, largeReply, http.StatusBadGateway},
		{"response error exceeds limit", []string{"--max-json-response-bytes=32"}, 500, largeErr, http.StatusBadGateway},
	} {
		t.Run(tc.name, func(t *testing.T) {
			kong := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.upstreamStatus)
				io.WriteString(w, tc.upstreamBody)
			}))
			defer kong.Close()

			s := appFor(t, kong.URL, tc.flags...)
			rec := httptest.NewRecorder()
			s.ServeHTTP(rec, post(chatPath, reqBody))

			if rec.Code != tc.wantStatus {
				t.Fatalf("status=%d want=%d body=%s", rec.Code, tc.wantStatus, rec.Body.String())
			}
			if tc.wantStatus != http.StatusOK && !strings.Contains(rec.Body.String(), "size_limit") {
				t.Fatalf("missing size_limit error code: %s", rec.Body.String())
			}
		})
	}
}

func TestClientCancelStatus(t *testing.T) {
	for _, tc := range []struct {
		name       string
		wantStatus int
	}{
		{"client cancel", 499},
		{"upstream close", 502},
		{"total timeout", 504},
	} {
		t.Run(tc.name, func(t *testing.T) {
			release := make(chan struct{})
			kong := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tc.name == "upstream close" {
					hj, ok := w.(http.Hijacker)
					if !ok {
						t.Fatal("ResponseWriter does not support Hijacker")
					}
					conn, _, err := hj.Hijack()
					if err == nil {
						_ = conn.Close()
					}
					return
				}
				select {
				case <-r.Context().Done():
				case <-release:
				}
			}))
			defer kong.Close()
			defer close(release)

			s := appFor(t, kong.URL)
			if tc.name == "total timeout" {
				s.Options.Total = 50 * time.Millisecond
			}
			logs := make(recordSink, 1)
			s.Sink = logs

			front := httptest.NewServer(s)
			defer front.Close()

			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			if tc.name == "client cancel" {
				time.AfterFunc(50*time.Millisecond, cancel)
			}

			req, err := http.NewRequestWithContext(ctx, http.MethodPost, front.URL+chatPath, strings.NewReader(`{"model":"m","messages":[]}`))
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Content-Type", "application/json")

			resp, err := front.Client().Do(req)
			if tc.name == "client cancel" {
				if err == nil {
					resp.Body.Close()
					t.Fatal("expected canceled client request error")
				}
			} else {
				if err != nil {
					t.Fatal(err)
				}
				resp.Body.Close()
				if resp.StatusCode != tc.wantStatus {
					t.Fatalf("HTTP status=%d want=%d", resp.StatusCode, tc.wantStatus)
				}
			}

			select {
			case rec := <-logs:
				if got := rec["response"].(Record)["status"]; got != tc.wantStatus {
					t.Fatalf("recorded status=%v want=%d", got, tc.wantStatus)
				}
			case <-time.After(time.Second):
				t.Fatal("missing completion record")
			}
		})
	}
}
