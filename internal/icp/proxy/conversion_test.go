package proxy

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/neutree-ai/neutree/internal/icp/protocol"
	"github.com/neutree-ai/neutree/internal/icp/state"
)

func TestConvertedStreamMeteringAndTermination(t *testing.T) {
	const prefix = "/workspace/ws/endpoint/ep"
	peers := make(chan string, 4)
	kong := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		peers <- r.RemoteAddr
		if r.URL.Path != chatPath {
			t.Error(r.URL.Path)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set(internal+"Consumer-Id", "key")
		if r.URL.Query().Has("cut") {
			io.WriteString(w, "data: "+`{"choices":[{"delta":{"content":"answer"}}],"usage":{"prompt_tokens":11,"completion_tokens":0}}`+"\n\n")
			return
		}
		io.WriteString(w, "data: {\"id\":\"up-id\",\"model\":\"served\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hi\"},\"finish_reason\":\"stop\"}]}\n\n")
		io.WriteString(w, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":8,\"completion_tokens\":2}}\n\ndata: [DONE]\n\n")
		w.(http.Flusher).Flush()
		if r.URL.Query().Has("hang") {
			<-r.Context().Done()
			return
		}
		time.Sleep(10 * time.Millisecond)
	}))
	defer kong.Close()
	app := appFor(t, kong.URL)
	logs := make(recordSink, 1)
	app.Sink = logs
	for _, tc := range []struct{ path, body, end string }{
		{"/anthropic/v1/messages", `{"model":"v","messages":[{"role":"user","content":"hi"}],"stream":true}`, "event: message_stop"},
		{"/v1/responses?hang=1", `{"model":"v","input":"hi","stream":true}`, "event: response.completed"},
		{"/anthropic/v1/messages?cut=1", `{"model":"v","messages":[{"role":"user","content":"hi"}],"stream":true}`, "event: error"},
		{"/v1/responses?cut=1", `{"model":"v","input":"hi","stream":true}`, "event: error"},
	} {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		rec := httptest.NewRecorder()
		app.ServeHTTP(rec, post(prefix+tc.path, tc.body).WithContext(ctx))
		err := ctx.Err()
		cancel()
		data := rec.Body.String()
		if err != nil || rec.Code != 200 || !strings.Contains(data, tc.end) {
			t.Fatalf("%s: %v, %d %s", tc.path, err, rec.Code, data)
		}
		log := <-logs
		ai := log["ai"].(Record)
		trace := ai["trace"].(Record)
		if strings.Contains(tc.path, "cut") {
			u := ai["statistics"].(Record)["usage"].(*protocol.Usage)
			if u.Prompt == nil || *u.Prompt != 11 || u.Completion == nil || *u.Completion != 2 || u.Total != 13 {
				t.Fatal(u)
			}
			if !strings.Contains(data, `"answer"`) || strings.Contains(data, "event: response.completed") || strings.Contains(data, "event: message_stop") {
				t.Fatal(data)
			}
			continue
		}
		stats, ok := ai["statistics"].(Record)
		if !ok || trace["response_model"] != "served" || trace["finish_reason"] != "stop" || stats["meta"].(Record)["message_id"] != "up-id" || stats["usage"].(*protocol.Usage).Total != 10 {
			t.Fatal(ai)
		}
	}
	if a, b := <-peers, <-peers; a != b {
		t.Fatalf("upstream connection was not reused: %s, %s", a, b)
	}
}

