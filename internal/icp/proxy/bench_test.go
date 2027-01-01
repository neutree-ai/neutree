package proxy

import (
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/neutree-ai/neutree/internal/icp/protocol"
	"github.com/neutree-ai/neutree/internal/icp/state"
)

const benchDeltas = 1000

// benchStream returns the start of an upstream stream that stays open.
func benchStream(wire protocol.ID) string {
	var start, delta string
	switch wire {
	case protocol.OpenAIChat:
		delta = `data: {"id":"chatcmpl-1","object":"chat.completion.chunk","created":1700000000,"model":"m","choices":[{"index":0,"delta":{"content":" word"},"logprobs":null,"finish_reason":null}]}` + "\n\n"
	case protocol.AnthropicMessages:
		start = `data: {"type":"message_start","message":{"id":"msg_1","model":"m"}}` + "\n\n" +
			`data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}` + "\n\n"
		delta = "event: content_block_delta\n" + `data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":" word"}}` + "\n\n"
	case protocol.OpenAIResponses:
		start = `data: {"type":"response.created","response":{"id":"resp_1","model":"m"},"sequence_number":0}` + "\n\n"
		delta = "event: response.output_text.delta\n" + `data: {"type":"response.output_text.delta","output_index":0,"item_id":"msg_1","content_index":0,"delta":" word","logprobs":[],"sequence_number":2}` + "\n\n"
	}
	return start + strings.Repeat(delta, benchDeltas)
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type discardWriter http.Header

func (w discardWriter) Header() http.Header         { return http.Header(w) }
func (w discardWriter) WriteHeader(int)             {}
func (w discardWriter) Write(b []byte) (int, error) { return len(b), nil }
func (w discardWriter) Flush()                      {}

// benchServer is a gateway with the default options whose upstream needs no network.
func benchServer(tb testing.TB, wire protocol.ID, stream func() io.Reader) *Server {
	tb.Helper()
	o, err := ParseOptions(nil)
	if err != nil {
		tb.Fatal(err)
	}
	store := &state.Store{}
	route := state.Route{SupportedProtocols: []string{string(wire)}}
	if err := store.Apply(state.ConfigReplaceEvent(state.ConfigSnapshot{Kong: "http://upstream", Routes: map[string]state.Route{"/workspace/ws/endpoint/ep": route}})); err != nil {
		tb.Fatal(err)
	}
	s := NewServer(o, store)
	s.transport.RegisterProtocol("http", roundTripFunc(func(r *http.Request) (*http.Response, error) {
		_, err := io.Copy(io.Discard, r.Body)
		header := http.Header{"Content-Type": {"text/event-stream"}}
		return &http.Response{StatusCode: http.StatusOK, Header: header, Body: io.NopCloser(stream()), Request: r}, err
	}))
	return s
}

func serveDiscard(s *Server, wire protocol.ID, body string) {
	s.ServeHTTP(discardWriter{}, post("/workspace/ws/endpoint/ep"+wire.Path(), body))
}

const benchBody = `{"model":"m","stream":true,"max_tokens":10,"messages":[{"role":"user","content":"hi"}],"input":"hi"}`

// BenchmarkServeStream reports the cost of 1000 deltas in the whole gateway.
func BenchmarkServeStream(b *testing.B) {
	wires := []protocol.ID{protocol.OpenAIChat, protocol.AnthropicMessages, protocol.OpenAIResponses}
	for _, from := range wires {
		raw := benchStream(from)
		s := benchServer(b, from, func() io.Reader { return strings.NewReader(raw) })
		for _, to := range wires {
			b.Run(fmt.Sprintf("%s/%s", from, to), func(b *testing.B) {
				b.ReportAllocs()
				for range b.N {
					serveDiscard(s, to, benchBody)
				}
			})
		}
	}
}
