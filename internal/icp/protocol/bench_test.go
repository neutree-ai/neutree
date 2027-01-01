package protocol

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

var (
	benchWires = []ID{OpenAIChat, AnthropicMessages, OpenAIResponses}
	benchKinds = []string{"text", "thinking", "tool", "custom"}
)

// agentRequest is a request of about 110 KB like the ones that coding agents send: 40 tools, a long
// system prompt, 12 tool calls with their results and a screenshot.
func agentRequest(tb testing.TB, wire ID) []byte {
	tb.Helper()
	prose := strings.Repeat("Read the file before you edit it. Use \"quotes\" & <tags> as they are.\n", 12)
	text := func(s string) wireObject { return wireObject{"type": "text", "text": s} }
	schema := wireObject{"type": "object", "required": []string{"path"}, "properties": wireObject{
		"path":  wireObject{"type": "string", "description": "An absolute path"},
		"limit": wireObject{"type": "integer", "description": "The number of lines"},
		"mode":  wireObject{"type": "string", "enum": []string{"read", "write", "append"}},
	}}
	var tools []wireObject
	for i := range 40 {
		tools = append(tools, wireObject{"name": fmt.Sprintf("tool_%d", i), "description": prose, "input_schema": schema})
	}
	image := wireObject{"type": "image", "source": wireObject{"type": "base64", "media_type": "image/png", "data": strings.Repeat("iVBORw0K", 3000)}}
	messages := []wireObject{{"role": "user", "content": []wireObject{text("Fix the failing test."), image}}}
	for i := range 12 {
		id := fmt.Sprintf("call_%d", i)
		messages = append(messages,
			wireObject{"role": "assistant", "content": []wireObject{
				{"type": "thinking", "thinking": prose[:300], "signature": "c2ln"}, text("I read the file."),
				{"type": "tool_use", "id": id, "name": "tool_1", "input": wireObject{"path": "/src/main.go", "limit": i}},
			}},
			wireObject{"role": "user", "content": []wireObject{{"type": "tool_result", "tool_use_id": id, "content": []wireObject{text(prose + prose)}}}})
	}
	raw, err := json.Marshal(wireObject{"model": "m", "stream": true, "max_tokens": 32000, "system": []wireObject{text(prose + prose)}, "tools": tools, "messages": messages})
	if err == nil && wire != AnthropicMessages {
		raw, err = forwardRequest(raw, AnthropicMessages, wire)
	}
	if err != nil || len(raw) < 100<<10 || len(raw) > 130<<10 {
		tb.Fatal(len(raw), err)
	}
	return raw
}

func forwardRequest(raw []byte, from, to ID) ([]byte, error) {
	e, err := Inspect(raw)
	if err != nil {
		return nil, err
	}
	if from == to {
		return RewriteSame(to, e, nil)
	}
	r, err := wireCodec(from).DecodeRequest(e)
	if err != nil {
		return nil, err
	}
	return wireCodec(to).EncodeRequest(r, EncodeOpts{Model: "m", IncludeUsage: true})
}

// agentStream is an upstream stream with n deltas of a few characters in one block.
func agentStream(tb testing.TB, wire ID, kind string, n int) []Frame {
	tb.Helper()
	d := Delta{Kind: blockText}
	switch kind {
	case "thinking":
		d.Kind = blockThink
	case "tool", "custom":
		d = Delta{Kind: blockCall, ID: "call_1", Name: "apply", Arguments: customOpen}
		if kind == "custom" && wire != AnthropicMessages { // Messages has only functions
			d.Tool = ToolRef{Type: toolCustom, Name: "apply"}
		}
	}
	events := []Event{{Kind: evMeta, ID: "msg_1", Model: "m"}, {Kind: evBlock, Delta: d}}
	for range n {
		events = append(events, Event{Kind: evBlock, Delta: Delta{Kind: d.Kind, Text: " word", Arguments: " word"}})
	}
	if d.Kind == blockCall {
		events = append(events, Event{Kind: evBlock, Delta: Delta{Kind: blockCall, Arguments: customClose}})
	}
	var frames []Frame
	encoder := wireCodec(wire).NewStreamEncoder(EncodeOpts{})
	for _, ev := range append(events, Event{Kind: evBlockEnd}, Event{Kind: evEnd}) {
		if err := encoder.Push(ev, func(f Frame) error { frames = append(frames, f); return nil }); err != nil {
			tb.Fatal(err)
		}
	}
	return frames
}

// relayStream does what the gateway does between two sockets.
func relayStream(tb testing.TB, raw string, from, to ID, kind string) {
	observer := Observers()[from].NewStreamObserver(StreamOptions{})
	decoder := wireCodec(from).NewStreamDecoder()
	opts := EncodeOpts{ID: "5d7e0a4e-8f0e-4f3c-9f39-0f6f1a2b3c4d", Model: "m"}
	if kind == "custom" {
		opts.ToolRefs = map[string]ToolRef{"apply": {Type: toolCustom, Name: "apply"}}
	}
	encoder := wireCodec(to).NewStreamEncoder(opts)
	frames := 0
	err := ScanSSE(strings.NewReader(raw), func(f Frame) error {
		if from == to {
			frames++
			_, err := observer.Push(f, func(Event) error { return nil })
			return err
		}
		return decoder.Push(f, func(ev Event) error {
			return encoder.Push(ev, func(Frame) error { frames++; return nil })
		})
	})
	if err != nil || frames < benchDeltas {
		tb.Fatal(frames, err)
	}
}

const benchDeltas = 1000

func rawStream(tb testing.TB, wire ID, kind string) string {
	var raw strings.Builder
	for _, f := range agentStream(tb, wire, kind, benchDeltas) {
		raw.Write(f.Raw)
	}
	return raw.String()
}

func BenchmarkRequest(b *testing.B) {
	for _, from := range benchWires {
		raw := agentRequest(b, from)
		for _, to := range benchWires {
			b.Run(fmt.Sprintf("%s/%s", from, to), func(b *testing.B) {
				b.SetBytes(int64(len(raw)))
				b.ReportAllocs()
				for range b.N {
					if _, err := forwardRequest(raw, from, to); err != nil {
						b.Fatal(err)
					}
				}
			})
		}
	}
}

// BenchmarkStream reports the cost of 1000 deltas.
func BenchmarkStream(b *testing.B) {
	for _, from := range benchWires {
		for _, kind := range benchKinds {
			raw := rawStream(b, from, kind)
			for _, to := range benchWires {
				b.Run(fmt.Sprintf("%s/%s/%s", from, to, kind), func(b *testing.B) {
					b.ReportAllocs()
					for range b.N {
						relayStream(b, raw, from, to, kind)
					}
				})
			}
		}
	}
}