func TestConfiguredUpstreamProtocol(t *testing.T) {
	const prefix = "/workspace/ws/endpoint/ep"
	const embeddings = prefix + "/v1/embeddings"
	kong := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == embeddings {
			io.WriteString(w, `{"data":[]}`)
			return
		}
		if r.URL.Path != prefix+"/v1/messages" || r.Header.Get("Anthropic-Version") == "" {
			t.Error(r.URL.Path, r.Header)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(429)
		io.WriteString(w, `{"type":"error","error":{"type":"rate_limit_error","message":"try later"}}`)
	}))
	defer kong.Close()
	app := appFor(t, kong.URL)
	if err := app.Store.Apply(state.RouteUpsertEvent(prefix, state.Route{SupportedProtocols: []string{string(protocol.AnthropicMessages)}})); err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	app.ServeHTTP(rec, post(embeddings, `{"model":"m","input":"hi"}`))
	if rec.Code != http.StatusOK || rec.Body.String() != `{"data":[]}` {
		t.Fatal(rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	app.ServeHTTP(rec, post(chatPath, `{"model":"m","messages":[{"role":"user","content":"hi"}]}`))
	if rec.Code != 429 || !strings.Contains(rec.Body.String(), "try later") || strings.Contains(rec.Body.String(), `"type":"error"`) {
		t.Fatal(rec.Code, rec.Body.String())
	}
	for _, wire := range []protocol.ID{protocol.AnthropicMessages, protocol.OpenAIResponses} {
		if err := app.Store.Apply(state.RouteUpsertEvent(prefix, state.Route{SupportedProtocols: []string{string(wire)}})); err != nil {
			t.Fatal(err)
		}
		rec := httptest.NewRecorder()
		app.ServeHTTP(rec, post(prefix+wire.Path(), `{"model":"m","store":true,"input":"x"}`))
		if rec.Code != 400 || !strings.Contains(rec.Body.String(), `"code":"unsupported_feature"`) {
			t.Fatal(rec.Code, rec.Body.String())
		}
	}
	for _, tc := range []struct {
		wire, upstream, missing protocol.ID
	}{
		{protocol.OpenAIChat, "custom.v1", ""},
		{protocol.OpenAIResponses, "", protocol.OpenAIChat},
		{protocol.OpenAIResponses, "", protocol.OpenAIResponses},
	} {
		app.Codecs = protocol.Codecs()
		delete(app.Codecs, tc.missing)
		var supported []string
		if tc.upstream != "" {
			supported = []string{string(tc.upstream)}
		}
		if err := app.Store.Apply(state.RouteUpsertEvent(prefix, state.Route{SupportedProtocols: supported})); err != nil {
			t.Fatal(err)
		}
		rec := httptest.NewRecorder()
		app.ServeHTTP(rec, post(prefix+tc.wire.Path(), `{"model":"m"}`))
		if rec.Code != http.StatusNotImplemented || !strings.Contains(rec.Body.String(), `"code":"protocol_conversion_unavailable"`) {
			t.Fatal(tc, rec.Code, rec.Body.String())
		}
	}
}

func TestNativeAnthropicUpstream(t *testing.T) {
	const prefix = "/workspace/ws/endpoint/ep"
	const native = `{"type":"error","error":{"type":"overloaded_error","message":"busy"},"request_id":"upstream"}`
	for _, tc := range []struct {
		version, wantVersion        string
		status                      int
		body, wantType, wantMessage string
	}{
		{"", "2023-06-01", 429, `{"message":"quota"}`, "rate_limit_error", "quota"},
		{"client-version", "client-version", 529, native, "overloaded_error", "busy"},
	} {
		kong := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != prefix+"/v1/messages" || r.Header.Get("Anthropic-Version") != tc.wantVersion {
				t.Error(r.URL, r.Header)
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(tc.status)
			io.WriteString(w, tc.body)
		}))
		app := appFor(t, kong.URL)
		if err := app.Store.Apply(state.RouteUpsertEvent(prefix, state.Route{SupportedProtocols: []string{"anthropic.messages"}})); err != nil {
			t.Fatal(err)
		}
		rec := httptest.NewRecorder()
		req := post(prefix+"/anthropic/v1/messages", `{"model":"m","messages":[{"role":"user","content":"hi"}]}`)
		if tc.version != "" {
			req.Header.Set("Anthropic-Version", tc.version)
		}
		app.ServeHTTP(rec, req)
		kong.Close()
		var got struct {
			Type  string
			Error struct{ Type, Message string }
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		if rec.Code != tc.status || got.Type != "error" || got.Error.Type != tc.wantType || got.Error.Message != tc.wantMessage || (tc.body == native && rec.Body.String() != native) {
			t.Fatal(rec.Code, rec.Body.String())
		}
	}
}

