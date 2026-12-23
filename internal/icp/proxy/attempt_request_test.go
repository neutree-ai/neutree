package proxy

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/neutree-ai/neutree/internal/icp/protocol"
	"github.com/neutree-ai/neutree/internal/icp/state"
)

type planAttempt func(*Attempt) error

func (f planAttempt) OnAttemptStart(a *Attempt) error                { return f(a) }
func (planAttempt) OnAttemptResponse(*Attempt, *http.Response) error { return nil }
func (planAttempt) OnAttemptDone(*Attempt)                           {}

type requestCodec struct {
	textCodec
	wire             protocol.ID
	decodes, encodes int
}

func (c *requestCodec) DecodeRequest(e protocol.Envelope) (protocol.Request, error) {
	c.decodes++
	if _, found := e.Fields["stream_options"]; found {
		return protocol.Request{}, fmt.Errorf("previous attempt modified envelope")
	}
	return protocol.Request{Model: e.Model}, nil
}
func (c *requestCodec) EncodeRequest(r protocol.Request, _ protocol.EncodeOpts) ([]byte, error) {
	c.encodes++
	return []byte(string(c.wire) + ":" + r.Model), nil
}

func TestFrontAttemptWireAndReplay(t *testing.T) {
	const key = "/workspace/ws/endpoint/ep"
	const ok = `{ "model":"winner" }`
	wires := []protocol.ID{protocol.OpenAIChat, protocol.AnthropicMessages, protocol.AnthropicMessages, protocol.OpenAIResponses, protocol.OpenAIChat}
	urls := make([]string, len(wires))
	for i, wire := range wires {
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			if r.URL.Path != key+wire.Path() || r.URL.RawQuery != "q=1" {
				t.Error(r.URL)
			}
			if wire == protocol.OpenAIChat {
				if !strings.Contains(string(raw), `"include_usage":true`) {
					t.Error(string(raw))
				}
			} else if string(raw) != string(wire)+":m" {
				t.Error(string(raw))
			}
			wantVersion := ""
			if wire == protocol.AnthropicMessages {
				wantVersion = "2023-06-01"
			}
			if r.Header.Get("Anthropic-Version") != wantVersion || r.Header.Get("Anthropic-Beta") != "" {
				t.Error(r.Header)
			}
			switch i {
			case 0:
				w.Header().Set(internal+"Consumer-Id", "rejected")
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprint(w, "data: {\"id\":\"old\",\"model\":\"loser\",\"usage\":{\"total_tokens\":12},\"choices\":[]}\n\n")
			case len(wires) - 1:
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprint(w, ok)
			default:
				w.WriteHeader(503)
			}
		}))
		t.Cleanup(upstream.Close)
		urls[i] = upstream.URL
	}
	s := appFor(t, urls[0])
	if err := s.Store.Apply(state.RouteUpsertEvent(key, state.Route{SupportedProtocols: []string{"openai.responses"}, ModelProtocols: map[string][]string{"m": {"anthropic.messages", "openai.chat"}}})); err != nil {
		t.Fatal(err)
	}
	chat, anth, resp := &requestCodec{wire: protocol.OpenAIChat}, &requestCodec{wire: protocol.AnthropicMessages}, &requestCodec{wire: protocol.OpenAIResponses}
	s.Codecs[chat.wire], s.Codecs[anth.wire], s.Codecs[resp.wire] = chat, anth, resp
	attempts := 0
	var outcome CompleteContext
	s.Plugins = []Plugin{
		func(*IngressContext) any {
			return planAttempt(func(a *Attempt) error {
				i := attempts
				attempts++
				if i >= len(wires) || a.Number != i+1 || a.UpstreamProtocol != protocol.OpenAIChat || a.CanRetry {
					return fmt.Errorf("unexpected attempt %+v", a)
				}
				if a.Request.Consumer != "" {
					return fmt.Errorf("previous upstream consumer survived retry")
				}
				a.Target.URL, a.UpstreamProtocol, a.CanRetry = urls[i], wires[i], i+1 < len(wires)
				return nil
			})
		},
		func(*IngressContext) any {
			return completeFunc(func(cc *CompleteContext) { outcome = *cc })
		},
	}
	rec := httptest.NewRecorder()
	r := post(chatPath+"?q=1", `{"model":"m","stream":true}`)
	r.Header.Set("Anthropic-Beta", "unused")
	s.ServeHTTP(rec, r)
	if rec.Code != 200 || rec.Body.String() != ok || attempts != len(wires) || chat.decodes != 1 || anth.encodes != 1 || resp.encodes != 1 {
		t.Fatal(rec.Code, rec.Body.String(), attempts, chat.decodes, anth.encodes, resp.encodes)
	}
	if outcome.Consumer != "" || outcome.MessageID != "" || outcome.ResponseModel != "winner" || outcome.Usage != nil {
		t.Fatalf("previous upstream metadata survived retry: %+v", outcome)
	}
}

