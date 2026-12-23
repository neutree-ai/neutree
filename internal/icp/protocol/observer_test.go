package protocol

import (
	"errors"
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
		{"verbose audio", "", "{\"duration\":1.75}", Response{Usage: &Usage{Measures: []Measure{{"audio_duration", "seconds", 1.75}}}}},
		{"duration", "", "{\"duration\":12,\"usage\":{\"type\":\"duration\",\"seconds\":1.5}}", Response{Usage: &Usage{Measures: []Measure{{"audio_duration", "seconds", 1.5}}}}},
		{"audio tokens", "", `{"id":"a","model":"whisper","usage":{"type":"tokens","input_tokens":3,"output_tokens":2}}`, Response{ID: "a", Model: "whisper", Usage: &Usage{Prompt: int64Ptr(3), Completion: int64Ptr(2), Total: 5}}},
		{"images", "", `{"usage":{"image_count":2}}`, Response{Usage: &Usage{Measures: []Measure{{"image_count", "images", 2}}}}},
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