// Unknown native events still advance the Responses client's sequence.
func TestNativeResponsesInterrupted(t *testing.T) {
	const frame = "event: response.vendor_extension\ndata: {\"type\":\"response.vendor_extension\",\"sequence_number\":17}\n\n"
	kong := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, frame)
	}))
	defer kong.Close()
	app := appFor(t, kong.URL)
	const key = "/workspace/ws/endpoint/ep"
	if err := app.Store.Apply(state.RouteUpsertEvent(key, state.Route{SupportedProtocols: []string{string(protocol.OpenAIResponses)}})); err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	app.ServeHTTP(rec, post(key+"/v1/responses", `{"model":"v","input":"hi","stream":true}`))
	want := frame + string(protocol.ErrorFrame(protocol.OpenAIResponses, 18, "upstream stream interrupted"))
	if rec.Code != 200 || rec.Body.String() != want {
		t.Fatalf("HTTP %d: %s", rec.Code, rec.Body.String())
	}
}

type textWindow struct{ pending *protocol.Event }

func (h *textWindow) OnCanonicalResponse(_ *RequestContext, r *protocol.Response) error {
	r.Blocks[0].Text = "edited"
	return nil
}
func (h *textWindow) OnStreamEvent(rc *RequestContext, ev *protocol.Event, emit func(protocol.Event) error) error {
	switch ev.Kind {
	case "block":
		if ev.Delta.Text != "" {
			next := *ev
			next.Delta.Text = "edited"
			h.pending = &next
			return nil
		}
	case "block_end":
		if err := h.OnStreamEnd(rc, emit); err != nil {
			return err
		}
	}
	return emit(*ev)
}
func (h *textWindow) OnStreamEnd(_ *RequestContext, emit func(protocol.Event) error) error {
	if h.pending == nil {
		return nil
	}
	ev := *h.pending
	h.pending = nil
	return emit(ev)
}

func TestProtocolHookDelivery(t *testing.T) {
	const prefix = "/workspace/ws/endpoint/ep"
	type fixture struct {
		wire         protocol.ID
		input, reply string
		frames       []string
	}
	wires := []fixture{
		{protocol.OpenAIChat, `"messages":[{"role":"user","content":"hi"}]`, `{"choices":[{"message":{"role":"assistant","content":"original"}}]}`, []string{`{"choices":[{"delta":{"content":"original"}}]}`, "[DONE]"}},
		{protocol.AnthropicMessages, `"messages":[{"role":"user","content":"hi"}],"max_tokens":8`, `{"type":"message","role":"assistant","content":[{"type":"text","text":"original"}]}`, []string{`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":"original"}}`, `{"type":"content_block_stop","index":0}`, `{"type":"message_stop"}`}},
		{protocol.OpenAIResponses, `"input":"hi"`, `{"object":"response","status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"original"}]}]}`, []string{`{"type":"response.output_text.delta","delta":"original"}`, `{"type":"response.output_item.done","item":{"type":"message"}}`, `{"type":"response.completed"}`}},
	}
	for _, src := range wires {
		for _, dst := range wires {
			t.Run(string(src.wire)+"/"+string(dst.wire), func(t *testing.T) {
				kong := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path != prefix+src.wire.Path() {
						t.Error("upstream path", r.URL.Path)
					}
					if r.URL.Query().Has("stream") {
						w.Header().Set("Content-Type", "text/event-stream")
						for _, frame := range src.frames {
							io.WriteString(w, "data: "+frame+"\n\n")
						}
					} else {
						w.Header().Set("Content-Type", "application/json")
						w.Header().Set("Content-Length", strconv.Itoa(len(src.reply)))
						io.WriteString(w, src.reply)
					}
				}))
				defer kong.Close()
				s := appFor(t, kong.URL)
				if err := s.Store.Apply(state.RouteUpsertEvent(prefix, state.Route{SupportedProtocols: []string{string(src.wire)}})); err != nil {
					t.Fatal(err)
				}
				s.Plugins = []Plugin{func(*IngressContext) any { return &textWindow{} }}
				for _, stream := range []bool{false, true} {
					rec := httptest.NewRecorder()
					path := prefix + dst.wire.Path()
					if stream {
						path += "?stream=1"
					}
					s.ServeHTTP(rec, post(path, `{"model":"m","stream":`+strconv.FormatBool(stream)+","+dst.input+"}"))
					out := rec.Body.String()
					if rec.Code != 200 || !strings.Contains(out, `"edited"`) || strings.Contains(out, "original") || strings.Contains(out, "event: error") || rec.Header().Get("Content-Length") != "" {
						t.Fatal(stream, rec.Code, out)
					}
				}
			})
		}
	}
}

