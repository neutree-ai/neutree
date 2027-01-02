package protocol

import (
	"bytes"
	"cmp"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestResponseConversions(t *testing.T) {
	inputs := map[ID]string{
		OpenAIChat:        `{"id":"up","model":"served","choices":[{"message":{"role":"assistant","reasoning_content":"thinking","content":"answer","tool_calls":[{"id":"call_A","type":"function","function":{"name":"search","arguments":"{}"}},{"id":"call_B","type":"function","function":{"name":"count","arguments":"{}"}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":9,"completion_tokens":8,"prompt_tokens_details":{"cached_tokens":3,"cache_write_tokens":2}}}`,
		AnthropicMessages: `{"id":"up","type":"message","role":"assistant","model":"served","content":[{"type":"thinking","thinking":"thinking","signature":"native"},{"type":"text","text":"answer"},{"type":"tool_use","id":"call_A","name":"search","input":{}},{"type":"tool_use","id":"call_B","name":"count","input":{}}],"stop_reason":"tool_use","usage":{"input_tokens":4,"output_tokens":8,"cache_read_input_tokens":3,"cache_creation_input_tokens":2}}`,
		OpenAIResponses:   `{"id":"up","model":"served","status":"completed","output":[{"type":"reasoning","summary":[{"type":"summary_text","text":"thinking"}],"encrypted_content":"secret"},{"type":"message","role":"assistant","content":[{"type":"output_text","text":"answer"}]},{"type":"function_call","id":"fc_x","call_id":"call_A","name":"search","arguments":"{}"},{"type":"function_call","id":"fc_y","call_id":"call_B","name":"count","arguments":"{}"}],"usage":{"input_tokens":9,"output_tokens":8,"input_tokens_details":{"cached_tokens":3,"cache_write_tokens":2}}}`,
	}
	for src, in := range inputs {
		for dst := range inputs {
			if src == dst {
				continue
			}
			t.Run(string(src)+"/"+string(dst), func(t *testing.T) {
				r, err := wireCodec(src).DecodeResponse([]byte(in))
				if err != nil {
					t.Fatal(err)
				}
				if r.ID != "up" || r.Model != "served" {
					t.Fatal(r)
				}
				wire, err := wireCodec(dst).EncodeResponse(r, EncodeOpts{ID: "req", Model: "virtual", Created: 42})
				if err != nil {
					t.Fatal(err)
				}
				var out struct {
					Output []struct {
						Type, ID string
						CallID   string `json:"call_id"`
					}
					Usage struct {
						Input int `json:"input_tokens"`
					}
				}
				if err := json.Unmarshal(wire, &out); err != nil {
					t.Fatal(err)
				}
				if dst == AnthropicMessages && out.Usage.Input != 4 {
					t.Fatalf("wrong uncached input: %s", wire)
				}
				if dst == OpenAIResponses {
					for _, i := range out.Output {
						if i.Type == "function_call" && (i.CallID == "" || i.ID == i.CallID || i.ID == "") {
							t.Fatal(i)
						}
					}
				}
				got, err := wireCodec(dst).DecodeResponse(wire)
				if err != nil {
					t.Fatal(err)
				}
				if got.FinishReason != "tool_calls" || got.ID != "req" || got.Model != "virtual" || got.Usage == nil || got.Usage.Prompt == nil || *got.Usage.Prompt != 9 || got.Usage.Completion == nil || *got.Usage.Completion != 8 || got.Usage.Total != 17 {
					t.Fatalf("response metadata lost: %+v %s", got, wire)
				}
				var text, think string
				var ids []string
				for _, b := range got.Blocks {
					switch b.Kind {
					case "tool_use":
						ids = append(ids, b.ID)
					case "text":
						text += b.Text
					case "thinking":
						think += b.Text
						if b.Opaque.Data != "" {
							t.Fatal("foreign signature crossed protocol", b)
						}
					}
				}
				if !reflect.DeepEqual(ids, []string{"call_A", "call_B"}) || text != "answer" || think != "thinking" {
					t.Fatalf("%s", wire)
				}
			})
		}
	}
	for _, tc := range []struct {
		args, want string
	}{
		{"", "{}"}, {`{"x":`, `{"raw":"{\"x\":"}`}, {`[1]`, `{"raw":"[1]"}`},
	} {
		block := Block{Kind: blockCall, Data: json.RawMessage(tc.args)}
		completion := int64(7)
		r := Response{Blocks: []Block{block}, FinishReason: finishLength, Usage: &Usage{Completion: &completion, Total: 7}}
		wire, err := wireCodec(AnthropicMessages).EncodeResponse(r, EncodeOpts{})
		if err != nil {
			t.Fatal(err)
		}
		got, err := wireCodec(AnthropicMessages).DecodeResponse(wire)
		if err != nil || len(got.Blocks) != 1 || string(got.Blocks[0].Data) != tc.want || got.FinishReason != finishLength || got.Usage.Total != 7 {
			t.Fatal(string(wire), err)
		}
		if tc.args != "" {
			body, err := wireCodec(AnthropicMessages).EncodeRequest(Request{Messages: []Message{{roleAssistant, r.Blocks}}}, EncodeOpts{})
			if err != nil || !strings.Contains(string(body), tc.want) {
				t.Fatal("malformed tool history", string(body), err)
			}
		}
	}
	wire, err := wireCodec(AnthropicMessages).EncodeResponse(Response{}, EncodeOpts{})
	if err != nil {
		t.Fatal(err)
	}
	empty, err := wireCodec(AnthropicMessages).DecodeResponse(wire)
	if err != nil || len(empty.Blocks) != 1 || empty.Blocks[0].Kind != blockText || empty.Blocks[0].Text != "" {
		t.Fatal(string(wire), err)
	}
}

func TestInclusiveUsageDetails(t *testing.T) {
	for _, tc := range []struct {
		wire                ID
		in                  string
		read, write, reason int64
	}{
		{OpenAIChat, `{"prompt_tokens":4,"completion_tokens":2,"total_tokens":100,"prompt_tokens_details":{"cached_tokens":5,"cache_write_tokens":3},"completion_tokens_details":{"reasoning_tokens":9}}`, 4, 0, 2},
		{OpenAIResponses, `{"input_tokens":4,"output_tokens":2,"input_tokens_details":{"cache_write_tokens":0}}`, -1, 0, -1},
	} {
		u, err := decodeUsage(tc.wire, []byte(tc.in), nil)
		if err != nil {
			t.Fatal(err)
		}
		if u.Total != 6 {
			t.Fatal(u)
		}
		for _, n := range []struct {
			p    *int64
			want int64
		}{{u.CacheRead, tc.read}, {u.CacheWrite, tc.write}, {u.Reasoning, tc.reason}} {
			if n.want < 0 && n.p != nil || n.want >= 0 && (n.p == nil || *n.p != n.want) {
				t.Fatal(tc, u)
			}
		}
	}
}

func TestAnthropicUsageMergesCost(t *testing.T) {
	priorPrompt, priorCompletion := int64(4), int64(2)
	priorCost := 1.25
	prior := &Usage{
		Prompt: &priorPrompt, Completion: &priorCompletion, Total: 6, Cost: &priorCost,
	}

	currentCost := 2.5
	got, err := decodeUsage(AnthropicMessages, []byte(`{"input_tokens":4,"output_tokens":3,"cost":2.5}`), prior)
	if err != nil {
		t.Fatal(err)
	}
	if got.Cost == nil || *got.Cost != currentCost || got.Total != 7 {
		t.Fatalf("merged usage: %+v", got)
	}
}

func TestUsageJSONRoundTripAndPresence(t *testing.T) {
	rerank, err := decodeUsage(OpenAIChat, []byte(`{"total_tokens":12}`), nil)
	if err != nil {
		t.Fatal(err)
	}
	if rerank.Prompt != nil || rerank.Completion != nil || rerank.Total != 12 {
		t.Fatalf("total-only usage invented split: %+v", rerank)
	}
	raw, err := json.Marshal(rerank)
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != `{"total_tokens":12}` {
		t.Fatalf("total-only json = %s", raw)
	}
	var roundTripped Usage
	if err := json.Unmarshal(raw, &roundTripped); err != nil || !reflect.DeepEqual(&roundTripped, rerank) {
		t.Fatalf("total-only round-trip = %+v, err = %v", roundTripped, err)
	}

	zero, err := decodeUsage(OpenAIChat, []byte(`{"prompt_tokens":0,"completion_tokens":0,"total_tokens":0}`), nil)
	if err != nil {
		t.Fatal(err)
	}
	if zero.Prompt == nil || *zero.Prompt != 0 || zero.Completion == nil || *zero.Completion != 0 {
		t.Fatalf("explicit zero lost presence: %+v", zero)
	}
	zeroRaw, err := json.Marshal(zero)
	if err != nil {
		t.Fatal(err)
	}
	if string(zeroRaw) != `{"prompt_tokens":0,"completion_tokens":0,"total_tokens":0}` {
		t.Fatalf("explicit zero json = %s", zeroRaw)
	}

	prompt, completion, cacheRead := int64(10), int64(5), int64(3)
	cost := 0.25
	full := Usage{
		Prompt:     &prompt,
		Completion: &completion,
		Total:      15,
		CacheRead:  &cacheRead,
		Cost:       &cost,
	}
	fullRaw, err := json.Marshal(full)
	if err != nil {
		t.Fatal(err)
	}
	var got Usage
	if err := json.Unmarshal(fullRaw, &got); err != nil || !reflect.DeepEqual(got, full) {
		t.Fatalf("full round-trip = %+v, want %+v, err = %v", got, full, err)
	}
}

func TestObserveNativeConversationMetadata(t *testing.T) {
	for wire, raw := range map[ID]string{
		AnthropicMessages: `{"id":"up","model":"served","content":[{"type":"vendor_custom"}],"stop_reason":"max_tokens","usage":{"input_tokens":2,"cache_creation_input_tokens":1,"output_tokens":4}}`,
		OpenAIResponses:   `{"id":"up","model":"served","output":[{"type":"vendor_custom"}],"status":"incomplete","incomplete_details":{"reason":"max_output_tokens"},"usage":{"input_tokens":3,"output_tokens":4}}`,
	} {
		r, err := Observers()[wire].ObserveResponse([]byte(raw))
		if err != nil || r.ID != "up" || r.Model != "served" || r.Usage == nil || r.Usage.Total != 7 || r.FinishReason != finishLength {
			t.Fatal(wire, r, err)
		}
	}
}

func TestRefusalConversion(t *testing.T) {
	const chat = `{"choices":[{"message":{"role":"assistant","content":null,"refusal":"Sorry"},"finish_reason":"stop"}]}`
	const responses = `{"status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"refusal","refusal":"Sorry"}]}]}`
	const partial = `{"content":[{"type":"text","text":"{"}],"stop_reason":"refusal"}`
	for _, tc := range []struct {
		from, to ID
		body     string
		wantBody []string
	}{
		{OpenAIResponses, OpenAIChat, responses, []string{`"refusal":"Sorry"`, `"finish_reason":"stop"`}},
		{OpenAIChat, AnthropicMessages, chat, []string{`"text":"Sorry"`, `"stop_reason":"refusal"`}},
		{OpenAIChat, OpenAIResponses, chat, []string{`"refusal":"Sorry"`, `"incomplete_details":null`, `"status":"completed"`}},
		{AnthropicMessages, OpenAIChat, partial, []string{`"content":"{"`, `"finish_reason":"content_filter"`}},
		{AnthropicMessages, OpenAIResponses, partial, []string{`"text":"{"`, `"status":"incomplete"`, `"reason":"content_filter"`}},
	} {
		t.Run(string(tc.from)+"_to_"+string(tc.to), func(t *testing.T) {
			src, dst := wireCodec(tc.from), wireCodec(tc.to)
			r, err := src.DecodeResponse([]byte(tc.body))
			if err != nil {
				t.Fatal(err)
			}
			body, err := dst.EncodeResponse(r, EncodeOpts{})
			if err != nil {
				t.Fatal(err)
			}
			for _, want := range tc.wantBody {
				if !bytes.Contains(body, []byte(want)) {
					t.Fatalf("missing %s in %s", want, body)
				}
			}
		})
	}
}

func TestOpenAIErrorEnvelope(t *testing.T) {
	const native = `{ "error": {"message":"denied","code":42}, "request_id":"upstream" }`
	for _, wire := range []ID{OpenAIChat, OpenAIResponses} {
		if got := string(UpstreamErrorEnvelope(wire, 403, []byte(native), true)); got != native {
			t.Fatalf("%s lost native fields: %s", wire, got)
		}
		var wrapped struct {
			Error struct{ Type, Message string }
		}
		raw := UpstreamErrorEnvelope(wire, 403, []byte(`{"message":"denied"}`), true)
		if err := json.Unmarshal(raw, &wrapped); err != nil || wrapped.Error.Type != permissionError || wrapped.Error.Message != "denied" {
			t.Fatal(wire, string(raw), err)
		}
	}
}

func TestAnthropicErrorStatusMapping(t *testing.T) {
	for _, tc := range []struct {
		status int
		want   string
	}{
		{400, "invalid_request_error"},
		{401, "authentication_error"},
		{403, permissionError},
		{404, "not_found_error"},
		{413, "request_too_large"},
		{429, "rate_limit_error"},
		{529, "overloaded_error"},
		{502, "api_error"},
	} {
		for name, raw := range map[string][]byte{
			"local":    ErrorEnvelope(AnthropicMessages, tc.status, "err", "msg"),
			"upstream": UpstreamErrorEnvelope(AnthropicMessages, tc.status, []byte(`{"message":"msg"}`), false),
		} {
			var got struct {
				Type  string
				Error struct{ Type, Message string }
			}
			if err := json.Unmarshal(raw, &got); err != nil || got.Type != evError || got.Error.Type != tc.want {
				t.Fatalf("%s %d: got %s (err=%v), want %s", name, tc.status, raw, err, tc.want)
			}
		}
	}
}

func TestConvertedOverloadKeepsItsType(t *testing.T) {
	const overloaded = `{"error":{"type":"overloaded_error","message":"Overloaded"}}`
	for _, tc := range []struct {
		status    int
		raw, want string
	}{
		{503, overloaded, overloadedError},
		{500, overloaded, overloadedError},
		{503, `{"error":{"type":"server_error","message":"overloaded_error"}}`, "api_error"},
		{429, overloaded, "rate_limit_error"},
		{400, overloaded, invalidRequest},
	} {
		var got struct {
			Error struct{ Type string }
		}
		require.NoError(t, json.Unmarshal(UpstreamErrorEnvelope(AnthropicMessages, tc.status, []byte(tc.raw), false), &got))
		assert.Equal(t, tc.want, got.Error.Type, "%d %s", tc.status, tc.raw)
	}
}

func TestStrictDecodeRejectsImage(t *testing.T) {
	raw := []byte(`{"id":"u","content":[{"type":"image","source":{"type":"url","url":"https://i.example/a.png"}}]}`)
	for _, strict := range []bool{true, false} {
		codec := Codec(wireCodec(AnthropicMessages))
		if strict {
			codec = Strict(codec)
		}
		if _, err := codec.DecodeResponse(raw); (err != nil) != strict {
			t.Fatalf("strict=%t: %v", strict, err)
		}
	}
}

func TestContextOverflowIsRecognizableInEveryDirection(t *testing.T) {
	const openAI = "Your input exceeds the context window of this model."
	const anthropic = "prompt is too long: 213462 tokens > 200000 maximum"
	const vLLM = "This model's maximum context length is 262144 tokens. However, your prompt contains at least 262145 input tokens."

	for _, tc := range []struct {
		name, message    string
		src              ID
		http, body, data string
	}{
		{"chat", openAI, OpenAIChat, `{"error":{"message":"` + openAI + `","type":"invalid_request_error","code":"context_length_exceeded"}}`, "", ""},
		{"vllm", vLLM, OpenAIChat, `{"error":{"message":"` + vLLM + `","type":"BadRequestError","param":"input_tokens","code":400}}`, "", ""},
		{"messages", anthropic, AnthropicMessages, `{"type":"error","error":{"type":"invalid_request_error","message":"` + anthropic + `"}}`, "", ""},
		{"responses", openAI, OpenAIResponses, `{"error":{"message":"` + openAI + `","type":"invalid_request_error","code":"context_length_exceeded"}}`,
			`{"status":"failed","error":{"code":"context_length_exceeded","message":"` + openAI + `"}}`,
			`{"type":"response.failed","response":{"error":{"code":"context_length_exceeded","message":"` + openAI + `"}}}`},
		{"responses error event", openAI, OpenAIResponses, "", "", `{"type":"error","code":"context_length_exceeded","message":"` + openAI + `"}`},
	} {
		for dst := range streamFixtures {
			if dst == tc.src {
				continue
			}

			t.Run(tc.name+" to "+string(dst), func(t *testing.T) {
				check := func(raw []byte) {
					t.Helper()
					var got struct {
						Error struct{ Type, Code, Message string }
					}
					require.NoError(t, json.Unmarshal(raw, &got), string(raw))
					want := tc.message
					if dst == AnthropicMessages {
						if want == openAI {
							want = "prompt is too long: " + want
						}
						assert.Equal(t, "invalid_request_error", got.Error.Type)
						assert.Empty(t, got.Error.Code)
					} else {
						assert.Equal(t, "context_length_exceeded", got.Error.Code)
					}
					assert.Equal(t, want, got.Error.Message)
				}

				if tc.http != "" {
					check(UpstreamErrorEnvelope(dst, 400, []byte(tc.http), false))
				}

				body, data := tc.body, tc.data
				if body == "" {
					body = tc.http
				}
				if body != "" {
					_, err := wireCodec(tc.src).DecodeResponse([]byte(body))
					var upErr *UpstreamError
					require.ErrorAs(t, err, &upErr)
					assert.Equal(t, ContextOverflow, upErr.Code)
					check(ErrorEnvelope(dst, 400, upErr.Code, upErr.Message))
				}

				if data == "" {
					data = tc.http
				}
				enc := wireCodec(dst).NewStreamEncoder(EncodeOpts{})
				err := wireCodec(tc.src).NewStreamDecoder().Push(Frame{Data: []byte(data), HasData: true}, func(ev Event) error {
					return enc.Push(ev, func(f Frame) error {
						frame, err := ParseFrame(f.Raw)
						require.NoError(t, err)
						check(frame.Data)
						if dst == OpenAIResponses {
							assert.JSONEq(t, `"context_length_exceeded"`, field(t, string(frame.Data), "code"))
						}
						return nil
					})
				})
				require.NoError(t, err)
			})
		}
	}
}

func streamedError(t *testing.T, src, dst ID, data string) (kind, code, message string) {
	t.Helper()
	enc := wireCodec(dst).NewStreamEncoder(EncodeOpts{})
	err := wireCodec(src).NewStreamDecoder().Push(Frame{Data: []byte(data), HasData: true}, func(ev Event) error {
		return enc.Push(ev, func(f Frame) error {
			frame, err := ParseFrame(f.Raw)
			require.NoError(t, err)
			var got struct {
				Code, Message string
				Error         struct{ Type, Code, Message string }
			}
			require.NoError(t, json.Unmarshal(frame.Data, &got))
			kind, code, message = got.Error.Type, cmp.Or(got.Error.Code, got.Code), cmp.Or(got.Error.Message, got.Message)

			return nil
		})
	})
	require.NoError(t, err)

	return kind, code, message
}

func TestContextOverflowMessages(t *testing.T) {
	const prefixed = "prompt is too long: "

	for _, tc := range []struct {
		name, message string
		overflow      bool
		forMessages   string // text added for Messages clients
	}{
		{"anthropic", "prompt is too long: 213462 tokens > 200000 maximum", true, ""},
		{"anthropic with output", "input length and `max_tokens` exceed context limit: 187254 + 20000 > 204798, decrease input length or `max_tokens` and try again", true, ""},
		{"vllm", "This model's maximum context length is 32768 tokens. However, your request has 40000 input tokens.", true, ""},
		{"vllm decoder", "The decoder prompt (length 40000) is longer than the maximum model length of 32768. Make sure that `max_model_len` is no smaller than the number of text tokens.", true, prefixed},
		{"vllm decoder without output", "The decoder prompt (length 32768) plus the number of requested output tokens (at least 1) is longer than the maximum model length of 32768. Make sure", true, prefixed},
		{"vllm encoder", "The encoder prompt (length 40000) is longer than the maximum model length of 32768. Make sure", false, ""},
		// A smaller prompt does not fix an output limit that is larger than the context.
		{"vllm output limit", "max_tokens=9999999 cannot be greater than max_model_len=262144.", false, ""},
		{"old vllm output limit", "'max_tokens' or 'max_completion_tokens' is too large: 9999. This model's maximum context length is 4096 tokens and your request has 12 input tokens (9999 > 4096 - 12).", false, ""},
		{"echoed phrase", "1 validation error: {'type': 'string_type', 'input': 'why do I see prompt is too long or maximum context length?'}", false, ""},
		{"echoed sentence", "Invalid value: \"This model's maximum context length is 4096 tokens.\" or \"prompt is too long: 2 tokens > 1 maximum\"", false, ""},
		{"incomplete sentence", "prompt is too long or maximum context length", false, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := json.Marshal(map[string]any{"error": map[string]any{"message": tc.message, "type": "BadRequestError", "code": 400}})
			require.NoError(t, err)

			for _, status := range []int{400, 413, 422, 500} {
				overflow := tc.overflow && (status == 400 || status == 413)
				assert.Equal(t, overflow, strings.Contains(string(UpstreamErrorEnvelope(OpenAIResponses, status, raw, false)), `"code":"context_length_exceeded"`), status)

				var got struct{ Error struct{ Message string } }
				require.NoError(t, json.Unmarshal(UpstreamErrorEnvelope(AnthropicMessages, status, raw, false), &got))
				want := tc.message
				if overflow {
					want = tc.forMessages + want
				}
				assert.Equal(t, want, got.Error.Message, status)
			}

			_, code, _ := streamedError(t, OpenAIChat, OpenAIResponses, string(raw))
			assert.Equal(t, tc.overflow, code == ContextOverflow)
		})
	}

	for _, raw := range []string{
		"prompt is too long: 2 tokens > 1 maximum",
		`{"detail":[{"msg":"bad","input":"prompt is too long: 2 tokens > 1 maximum"}]}`,
	} {
		assert.NotContains(t, string(UpstreamErrorEnvelope(OpenAIResponses, 400, []byte(raw), false)), ContextOverflow)
	}
}

func TestStreamedOverloadKeepsItsType(t *testing.T) {
	const event = `{"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}`
	for src, data := range map[ID]string{
		OpenAIChat:        `{"error":{"type":"overloaded_error","message":"Overloaded"}}`,
		OpenAIResponses:   `{"type":"response.failed","response":{"error":{"type":"overloaded_error","message":"Overloaded"}}}`,
		AnthropicMessages: event, // A response policy re-encodes the stream.
	} {
		kind, _, message := streamedError(t, src, AnthropicMessages, data)
		assert.Equal(t, "overloaded_error", kind, src)
		assert.Equal(t, "Overloaded", message, src)
	}

	for _, dst := range []ID{OpenAIChat, OpenAIResponses} {
		_, code, _ := streamedError(t, AnthropicMessages, dst, event)
		assert.Equal(t, upstreamError, code, dst)
	}

	kind, _, _ := streamedError(t, OpenAIChat, AnthropicMessages, `{"error":{"type":"server_error","message":"overloaded_error"}}`)
	assert.Equal(t, "api_error", kind)
}
