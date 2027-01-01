package protocol

import (
	"bytes"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
)

func TestRequestConversions(t *testing.T) {
	samples := map[ID]string{
		OpenAIChat:        `{"model":"m","stream":true,"temperature":0,"tool_choice":{"type":"function","function":{"name":"f"}},"parallel_tool_calls":false,"tools":[{"type":"function","function":{"name":"f","parameters":{"type":"object"}}}],"messages":[{"role":"developer","content":"rules"},{"role":"assistant","reasoning":"thought","tool_calls":[{"id":"c1","function":{"name":"f","arguments":""}},{"id":"c2","function":{"name":"f","arguments":"null"}}]},{"role":"tool","tool_call_id":"c1","content":"one"},{"role":"tool","tool_call_id":"c2","content":"two"},{"role":"user","content":[{"type":"image_url","image_url":{"url":"https://images.example/i.png"}},{"type":"text","text":"next"}]}]}`,
		AnthropicMessages: `{"model":"m","stream":true,"temperature":0,"tool_choice":{"type":"tool","name":"f","disable_parallel_tool_use":true},"tools":[{"name":"f","input_schema":{"type":"object"}}],"system":[{"type":"text","text":"rules"}],"messages":[{"role":"assistant","content":[{"type":"thinking","thinking":"thought","signature":"signed"},{"type":"tool_use","id":"c1","name":"f","input":null},{"type":"tool_use","id":"c2","name":"f"}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"c1","content":"one","is_error":true},{"type":"tool_result","tool_use_id":"c2","content":"two"},{"type":"image","source":{"type":"url","url":"https://images.example/i.png"}},{"type":"text","text":"next"}]}]}`,
		OpenAIResponses:   `{"model":"m","stream":true,"temperature":0,"tool_choice":{"type":"function","name":"f"},"tools":[{"type":"function","name":"f","parameters":{"type":"object"}}],"parallel_tool_calls":false,"instructions":"rules","input":[{"type":"reasoning","summary":[{"text":"thought"}],"encrypted_content":"cipher"},{"type":"function_call","id":"fc1","call_id":"c1","name":"f","arguments":"null"},{"type":"function_call","id":"fc2","call_id":"c2","name":"f","arguments":"{}"},{"type":"function_call_output","call_id":"c1","output":"one"},{"type":"function_call_output","call_id":"c2","output":"two"},{"role":"user","content":[{"type":"input_image","image_url":"https://images.example/i.png"},{"type":"input_text","text":"next"}]}]}`,
	}
	for from, raw := range samples {
		env, err := Inspect([]byte(raw))
		if err != nil {
			t.Fatal(err)
		}
		req, err := wireCodec(from).DecodeRequest(env)
		if err != nil {
			t.Fatal(from, err)
		}
		for to := range samples {
			if from == to {
				continue
			}
			t.Run(string(from)+"_to_"+string(to), func(t *testing.T) {
				b, err := wireCodec(to).EncodeRequest(req, EncodeOpts{IncludeUsage: true, Defaults: map[string]json.RawMessage{"temperature": []byte("0.7")}})
				if err != nil {
					t.Fatal(err)
				}
				wire := string(b)
				for _, want := range []string{"rules", "https://images.example/i.png", "next", `"temperature":0`} {
					if !strings.Contains(wire, want) {
						t.Fatal(wire)
					}
				}
				for _, id := range []string{"c1", "c2"} {
					if strings.Count(wire, `"`+id+`"`) != 2 {
						t.Fatal(wire)
					}
				}
				emptyArgs := `"arguments":"{}"`
				if to == AnthropicMessages {
					emptyArgs = `"input":{}`
				}
				if strings.Count(wire, emptyArgs) != 2 {
					t.Fatalf("empty arguments: %s", wire)
				}
				if to == AnthropicMessages {
					if !strings.Contains(wire, `{"thinking":"thought","type":"thinking"}`) || strings.Contains(wire, "cipher") || !strings.Contains(wire, `"disable_parallel_tool_use":true`) || !strings.Contains(wire, `"max_tokens":4096`) {
						t.Fatal(wire)
					}
				} else if !strings.Contains(wire, "thought") || !strings.Contains(wire, `"parallel_tool_calls":false`) {
					t.Fatal(wire)
				}
				if to == OpenAIResponses && (!strings.Contains(wire, `"strict":false`) || !strings.Contains(wire, `"store":false`)) {
					t.Fatal(wire)
				}
				if from == AnthropicMessages && !strings.Contains(wire, "Tool error: one") {
					t.Fatal(wire)
				}
				if to == OpenAIChat {
					var chat struct {
						Messages []struct {
							Role    string
							Content json.RawMessage
						}
					}
					if err := json.Unmarshal(b, &chat); err != nil {
						t.Fatal(err)
					}
					n := len(chat.Messages)
					if n < 3 || chat.Messages[n-3].Role != "tool" || chat.Messages[n-2].Role != "tool" || chat.Messages[n-1].Role != "user" || !strings.Contains(wire, `"include_usage":true`) {
						t.Fatal(wire)
					}
				}
			})
		}
	}
}