func TestAnthropicInterruptedUsage(t *testing.T) {
	const start = "data: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":3,\"cache_read_input_tokens\":5}}}\n\n"
	const text = "data: {\"type\":\"content_block_delta\",\"delta\":{\"type\":\"text_delta\",\"text\":\"hello\"}}\n\n"
	for _, tc := range []struct {
		name, frames string
		completion   int64
	}{
		{"start", start, 0}, {"partial", start + text, 2}, {"reported", start + text + "data: {\"type\":\"message_delta\",\"usage\":{\"output_tokens\":17}}\n\n", 17},
	} {
		t.Run(tc.name, func(t *testing.T) {
			kong := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				w.Header().Set(internal+"Consumer-Id", "key")
				io.WriteString(w, tc.frames)
			}))
			defer kong.Close()
			s := appFor(t, kong.URL)
			const prefix = "/workspace/ws/endpoint/ep"
			if err := s.Store.Apply(state.RouteUpsertEvent(prefix, state.Route{SupportedProtocols: []string{string(protocol.AnthropicMessages)}})); err != nil {
				t.Fatal(err)
			}
			sink := make(recordSink, 1)
			s.Sink = sink
			rec := httptest.NewRecorder()
			s.ServeHTTP(rec, post(prefix+"/v1/messages", `{"model":"m","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
			ai := (<-sink)["ai"].(Record)
			stats, ok := ai["statistics"].(Record)
			if !strings.Contains(rec.Body.String(), "event: error") || ok != (tc.completion > 0) {
				t.Fatal(rec.Body.String(), ai)
			}
			if ok {
				u := stats["usage"].(*protocol.Usage)
				if u.Prompt == nil || *u.Prompt != 8 || u.Completion == nil || *u.Completion != tc.completion || u.Total != 8+tc.completion || u.CacheRead == nil || *u.CacheRead != 5 {
					t.Fatal(u)
				}
			}
		})
	}
}

func TestExternalEndpointModelProtocols(t *testing.T) {
	const prefix = "/workspace/ws/external-endpoint/ee"
	const nativeReply = `{ "choices":[{"message":{"role":"assistant","content":"answer"}}], "vendor":true }`
	route := state.Route{SupportedProtocols: []string{"openai.chat"}, ModelProtocols: map[string][]string{"a": {"anthropic.messages"}, "b": {"openai.responses"}}}
	for _, tc := range []struct {
		model string
		wire  protocol.ID
		reply string
	}{
		{"a", protocol.AnthropicMessages, `{"type":"message","role":"assistant","content":[{"type":"text","text":"answer"}]}`},
		{"b", protocol.OpenAIResponses, `{"status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"answer"}]}]}`},
		{"c", protocol.OpenAIChat, nativeReply},
	} {
		t.Run(tc.model, func(t *testing.T) {
			body := fmt.Sprintf(`{ "model":%q, "messages":[{"role":"system","content":"guide"},{"role":"user","content":"hi"}] }`, tc.model)
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, prefix+tc.wire.Path(), r.URL.Path)
				raw, err := io.ReadAll(r.Body)
				if !assert.NoError(t, err) {
					return
				}
				var fields map[string]json.RawMessage
				if !assert.NoError(t, json.Unmarshal(raw, &fields)) {
					return
				}
				assert.JSONEq(t, strconv.Quote(tc.model), string(fields["model"]))
				switch tc.wire {
				case protocol.AnthropicMessages:
					assert.JSONEq(t, `"guide"`, string(fields["system"]))
					assert.JSONEq(t, `[{"role":"user","content":[{"type":"text","text":"hi"}]}]`, string(fields["messages"]))
				case protocol.OpenAIResponses:
					assert.JSONEq(t, `"guide"`, string(fields["instructions"]))
					assert.Contains(t, string(fields["input"]), `"input_text"`)
					assert.Contains(t, string(fields["input"]), `"hi"`)
				case protocol.OpenAIChat:
					assert.Equal(t, body, string(raw))
				}
				w.Header().Set("Content-Type", "application/json")
				io.WriteString(w, tc.reply)
			}))
			defer upstream.Close()
			s := appFor(t, upstream.URL)
			require.NoError(t, s.Store.Apply(state.RouteUpsertEvent(prefix, route)))
			if tc.wire == protocol.OpenAIChat {
				delete(s.Codecs, protocol.OpenAIChat)
			}
			rec := httptest.NewRecorder()
			s.ServeHTTP(rec, post(prefix+protocol.OpenAIChat.Path(), body))
			require.Equal(t, 200, rec.Code, rec.Body.String())
			if tc.wire == protocol.OpenAIChat {
				require.Equal(t, nativeReply, rec.Body.String())
				return
			}
			var chat struct {
				Choices []struct{ Message struct{ Content string } }
			}
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &chat))
			require.Len(t, chat.Choices, 1)
			require.Equal(t, "answer", chat.Choices[0].Message.Content)
		})
	}
}