func TestHeldEventPreventsRetry(t *testing.T) {
	pod := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"text\":\"held\"}]}\n\n")
	}))
	defer pod.Close()
	s := appFor(t, pod.URL)
	attempts := 0
	s.Plugins = []Plugin{func(*IngressContext) any { return &windowHook{} }, func(*IngressContext) any {
		return planAttempt(func(a *Attempt) error {
			attempts++
			a.CanRetry = a.Number == 1
			return nil
		})
	}}
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, post(chatPath, `{"model":"m","stream":true}`))
	if attempts != 1 || rec.Code != 502 || strings.Contains(rec.Body.String(), "held") {
		t.Fatal(attempts, rec.Code, rec.Body.String())
	}
}

func TestNativeRouteProtocol(t *testing.T) {
	for _, tc := range []struct {
		path, wire string
		status     int
	}{
		{"/v1/embeddings", "anthropic.messages", 200},
		{"/v1/chat/completions", "vendor.unknown", 501},
		{"/v1/embeddings", "vendor.unknown", 501},
	} {
		t.Run(tc.path+"/"+tc.wire, func(t *testing.T) {
			const key = "/workspace/ws/endpoint/ep"
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != key+tc.path {
					t.Error(r.URL)
				}
				fmt.Fprint(w, "{}")
			}))
			defer upstream.Close()
			s := appFor(t, upstream.URL)
			if err := s.Store.Apply(state.RouteUpsertEvent(key, state.Route{SupportedProtocols: []string{tc.wire}})); err != nil {
				t.Fatal(err)
			}
			rec := httptest.NewRecorder()
			s.ServeHTTP(rec, post(key+tc.path, `{"model":"m"}`))
			if rec.Code != tc.status || tc.status == 501 && !strings.Contains(rec.Body.String(), "protocol_conversion_unavailable") {
				t.Fatal(rec.Code, rec.Body.String())
			}
		})
	}
}

func TestSelectConversationalWire(t *testing.T) {
	route := state.Route{
		SupportedProtocols: []string{"openai.responses", "openai.chat"},
		ModelProtocols:     map[string][]string{"claude": {"anthropic.messages"}},
	}
	for _, tc := range []struct {
		model        string
		client, want protocol.ID
		provider     []string
	}{
		{"m", protocol.OpenAIChat, protocol.OpenAIChat, nil},
		{"m", protocol.AnthropicMessages, protocol.OpenAIResponses, nil},
		{"claude", protocol.OpenAIChat, protocol.AnthropicMessages, nil},
		{"claude", protocol.OpenAIResponses, protocol.OpenAIResponses, []string{"openai.chat", "openai.responses"}},
	} {
		x := exchange{
			managed:         true,
			CompleteContext: CompleteContext{RequestContext: RequestContext{IngressContext: IngressContext{Wire: tc.client}, Model: tc.model}},
		}
		if got := x.targetWire(tc.provider, route); got != tc.want {
			t.Errorf("model %s, client %s, provider %v: got %s, want %s", tc.model, tc.client, tc.provider, got, tc.want)
		}
	}
}
