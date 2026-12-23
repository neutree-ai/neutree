package protocol

import (
	"errors"
	"io"
	"reflect"
	"testing"
)

func int64Ptr(v int64) *int64 { return &v }

func TestObserveNativeResponse(t *testing.T) {
	observers := Observers()
	for _, tc := range []struct {
		name string
		wire ID
		raw  string
		want Response
	}{
		{"chat", OpenAIChat, `{"id":"chat","model":"served","choices":[{"finish_reason":"stop","message":{"content":[{"type":"vendor"}]}}],"usage":{"prompt_tokens":4,"completion_tokens":2}}`, Response{ID: "chat", Model: "served", FinishReason: "stop", Usage: &Usage{Prompt: int64Ptr(4), Completion: int64Ptr(2), Total: 6}}},
		{"completions", OpenAICompletions, `{"choices":[{"finish_reason":"length","text":"partial"}]}`, Response{FinishReason: "length"}},
		{"embeddings", OpenAIEmbeddings, `{"usage":{"prompt_tokens":3,"total_tokens":3},"data":[{"embedding":[1]}]}`, Response{Usage: &Usage{Prompt: int64Ptr(3), Total: 3}}},
		{"rerank", OpenAIRerank, `{"usage":{"total_tokens":12}}`, Response{Usage: &Usage{Total: 12}}},
		{"audio tokens", "", `{"id":"a","model":"whisper","usage":{"type":"tokens","input_tokens":3,"output_tokens":2}}`, Response{ID: "a", Model: "whisper", Usage: &Usage{Prompt: int64Ptr(3), Completion: int64Ptr(2), Total: 5}}},
		{"unknown", "", "{\"vendor\":23}", Response{}}, {"not JSON", "", "invalid", Response{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var observer Observer = RawJSONObserver{}
			if tc.wire != "" {
				observer = observers[tc.wire]
			}
			r, err := observer.ObserveResponse([]byte(tc.raw))
			if err != nil || !reflect.DeepEqual(r, tc.want) {
				t.Fatalf("response: %+v (usage %+v), error: %v", r, r.Usage, err)
			}
		})
	}
}

func TestMalformedStreamData(t *testing.T) {
	for _, tc := range []struct {
		name     string
		observer Observer
		forward  bool
	}{
		{"OpenAI", Observers()[OpenAIChat], false}, {"raw", RawJSONObserver{}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stream := tc.observer.NewStreamObserver(StreamOptions{})
			emitted := false
			forward, err := stream.Push(Frame{HasData: true, Data: []byte(`{"choices":`)}, func(Event) error { emitted = true; return nil })
			if forward != tc.forward || emitted != tc.forward || (err == nil) != tc.forward {
				t.Fatalf("forward=%v emitted=%v err=%v", forward, emitted, err)
			}
		})
	}
}

func TestResponsesHostedToolStream(t *testing.T) {
	for _, name := range []string{"response.output_item.added", "response.output_item.done"} {
		f := Frame{Name: name, HasData: true, Data: []byte(`{"item":{"type":"web_search_call"}}`)}
		c := wireCodec(OpenAIResponses)
		emit := func(Event) error { t.Fatal("unexpected IR event for hosted tool"); return nil }
		if forward, err := c.NewStreamObserver(StreamOptions{}).Push(f, emit); !forward || err != nil {
			t.Fatal(name, forward, err)
		}
		err := c.NewStreamDecoder().Push(f, emit)
		var unsupported *UnsupportedError
		if !errors.As(err, &unsupported) || unsupported.Feature != "web_search_call" {
			t.Fatal(name, err)
		}
	}
}

func TestNativeStreamUsageRelay(t *testing.T) {
	const emptyChoicesUsage = `{"choices":[],"usage":{"prompt_tokens":4,"completion_tokens":2,"total_tokens":6}}`
	const contentWithUsage = `{"choices":[{"delta":{"content":"hi"}}],"usage":{"prompt_tokens":4,"completion_tokens":2,"total_tokens":6}}`
	observers := Observers()
	for _, tc := range []struct {
		name         string
		wire         ID
		includeUsage bool
		chunk        string
		forward      bool
		usageFinal   bool
	}{
		{"chat usage not requested", OpenAIChat, false, emptyChoicesUsage, false, true},
		{"chat usage requested", OpenAIChat, true, emptyChoicesUsage, true, true},
		{"completions usage not requested", OpenAICompletions, false, emptyChoicesUsage, false, true},
		{"usage on content chunk", OpenAIChat, false, contentWithUsage, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stream := observers[tc.wire].NewStreamObserver(StreamOptions{IncludeUsage: tc.includeUsage})
			var got Event
			forward, err := stream.Push(Frame{HasData: true, Data: []byte(tc.chunk)}, func(ev Event) error {
				got = ev
				return nil
			})
			if err != nil || forward != tc.forward || got.Usage == nil || got.Usage.Total != 6 || got.UsageFinal != tc.usageFinal {
				t.Fatalf("forward=%v want=%v ev=%+v usage=%+v err=%v", forward, tc.forward, got, got.Usage, err)
			}
		})
	}
}

func TestNativeStreamReasoningBytes(t *testing.T) {
	observers := Observers()
	for _, tc := range []struct {
		name  string
		chunk string
	}{
		{"reasoning only", `{"choices":[{"delta":{"reasoning":"abcde"}}]}`},
		{"reasoning_content only", `{"choices":[{"delta":{"reasoning_content":"abcde"}}]}`},
		{"both reasoning fields", `{"choices":[{"delta":{"reasoning":"abcde","reasoning_content":"abcde"}}]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stream := observers[OpenAIChat].NewStreamObserver(StreamOptions{})
			var got Event
			forward, err := stream.Push(Frame{HasData: true, Data: []byte(tc.chunk)}, func(ev Event) error {
				got = ev
				return nil
			})
			if err != nil || !forward || got.GeneratedBytes != 5 {
				t.Fatalf("forward=%v bytes=%d err=%v", forward, got.GeneratedBytes, err)
			}
		})
	}
}

func TestNativeStreamFinish(t *testing.T) {
	const content = `{"choices":[{"delta":{"content":"hi"}}]}`
	const usage = `{"choices":[],"usage":{"prompt_tokens":4,"completion_tokens":2,"total_tokens":6}}`
	observers := Observers()
	for _, tc := range []struct {
		name    string
		frames  []string
		wantErr error
	}{
		{"content then done", []string{content, "[DONE]"}, nil},
		{"trailing usage after done", []string{content, "[DONE]", usage}, nil},
		{"content then error", []string{content, `{"error":{"message":"boom"}}`}, nil},
		{"content only", []string{content}, io.ErrUnexpectedEOF},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stream := observers[OpenAIChat].NewStreamObserver(StreamOptions{})
			for _, data := range tc.frames {
				if _, err := stream.Push(Frame{HasData: true, Data: []byte(data)}, func(Event) error { return nil }); err != nil {
					t.Fatal(err)
				}
			}
			if err := stream.Finish(); !errors.Is(err, tc.wantErr) {
				t.Fatalf("Finish() = %v, want %v", err, tc.wantErr)
			}
		})
	}
}