func TestAnthropicToolInputCompactsBeforeCrossWireArguments(t *testing.T) {
	raw := `{"model":"m","messages":[{"role":"assistant","content":[{"type":"tool_use","id":"call-1","name":"shell","input":{"z": 1, "command": "echo  hello && ls > /tmp/x", "a": 2}}]},{"role":"user","content":"next"}]}`
	env, err := Inspect([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	request, err := wireCodec(AnthropicMessages).DecodeRequest(env)
	if err != nil {
		t.Fatal(err)
	}
	body, err := wireCodec(OpenAIChat).EncodeRequest(request, EncodeOpts{})
	if err != nil {
		t.Fatal(err)
	}
	var chat struct {
		Messages []struct {
			ToolCalls []struct {
				Function struct {
					Arguments string
				}
			} `json:"tool_calls"`
		}
	}
	if err := json.Unmarshal(body, &chat); err != nil {
		t.Fatal(err)
	}
	if got := chat.Messages[0].ToolCalls[0].Function.Arguments; got != `{"z":1,"command":"echo  hello && ls > /tmp/x","a":2}` {
		t.Fatalf("arguments = %q", got)
	}
}

func TestSignedThinkingHistory(t *testing.T) {
	req := Request{Messages: []Message{
		{Role: "user", Blocks: []Block{{Kind: "text", Text: "first"}}},
		{Role: "assistant", Blocks: []Block{{Kind: "thinking", Opaque: Opaque{Wire: OpenAIResponses, Data: "foreign"}}}},
		{Role: "user", Blocks: []Block{{Kind: "text", Text: "second"}}},
		{Role: "assistant", Blocks: []Block{{Kind: "thinking", Opaque: Opaque{Wire: AnthropicMessages, Data: "signature"}, Text: "trusted"},
			{Kind: "redacted_thinking", Opaque: Opaque{Wire: AnthropicMessages, Data: "encrypted"}}, {Kind: "text", Text: "answer"}}},
	}}
	b, err := wireCodec(AnthropicMessages).EncodeRequest(req, EncodeOpts{})
	if err != nil || bytes.Contains(b, []byte("foreign")) || !bytes.Contains(b, []byte("trusted")) || !bytes.Contains(b, []byte("encrypted")) || !bytes.Contains(b, []byte("answer")) {
		t.Fatal(string(b), err)
	}
	var got struct {
		Messages []struct {
			Role    string
			Content []struct{ Text string }
		}
	}
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Messages) != 2 || got.Messages[0].Role != "user" || got.Messages[1].Role != "assistant" {
		t.Fatal(string(b))
	}
	parts := got.Messages[0].Content
	if len(parts) != 2 || parts[0].Text != "first" || parts[1].Text != "second" {
		t.Fatal(parts)
	}
}

func TestUnsupportedRequestFeatures(t *testing.T) {
	const invalid = "invalid request"
	for _, tc := range []struct {
		wire    ID
		feature string
	}{
		{OpenAIResponses, `"previous_response_id":""`}, {OpenAIResponses, `"conversation":""`},
		{OpenAIResponses, `"previous_response_id":"resp"`}, {OpenAIResponses, `"input":[{"type":"item_reference","id":"item"}]`},
		{OpenAIResponses, `"store":true`}, {OpenAIResponses, `"background":true`}, {OpenAIResponses, `"conversation":"id"`},
	} {
		e, err := Inspect([]byte("{" + tc.feature + "}"))
		if err != nil {
			t.Fatal(err)
		}
		_, crossErr := wireCodec(tc.wire).DecodeRequest(e)
		var unsupported *UnsupportedError
		if !errors.As(crossErr, &unsupported) || !errors.As(ValidateRequest(tc.wire, e), &unsupported) {
			t.Fatal(tc, crossErr)
		}
	}
	for _, tc := range []struct {
		wire               ID
		field, value, want string
	}{
		{OpenAIChat, "response_format", `{"type":"json_object"}`, ""},
		{OpenAIChat, "response_format", `{"type":"text"}`, ""},
		{OpenAIResponses, "text", `{"format":{"type":"json_schema"}}`, invalid},
		{OpenAIResponses, "text", `{"format":{"type":"text"},"verbosity":"high"}`, ""},
		{OpenAIResponses, "text", `{"format":{"type":"text"},"verbosity":null}`, ""},
		{AnthropicMessages, "output_config", `{"format":{"type":"json_schema"}}`, invalid},
		{AnthropicMessages, "output_config", `{"future_option":true}`, ""},
		{OpenAIChat, "response_format", `{}`, invalid},
		{OpenAIChat, "response_format", `{"type":null}`, invalid},
		{OpenAIChat, "response_format", `{"type":1}`, invalid},
		{OpenAIChat, "response_format", `{"type":"unknown"}`, "response_format.type"},
		{OpenAIChat, "response_format", `{"type":"json_object","schema":{}}`, "response_format.schema"},
		{OpenAIChat, "response_format", `{"type":"json_schema","json_schema":{"name":"n","schema":null}}`, invalid},
		{OpenAIResponses, "text", `{"format":{"type":"json_schema","name":"n","schema":[]}}`, invalid},
		{OpenAIResponses, "text", `{"format":{"type":"json_schema","schema":{}}}`, invalid},
		{OpenAIResponses, "text", `{"verbosity":""}`, ""},
		{AnthropicMessages, "output_config", `{"format":{"type":"text"}}`, ""},
		{OpenAIResponses, "reasoning", `{"summary":"verbose"}`, ""},
		{OpenAIResponses, "reasoning", `{"effort":7}`, ""},
		{OpenAIResponses, "reasoning", `{"effort":{}}`, invalid},
		{OpenAIResponses, "text", `"low"`, invalid},
		{AnthropicMessages, "thinking", `{"type":"enabled","budget_tokens":"many"}`, invalid},
		{OpenAIResponses, "include", `["reasoning.encrypted_content","file_search_call.results"]`, ""},
		{OpenAIResponses, "include", `["message.output_text.logprobs"]`, "include"},
		{OpenAIResponses, "truncation", `"auto"`, ""},
		{OpenAIResponses, "max_tool_calls", "1", ""},
		{OpenAIResponses, "prompt", `{"id":"p"}`, "prompt"},
		{OpenAIChat, "modalities", `["audio","text"]`, "modalities"},
		{OpenAIChat, "function_call", `"auto"`, "function_call"},
		{OpenAIChat, "logprobs", "true", "logprobs"},
		{OpenAIChat, "top_logprobs", "1", "top_logprobs"},
		{OpenAIChat, "logit_bias", `{"42":-1}`, "logit_bias"},
		{OpenAIChat, "service_tier", `"priority"`, ""},
		{OpenAIChat, "verbosity", `"low"`, ""},
		{OpenAIChat, "prediction", `{"type":"content","content":"x"}`, ""},
		{OpenAIChat, "store", "true", ""},
		{OpenAIChat, "audio", `{"voice":"v"}`, "audio"},
		{OpenAIChat, "functions", `[]`, "functions"},
		{OpenAIChat, "web_search_options", `{}`, "web_search_options"},
		{AnthropicMessages, "context_management", `{"edits":[{}]}`, ""},
		{AnthropicMessages, "container", `"container-id"`, ""},
		{AnthropicMessages, "mcp_servers", `[{"name":"search"}]`, ""},
	} {
		env, err := Inspect([]byte(`{"messages":[],"input":[],"` + tc.field + `":` + tc.value + `}`))
		if err != nil {
			t.Fatal(err)
		}
		_, err = wireCodec(tc.wire).DecodeRequest(env)
		var unsupported *UnsupportedError
		got := ""
		if errors.As(err, &unsupported) {
			got = unsupported.Feature
		} else if err != nil {
			got = invalid
		}
		if got != tc.want {
			t.Fatalf("%s %s: got %q (%v), want %q", tc.wire, tc.value, got, err, tc.want)
		}
		native, err := RewriteSame(tc.wire, env, nil)
		if err != nil || !bytes.Contains(native, []byte(tc.value)) {
			t.Fatal(tc, string(native), err)
		}
	}
}

func TestChatMultiChoiceConversion(t *testing.T) {
	e, err := Inspect([]byte(`{"model":"m","messages":[],"n":2}`))
	if err != nil {
		t.Fatal(err)
	}
	_, err = wireCodec(OpenAIChat).DecodeRequest(e)
	var unsupported *UnsupportedError
	if !errors.As(err, &unsupported) {
		t.Fatal("multi-choice Chat cannot convert to a single message", err)
	}
}

func TestImageSources(t *testing.T) {
	for _, url := range []string{"data:image/png;base64,YWJj", "http://example.test/a", "file:///tmp/a"} {
		body := `{"messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"` + url + `"}}]}]}`
		e, err := Inspect([]byte(body))
		if err != nil {
			t.Fatal(err)
		}
		req, err := wireCodec(OpenAIChat).DecodeRequest(e)
		if strings.HasPrefix(url, "file:") {
			if err != nil || len(req.Messages[0].Blocks) != 1 || req.Messages[0].Blocks[0].Text != omittedContent || !slices.Contains(*req.Dropped, "content.image_url") {
				t.Fatal("unsafe image URL", req, err)
			}
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		b, err := wireCodec(AnthropicMessages).EncodeRequest(req, EncodeOpts{})
		if err != nil {
			t.Fatal(err)
		}
		a, err := Inspect(b)
		if err != nil {
			t.Fatal(err)
		}
		req, err = wireCodec(AnthropicMessages).DecodeRequest(a)
		if err != nil || req.Messages[0].Blocks[0].Image.DataURL() != url {
			t.Fatal(string(b), err)
		}
	}
}

func TestChatImageURLForms(t *testing.T) {
	for _, tc := range []struct{ image, want string }{
		{`"https://x.example/a.png"`, "https://x.example/a.png"},
		{`{"url":"https://x.example/a.png"}`, "https://x.example/a.png"},
		{`"data:image/png;base64,YWJj"`, "data:image/png;base64,YWJj"},
		{`"file:///etc/passwd"`, ""},
		{`""`, ""},
	} {
		env, err := Inspect([]byte(`{"messages":[{"role":"user","content":[{"type":"text","text":"look"},{"type":"image_url","image_url":` + tc.image + `}]}]}`))
		if err != nil {
			t.Fatal(err)
		}
		req, err := wireCodec(OpenAIChat).DecodeRequest(env)
		if err != nil {
			t.Fatal(tc.image, err)
		}
		blocks := req.Messages[0].Blocks
		if tc.want == "" {
			if len(blocks) != 1 || !slices.Contains(*req.Dropped, "content.image_url") {
				t.Fatal(tc.image, blocks, *req.Dropped)
			}
			continue
		}
		if len(blocks) != 2 || blocks[1].Image.DataURL() != tc.want || len(*req.Dropped) != 0 {
			t.Fatal(tc.image, blocks, *req.Dropped)
		}
	}
}

func TestSamplingAcrossProtocols(t *testing.T) {
	e, err := Inspect([]byte(`{"model":"m","messages":[],"max_completion_tokens":32,"stop":"end","tools":[{"type":"function","function":{"name":"f","strict":true}}]}`))
	if err != nil {
		t.Fatal(err)
	}
	req, err := wireCodec(OpenAIChat).DecodeRequest(e)
	if err != nil {
		t.Fatal(err)
	}
	b, err := wireCodec(AnthropicMessages).EncodeRequest(req, EncodeOpts{Defaults: map[string]json.RawMessage{"max_tokens": json.RawMessage("512")}})
	if err != nil || !bytes.Contains(b, []byte(`"max_tokens":32`)) || !bytes.Contains(b, []byte(`"stop_sequences":["end"]`)) {
		t.Fatal(string(b), err)
	}
	_, err = wireCodec(OpenAIResponses).EncodeRequest(req, EncodeOpts{})
	var unsupported *UnsupportedError
	if !errors.As(err, &unsupported) {
		t.Fatal("Responses cannot implement native stop sequences", err)
	}
	delete(req.Params, paramStop)
	b, err = wireCodec(OpenAIResponses).EncodeRequest(req, EncodeOpts{})
	if err != nil || !bytes.Contains(b, []byte(`"strict":true`)) || !bytes.Contains(b, []byte(`"max_output_tokens":32`)) {
		t.Fatal(string(b), err)
	}
	for _, tc := range []struct {
		wire       ID
		body, want string
	}{
		{OpenAIChat, `"messages":[],"max_tokens":128,"max_completion_tokens":null,"n":null`, `"max_output_tokens":128`},
		{AnthropicMessages, `"messages":[],"system":null,"max_tokens":128`, `"max_tokens":128`},
		{OpenAIResponses, `"input":[],"instructions":null,"max_output_tokens":128`, `"max_tokens":128`},
	} {
		raw := `{"tools":null,"tool_choice":null,"parallel_tool_calls":null,"store":null,"background":null,"stop":null,"temperature":null,` + tc.body + "}"
		env, err := Inspect([]byte(raw))
		if err != nil {
			t.Fatal(err)
		}
		req, err := wireCodec(tc.wire).DecodeRequest(env)
		if err != nil {
			t.Fatal(err)
		}
		target := OpenAIChat
		if tc.wire == OpenAIChat {
			target = OpenAIResponses
		}
		out, err := wireCodec(target).EncodeRequest(req, EncodeOpts{})
		if err != nil || !bytes.Contains(out, []byte(tc.want)) || bytes.Contains(out, []byte("null")) || len(req.Messages) != 0 {
			t.Fatal(string(out), err)
		}
	}
}

func TestChatToolResultImageAfterParallelResults(t *testing.T) {
	const picture = "data:image/png;base64,YWJj"
	r := Request{Messages: []Message{
		{Role: roleUser, Blocks: []Block{{Kind: blockResult, ID: "a", Content: []Block{{Kind: blockImage, Image: parseImageURL(picture)}}}}},
		{Role: roleUser, Blocks: []Block{{Kind: blockResult, ID: "b", Content: []Block{{Kind: blockText, Text: "result"}}}}},
	}}
	raw, err := wireCodec(OpenAIChat).EncodeRequest(r, EncodeOpts{})
	if err != nil {
		t.Fatal(err)
	}
	var chat struct {
		Messages []struct {
			Role    string
			Content json.RawMessage
		}
	}
	if err := json.Unmarshal(raw, &chat); err != nil {
		t.Fatal(err)
	}
	if len(chat.Messages) != 3 || chat.Messages[0].Role != roleTool || string(chat.Messages[0].Content) != `""` || chat.Messages[1].Role != roleTool || chat.Messages[2].Role != roleUser || !bytes.Contains(chat.Messages[2].Content, []byte(picture)) {
		t.Fatal(string(raw))
	}
}

func TestNullableResponseReferences(t *testing.T) {
	env, err := Inspect([]byte(`{"model":"m","input":"hi","store":false,"previous_response_id":null,"conversation":null}`))
	if err != nil {
		t.Fatal(err)
	}
	request, err := wireCodec(OpenAIResponses).DecodeRequest(env)
	if err != nil {
		t.Fatal(err)
	}
	cross, err := wireCodec(OpenAIChat).EncodeRequest(request, EncodeOpts{})
	if err != nil {
		t.Fatal(err)
	}
	same, err := RewriteSame(OpenAIResponses, env, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, body := range [][]byte{same, cross} {
		if bytes.Contains(body, []byte(`"previous_response_id"`)) || bytes.Contains(body, []byte(`"conversation"`)) {
			t.Fatal(string(body))
		}
	}
}

func TestProviderTools(t *testing.T) {
	for _, tc := range []struct {
		wire           ID
		tools, builtin string
	}{
		{OpenAIResponses, `[{"type":"function","name":"f"},{"type":"web_search_preview"}]`, "web_search_preview"},
		{AnthropicMessages, `[{"type":"bash_20250124","name":"bash"}]`, "bash_20250124"},
	} {
		t.Run(string(tc.wire), func(t *testing.T) {
			env, err := Inspect([]byte(`{"messages":[],"input":[],"tools":` + tc.tools + `}`))
			if err != nil {
				t.Fatal(err)
			}
			body, err := RewriteSame(tc.wire, env, nil)
			if err != nil {
				t.Fatal(err)
			}
			var got struct {
				Tools []struct {
					Type   string
					Strict *bool
				}
			}
			if err := json.Unmarshal(body, &got); err != nil {
				t.Fatal(err)
			}
			builtin := got.Tools[len(got.Tools)-1]
			if builtin.Type != tc.builtin || builtin.Strict != nil {
				t.Fatal(string(body))
			}
			if tc.wire == OpenAIResponses && (got.Tools[0].Strict == nil || *got.Tools[0].Strict) {
				t.Fatal(string(body))
			}
			req, err := wireCodec(tc.wire).DecodeRequest(env)
			if err != nil || len(req.Tools) != len(got.Tools)-1 || !slices.Contains(*req.Dropped, "tools."+tc.builtin) {
				t.Fatal(req, err)
			}
		})
	}
}

func TestNativeFileReferences(t *testing.T) {
	for _, tc := range []struct {
		wire                 ID
		field, item, feature string
	}{
		{OpenAIChat, "messages", `{"content":[{"type":"file","file":{"file_id":"f"}}]}`, ""},
		{OpenAIResponses, "input", `{"content":[{"type":"input_image","file_id":"f"}]}`, "file_id"},
		{OpenAIResponses, "input", `{"type":"function_call_output","output":[{"type":"input_file","file_id":"f"}]}`, "file_id"},
		{AnthropicMessages, "messages", `{"content":[{"type":"tool_result","content":[{"type":"document","source":{"type":"file","file_id":"f"}}]}]}`, "source.file_id"},
		{AnthropicMessages, "messages", `{"content":[{"type":"image","source":{"type":"file"}}]}`, "source.file_id"},
		{OpenAIChat, "messages", `{"content":[{"type":"file","file":{"file_data":"data:application/pdf;base64,YQ=="}}]}`, ""},
		{OpenAIResponses, "input", `{"content":[{"type":"input_file","file_url":"https://example.org/x.pdf"}]}`, ""},
		{AnthropicMessages, "messages", `{"content":[{"type":"search_result","source":"https://x.example","title":"t","content":[]}]}`, ""},
		{AnthropicMessages, "messages", `{"content":[{"type":"tool_result","content":[{"type":"search_result","source":"s","title":"t","content":[]}]}]}`, ""},
		{AnthropicMessages, "messages", `{"content":[{"type":"tool_use","input":{"file_id":"business-id"}}]}`, ""},
	} {
		env, err := Inspect([]byte(`{"` + tc.field + `":[` + tc.item + `]}`))
		if err != nil {
			t.Fatal(err)
		}
		_, err = RewriteSame(tc.wire, env, nil)
		var unsupported *UnsupportedError
		if tc.feature == "" && err != nil || tc.feature != "" && (!errors.As(err, &unsupported) || unsupported.Feature != tc.feature) {
			t.Fatal(tc, err)
		}
	}
}

func TestCrossRequestClientDefaults(t *testing.T) {
	for wire, raw := range map[ID]string{
		OpenAIResponses:   `{"input":"hi","include":["reasoning.encrypted_content"],"truncation":"disabled","text":{"verbosity":"medium"},"service_tier":"default"}`,
		OpenAIChat:        `{"messages":[],"n":1,"modalities":["text"],"seed":42,"frequency_penalty":0.2,"presence_penalty":1,"logit_bias":{"23":0},"logprobs":false,"top_logprobs":0}`,
		AnthropicMessages: `{"messages":[],"top_k":40,"mcp_servers":[],"context_management":{},"metadata":{"user_id":"u"}}`,
	} {
		env, err := Inspect([]byte(raw))
		if err != nil {
			t.Fatal(err)
		}
		r, err := wireCodec(wire).DecodeRequest(env)
		if err != nil {
			t.Fatal(wire, err)
		}
		target := OpenAIChat
		if wire == OpenAIChat {
			target = AnthropicMessages
		}
		body, err := wireCodec(target).EncodeRequest(r, EncodeOpts{})
		if err != nil {
			t.Fatal(wire, err)
		}
		out, err := Inspect(body)
		if err != nil {
			t.Fatal(err)
		}
		for key := range env.Fields {
			if key != "messages" && key != "input" && out.Fields[key] != nil {
				t.Fatalf("%s leaked %s to %s", wire, key, body)
			}
		}
	}
}

func TestAnthropicOutputFormatLimits(t *testing.T) {
	for _, tc := range []struct{ format, want string }{
		{`{"type":"json_object"}`, ""},
		{`{"type":"json_schema","name":"bill","description":"in cents","schema":{"description":"in dollars"}}`, `"schema":{"description":"in dollars"}`},
	} {
		env, err := Inspect([]byte(`{"input":"total","text":{"format":` + tc.format + `}}`))
		if err != nil {
			t.Fatal(err)
		}
		req, err := wireCodec(OpenAIResponses).DecodeRequest(env)
		if err != nil {
			t.Fatal(err)
		}
		body, err := wireCodec(AnthropicMessages).EncodeRequest(req, EncodeOpts{})
		var unsupported *UnsupportedError
		if tc.want == "" && !errors.As(err, &unsupported) || tc.want != "" && (err != nil || !strings.Contains(string(body), tc.want)) {
			t.Fatalf("format %s: %s %v", tc.format, body, err)
		}
	}
}

func TestRequestEdgeCases(t *testing.T) {
	t.Run("null tool parameters to anthropic", func(t *testing.T) {
		env, err := Inspect([]byte(`{"input":"hi","tools":[{"type":"function","name":"ping","parameters":null}]}`))
		if err != nil {
			t.Fatal(err)
		}
		req, err := wireCodec(OpenAIResponses).DecodeRequest(env)
		if err != nil {
			t.Fatal(err)
		}
		body, err := wireCodec(AnthropicMessages).EncodeRequest(req, EncodeOpts{})
		if err != nil || !bytes.Contains(body, []byte(`"input_schema":{"type":"object","properties":{}}`)) {
			t.Fatalf("body=%s err=%v", body, err)
		}
	})

	t.Run("unknown chat tool call drops its result", func(t *testing.T) {
		env, err := Inspect([]byte(`{"messages":[{"role":"assistant","content":"a","tool_calls":[{"id":"c1","type":"future"}]},{"role":"tool","tool_call_id":"c1","content":"x"}]}`))
		if err != nil {
			t.Fatal(err)
		}
		req, err := wireCodec(OpenAIChat).DecodeRequest(env)
		if err != nil || len(req.Messages) != 1 || len(req.Messages[0].Blocks) != 1 {
			t.Fatalf("messages=%+v err=%v", req.Messages, err)
		}
	})

	t.Run("image detail preserved between chat and responses", func(t *testing.T) {
		env, err := Inspect([]byte(`{"messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"https://images.example/a.png","detail":"high"}}]}]}`))
		if err != nil {
			t.Fatal(err)
		}
		req, err := wireCodec(OpenAIChat).DecodeRequest(env)
		if err != nil {
			t.Fatal(err)
		}
		respBody, err := wireCodec(OpenAIResponses).EncodeRequest(req, EncodeOpts{})
		if err != nil || !bytes.Contains(respBody, []byte(`"detail":"high"`)) {
			t.Fatalf("responses body=%s err=%v", respBody, err)
		}
		respEnv, err := Inspect(respBody)
		if err != nil {
			t.Fatal(err)
		}
		req2, err := wireCodec(OpenAIResponses).DecodeRequest(respEnv)
		if err != nil {
			t.Fatal(err)
		}
		chatBody, err := wireCodec(OpenAIChat).EncodeRequest(req2, EncodeOpts{})
		if err != nil || !bytes.Contains(chatBody, []byte(`"detail":"high"`)) {
			t.Fatalf("chat body=%s err=%v", chatBody, err)
		}
	})

	t.Run("deterministic max_tokens alias precedence in defaults", func(t *testing.T) {
		env, err := Inspect([]byte(`{"model":"m","messages":[{"role":"user","content":"hi"}]}`))
		if err != nil {
			t.Fatal(err)
		}
		defaults := map[string]json.RawMessage{
			maxTokens:           json.RawMessage(`100`),
			completionMaxTokens: json.RawMessage(`200`),
		}
		for range 10 {
			body, err := RewriteSame(OpenAIChat, env, defaults)
			if err != nil || !bytes.Contains(body, []byte(`"max_completion_tokens":200`)) || bytes.Contains(body, []byte(`"max_tokens"`)) {
				t.Fatalf("body=%s err=%v", body, err)
			}
		}
	})
}