type countingRequestDecoder struct {
	protocol.Codec
	calls int
}

func (c *countingRequestDecoder) DecodeRequest(env protocol.Envelope) (protocol.Request, error) {
	c.calls++
	return c.Codec.DecodeRequest(env)
}

func TestProtocolFailover(t *testing.T) {
	const prefix = "/workspace/ws/external-endpoint/ee"
	for _, status := range []int{http.StatusServiceUnavailable, http.StatusOK} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, prefix+"/v1/messages", r.URL.Path)
				assert.Equal(t, "2023-06-01", r.Header.Get("Anthropic-Version"))
				var fields map[string]json.RawMessage
				if !assert.NoError(t, json.NewDecoder(r.Body).Decode(&fields)) {
					return
				}
				assert.JSONEq(t, `"guide"`, string(fields["system"]))
				assert.JSONEq(t, `[{"role":"user","content":[{"type":"text","text":"hi"}]}]`, string(fields["messages"]))
				w.Header().Set(internal+"Consumer-Id", "rejected")
				w.Header().Set(internal+"Selected-Upstream", "primary")
				if status == http.StatusServiceUnavailable {
					w.WriteHeader(status)
					return
				}
				w.Header().Set("Content-Type", "text/event-stream")
				io.WriteString(w, "event: error\ndata: "+`{"type":"error","error":{"type":"overloaded_error","message":"busy"}}`+"\n\n")
			}))
			defer primary.Close()
			backup := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, prefix+"/v1/chat/completions", r.URL.Path)
				assert.Empty(t, r.Header.Values("Anthropic-Version"))
				assert.Empty(t, r.Header.Values("Anthropic-Beta"))
				var fields map[string]json.RawMessage
				if !assert.NoError(t, json.NewDecoder(r.Body).Decode(&fields)) {
					return
				}
				assert.JSONEq(t, `[{"role":"system","content":"guide"},{"role":"user","content":"hi"}]`, string(fields["messages"]))
				assert.JSONEq(t, `{"include_usage":true}`, string(fields["stream_options"]))
				w.Header().Set("Content-Type", "text/event-stream")
				w.Header().Set(internal+"Consumer-Id", "winner")
				w.Header().Set(internal+"Selected-Upstream", "backup")
				io.WriteString(w, "data: "+`{"id":"backup-id","model":"served","choices":[{"index":0,"delta":{"content":"answer"},"finish_reason":"stop"}]}`+"\n\ndata: "+`{"choices":[],"usage":{"prompt_tokens":7,"completion_tokens":2}}`+"\n\ndata: [DONE]\n\n")
			}))
			defer backup.Close()
			s := appFor(t, primary.URL)
			require.NoError(t, s.Store.Apply(state.RouteUpsertEvent(prefix, state.Route{SupportedProtocols: []string{"anthropic.messages"}})))
			decoder := &countingRequestDecoder{Codec: s.Codecs[protocol.OpenAIResponses]}
			s.Codecs[protocol.OpenAIResponses] = decoder
			logs := make(recordSink, 1)
			s.Sink = logs
			attempts := 0
			s.Plugins = []Plugin{func(*IngressContext) any {
				return planAttempt(func(a *Attempt) error {
					attempts++
					if a.Number == 1 {
						a.CanRetry = true
						return nil
					}
					assert.Empty(t, a.Request.Consumer)
					a.Target.URL, a.UpstreamProtocol = backup.URL, protocol.OpenAIChat
					return nil
				})
			}}
			r := post(prefix+"/v1/responses", `{"model":"m","instructions":"guide","input":"hi","stream":true}`)
			r.Header.Set("Anthropic-Beta", "unused")
			rec := httptest.NewRecorder()
			s.ServeHTTP(rec, r)
			require.Equal(t, 2, attempts)
			require.Equal(t, 1, decoder.calls)
			require.Equal(t, 200, rec.Code)
			out := rec.Body.String()
			require.Contains(t, out, "event: response.output_text.delta")
			require.Contains(t, out, `"delta":"answer"`)
			require.Contains(t, out, "event: response.completed")
			require.NotContains(t, out, "event: error")
			require.NotContains(t, out, "[DONE]")
			record := <-logs
			require.Equal(t, "winner", record["consumer"].(Record)["custom_id"])
			ai := record["ai"].(Record)
			require.Equal(t, "backup", ai["trace"].(Record)["upstream"])
			require.Equal(t, int64(9), ai["statistics"].(Record)["usage"].(*protocol.Usage).Total)
		})
	}
}

func TestNativeResponsesFailed(t *testing.T) {
	const prefix = "/workspace/ws/endpoint/ep"

	for _, withHook := range []bool{false, true} {
		name := "native responses failed preserves body and usage"
		if withHook {
			name += " with response hook"
		}
		t.Run(name, func(t *testing.T) {
			const failedBody = `{"id":"r1","status":"failed","error":{"code":"server_error","message":"model crashed"},"output":[],"usage":{"input_tokens":5,"output_tokens":2}}`
			kong := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set(internal+"Consumer-Id", "key")
				io.WriteString(w, failedBody)
			}))
			defer kong.Close()

			s := appFor(t, kong.URL)
			if withHook {
				s.Plugins = append(s.Plugins, func(*IngressContext) any {
					return responseHookFunc(func(_ *RequestContext, _ *protocol.Response) error { return nil })
				})
			}
			require.NoError(t, s.Store.Apply(state.RouteUpsertEvent(prefix, state.Route{SupportedProtocols: []string{"openai.responses"}})))
			logs := make(recordSink, 1)
			s.Sink = logs

			rec := httptest.NewRecorder()
			s.ServeHTTP(rec, post(prefix+"/v1/responses", `{"model":"m","input":"hi"}`))
			require.Equal(t, http.StatusOK, rec.Code)
			require.Equal(t, failedBody, rec.Body.String())

			record := <-logs
			ai := record["ai"].(Record)
			require.Equal(t, "failed", ai["trace"].(Record)["finish_reason"])
			u := ai["statistics"].(Record)["usage"].(*protocol.Usage)
			require.NotNil(t, u.Prompt)
			require.NotNil(t, u.Completion)
			require.Equal(t, int64(5), *u.Prompt)
			require.Equal(t, int64(2), *u.Completion)
			require.Equal(t, int64(7), u.Total)
		})
	}

	t.Run("conversion path surfaces upstream error message without leaking schema errors", func(t *testing.T) {
		reply := `{"error":{"message":"model crashed"}}`
		kong := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, reply)
		}))
		defer kong.Close()

		s := appFor(t, kong.URL)
		require.NoError(t, s.Store.Apply(state.RouteUpsertEvent(prefix, state.Route{SupportedProtocols: []string{"openai.chat"}})))

		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, post(prefix+"/v1/responses", `{"model":"m","input":"hi"}`))
		require.Equal(t, http.StatusBadGateway, rec.Code)
		require.Contains(t, rec.Body.String(), "model crashed")

		reply = `{"choices":"bad-type"}`
		rec2 := httptest.NewRecorder()
		s.ServeHTTP(rec2, post(prefix+"/v1/responses", `{"model":"m","input":"hi"}`))
		require.Equal(t, http.StatusBadGateway, rec2.Code)
		require.Contains(t, rec2.Body.String(), "upstream request failed")
		require.NotContains(t, rec2.Body.String(), "cannot unmarshal")
	})
}
