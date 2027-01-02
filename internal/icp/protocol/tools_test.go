package protocol

import (
	"encoding/json"
	"fmt"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const codexTools = `[
	{"type":"function","name":"exec_command","strict":false,"parameters":{"type":"object"}},
	{"type":"custom","name":"apply_patch","description":"Edit files.","format":{"type":"grammar","syntax":"lark","definition":"start: patch"}},
	{"type":"namespace","name":"mcp__demo","description":"d","tools":[
		{"type":"function","name":"lookup","parameters":{"type":"object"}},{"type":"custom","name":"raw","description":"r"}]},
	{"type":"tool_search","execution":"client","description":"find","parameters":{"type":"object","properties":{"query":{"type":"string"}}}},
	{"type":"tool_search","execution":"server"},
	{"type":"web_search","external_web_access":false}]`

const codexHistory = `{"type":"message","role":"user","content":[{"type":"input_text","text":"go"}]},
	{"type":"custom_tool_call","status":"completed","call_id":"c1","name":"apply_patch","input":"*** Begin \"Patch\"\n"},
	{"type":"custom_tool_call_output","call_id":"c1","output":"patched"},
	{"type":"function_call","call_id":"c2","namespace":"mcp__demo","name":"lookup","arguments":"{\"q\":1}"},
	{"type":"function_call_output","call_id":"c2","output":[{"type":"input_text","text":"found"}]},
	{"type":"tool_search_call","call_id":"c3","status":"completed","execution":"client","arguments":{"query":"x"}},
	{"type":"tool_search_output","call_id":"c3","status":"completed","execution":"client","tools":[
		{"type":"namespace","name":"late","tools":[{"type":"function","name":"run","parameters":{"type":"object"}}]},
		{"type":"function","name":"exec_command","parameters":{"type":"object"}}]},
	{"type":"tool_search_call","call_id":null,"execution":"server","arguments":{}},
	{"type":"tool_search_output","call_id":null,"execution":"server","tools":[]},
	{"type":"additional_tools","role":"developer","tools":[{"type":"function","name":"extra"}]}`

func TestCodexRequestToFunctionTools(t *testing.T) {
	raw := `{"model":"m","tool_choice":{"type":"custom","name":"apply_patch"},"tools":` + codexTools + `,"input":[` + codexHistory + `]}`
	wantNames := []string{"exec_command", "apply_patch", "mcp__demo__lookup", "mcp__demo__raw", "tool_search", "late__run", "extra"}

	body, dropped := convertRequest(t, OpenAIResponses, OpenAIChat, raw)
	var chat struct {
		Tools []struct{ Function Tool }
	}
	require.NoError(t, json.Unmarshal([]byte(body), &chat))
	var names []string
	for _, tool := range chat.Tools {
		names = append(names, tool.Function.Name)
	}
	assert.Equal(t, wantNames, names)
	assert.Contains(t, chat.Tools[1].Function.Description, "lark grammar:\nstart: patch")
	assert.JSONEq(t, `{"type":"function","function":{"name":"apply_patch"}}`, field(t, body, "tool_choice"))
	assert.ElementsMatch(t, []string{"tools.tool_search", "tools.web_search", "input.tool_search_call", "input.tool_search_output"}, dropped)
	assert.JSONEq(t, `[{"role":"user","content":"go"},
		{"role":"assistant","content":null,"tool_calls":[{"id":"c1","type":"function","function":{"name":"apply_patch","arguments":"{\"input\":\"*** Begin \\\"Patch\\\"\\n\"}"}}]},
		{"role":"tool","tool_call_id":"c1","content":"patched"},
		{"role":"assistant","content":null,"tool_calls":[{"id":"c2","type":"function","function":{"name":"mcp__demo__lookup","arguments":"{\"q\":1}"}}]},
		{"role":"tool","tool_call_id":"c2","content":"found"},
		{"role":"assistant","content":null,"tool_calls":[{"id":"c3","type":"function","function":{"name":"tool_search","arguments":"{\"query\":\"x\"}"}}]},
		{"role":"tool","tool_call_id":"c3","content":"Tools now available: late__run, exec_command"}]`, field(t, body, "messages"))

	body, _ = convertRequest(t, OpenAIResponses, AnthropicMessages, raw)
	var anthropic struct {
		Tools    []struct{ Name string }
		Messages []struct{ Content []contentPart }
	}
	require.NoError(t, json.Unmarshal([]byte(body), &anthropic))
	names = nil
	for _, tool := range anthropic.Tools {
		names = append(names, tool.Name)
	}
	assert.Equal(t, wantNames, names)
	assert.JSONEq(t, `{"input":"*** Begin \"Patch\"\n"}`, string(anthropic.Messages[1].Content[0].Input))
	assert.JSONEq(t, `{"query":"x"}`, string(anthropic.Messages[5].Content[0].Input))
}

func TestAllowedTools(t *testing.T) {
	const chatTools = `"messages":[{"role":"assistant","tool_calls":[{"id":"c","type":"function","function":{"name":"b","arguments":"{}"}}]},{"role":"tool","tool_call_id":"c","content":"r"}],
		"tools":[{"type":"function","function":{"name":"a"}},{"type":"function","function":{"name":"b"}},{"type":"custom","custom":{"name":"sql"}}]`
	const responsesTools = `"tools":` + codexTools + `,"input":[` + codexHistory + `]`
	hosted := []string{"tools.tool_search", "tools.web_search", "input.tool_search_call", "input.tool_search_output"}

	for _, tc := range []struct {
		name         string
		from         ID
		body, choice string
		want         []string
		mode         string
		dropped      []string
	}{
		{"chat", OpenAIChat, chatTools, `{"type":"allowed_tools","allowed_tools":{"mode":"required","tools":[{"type":"function","function":{"name":"a"}},{"type":"custom","custom":{"name":"sql"}}]}}`,
			[]string{"a", "sql"}, choiceRequired, nil},
		{"responses", OpenAIResponses, responsesTools, `{"type":"allowed_tools","mode":"auto","tools":[{"type":"custom","name":"apply_patch"},{"type":"function","name":"lookup","namespace":"mcp__demo"},
			{"type":"tool_search"},{"type":"web_search"},{"type":"mcp","server_label":"s","name":"exec_command"},{"type":"future","name":{}}]}`,
			[]string{"apply_patch", "mcp__demo__lookup", "tool_search"}, optionAuto, hosted},
		{"tools that input items add", OpenAIResponses, responsesTools, `{"type":"allowed_tools","mode":"required","tools":[{"type":"function","name":"run","namespace":"late"},{"type":"function","name":"extra"}]}`,
			[]string{"late__run", "extra"}, choiceRequired, hosted},
		{"only hosted tools", OpenAIResponses, responsesTools, `{"type":"allowed_tools","mode":"required","tools":[{"type":"web_search"}]}`,
			nil, "", append([]string{"tool_choice"}, hosted...)},
		{"unknown name", OpenAIChat, chatTools, `{"type":"allowed_tools","allowed_tools":{"mode":"required","tools":[{"type":"function","function":{"name":"x"}}]}}`,
			nil, "", []string{"tool_choice"}},
		{"no list", OpenAIChat, chatTools, `{"type":"allowed_tools","allowed_tools":{"mode":"auto"}}`, nil, "", []string{"tool_choice"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := `{"model":"m","parallel_tool_calls":false,"tool_choice":` + tc.choice + `,` + tc.body + `}`
			env, err := Inspect([]byte(raw))
			require.NoError(t, err)
			req, err := wireCodec(tc.from).DecodeRequest(env)
			require.NoError(t, err)
			var names []string
			for _, tool := range req.Tools {
				names = append(names, tool.Name)
			}
			assert.Equal(t, tc.want, names)

			body, dropped := convertRequest(t, tc.from, AnthropicMessages, raw)
			assert.ElementsMatch(t, tc.dropped, dropped)
			assert.Contains(t, field(t, body, "messages"), `"tool_use"`, "history calls stay")
			if tc.want == nil {
				assert.Empty(t, field(t, body, "tools"))
				assert.Empty(t, field(t, body, "tool_choice"))

				return
			}
			assert.JSONEq(t, fmt.Sprintf(`{"type":%q,"disable_parallel_tool_use":true}`, map[string]string{optionAuto: "auto", choiceRequired: "any"}[tc.mode]), field(t, body, "tool_choice"))
		})
	}
}

func TestFlatToolName(t *testing.T) {
	assert.Equal(t, "run", flatToolName("", "run"))
	assert.Equal(t, "run", flatToolName("functions", "run"))
	assert.Equal(t, "mcp__a__run", flatToolName("mcp__a__", "run"))
	long := flatToolName(strings.Repeat("n", 60), "first")
	assert.Len(t, long, maxToolName)
	assert.NotEqual(t, long, flatToolName(strings.Repeat("n", 60), "second"))
	assert.Regexp(t, `^a_b__c_[0-9a-f]{8}$`, flatToolName("a.b", "c"))
}

func TestCustomInputDeltas(t *testing.T) {
	for _, tc := range []struct{ arguments, want string }{
		{`{"input":"a\n\"b\"\\ \u00e9 \ud83d\ude00 中\/"}`, "a\n\"b\"\\ é 😀 中/"},
		{` { "input" : "x" } `, "x"},
		{`{"input":"\ud83d x\ud83d\u0041"}`, "\uFFFD x\uFFFDA"},
		{"{\"input\":\"raw\nnewline\"}", "raw\nnewline"},
		{`{"input":"bad \' escape \uZZ11"}`, `bad \' escape \uZZ11`},
		{`{"input":"cut \u00`, `cut \u00`},
		{`{"input":{"a":1}}`, `{"a":1}`},
		{`{"patch":"p"}`, "p"},
		{`{"why":"w","input":"late"}`, "late"},
		{`{"a":1,"b":2}`, `{"a":1,"b":2}`},
		{`"text"`, "text"},
		{"*** Begin Patch", "*** Begin Patch"},
		{`{}`, ""},
		{``, ""},
	} {
		assert.Equal(t, tc.want, customText(tc.arguments), tc.arguments)
		for size := 1; size < 7; size++ {
			var c customInput
			var got strings.Builder
			for rest := tc.arguments; rest != ""; {
				n := min(size, len(rest))
				got.WriteString(c.push(rest[:n]))
				rest = rest[n:]
			}
			got.WriteString(c.close())
			assert.Equal(t, tc.want, got.String(), "%s in pieces of %d", tc.arguments, size)
		}
	}
	for _, text := range []string{"", "a<b>&\u2028\x01\n\t\"\\", "*** Begin Patch\n+\"x\"\n"} {
		assert.Equal(t, text, customText(customArguments(text)))
	}
}

func declaredTools(t *testing.T, wire ID, tools string) map[string]ToolRef {
	t.Helper()
	set := toolSet{wire: wire, dropped: new(Dropped)}
	_, err := set.add(json.RawMessage(tools), "")
	require.NoError(t, err)

	return Request{Tools: set.tools}.ToolRefs()
}

func TestResponseRestoresClientTools(t *testing.T) {
	const upstream = `{"id":"u","choices":[{"finish_reason":"tool_calls","message":{"role":"assistant","tool_calls":[
		{"id":"c1","type":"function","function":{"name":"apply_patch","arguments":"{\"input\":\"p\\n\"}"}},
		{"id":"c2","type":"function","function":{"name":"mcp__demo__lookup","arguments":"{}"}},
		{"id":"c3","type":"function","function":{"name":"mcp__demo__raw","arguments":"{\"input\":\"r\"}"}},
		{"id":"c4","type":"function","function":{"name":"tool_search","arguments":"{\"query\":\"q\"}"}},
		{"id":"c5","type":"function","function":{"name":"exec_command","arguments":"{}"}}]}}]}`

	decoded, err := wireCodec(OpenAIChat).DecodeResponse([]byte(upstream))
	require.NoError(t, err)
	body, err := wireCodec(OpenAIResponses).EncodeResponse(decoded, EncodeOpts{ID: "r", ToolRefs: declaredTools(t, OpenAIResponses, codexTools)})
	require.NoError(t, err)
	const want = `[
		{"id":"ctc_r_0","status":"completed","type":"custom_tool_call","call_id":"c1","name":"apply_patch","input":"p\n"},
		{"id":"fc_r_1","status":"completed","type":"function_call","call_id":"c2","namespace":"mcp__demo","name":"lookup","arguments":"{}"},
		{"id":"ctc_r_2","status":"completed","type":"custom_tool_call","call_id":"c3","namespace":"mcp__demo","name":"raw","input":"r"},
		{"id":"tsc_r_3","status":"completed","type":"tool_search_call","call_id":"c4","execution":"client","arguments":{"query":"q"}},
		{"id":"fc_r_4","status":"completed","type":"function_call","call_id":"c5","name":"exec_command","arguments":"{}"}]`
	assert.JSONEq(t, want, field(t, string(body), "output"))

	// A hooked native relay decodes and encodes without the request's tools.
	native, err := wireCodec(OpenAIResponses).DecodeResponse(body)
	require.NoError(t, err)
	again, err := wireCodec(OpenAIResponses).EncodeResponse(native, EncodeOpts{ID: "r"})
	require.NoError(t, err)
	assert.JSONEq(t, want, field(t, string(again), "output"))
}

// streamThrough decodes frames of one wire and encodes them for another.
func streamThrough(t *testing.T, from, to ID, opts EncodeOpts, frames ...string) []map[string]any {
	t.Helper()
	decoder, encoder := wireCodec(from).NewStreamDecoder(), wireCodec(to).NewStreamEncoder(opts)
	var out []map[string]any
	for _, data := range frames {
		err := decoder.Push(Frame{HasData: true, Data: []byte(data)}, func(ev Event) error {
			return encoder.Push(ev, func(f Frame) error {
				if string(f.Data) == chatDone {
					return nil
				}
				var event map[string]any
				require.NoError(t, json.Unmarshal(f.Data, &event))
				out = append(out, event)

				return nil
			})
		})
		require.NoError(t, err)
	}
	require.NoError(t, decoder.Finish())

	return out
}

// customEvents checks that the events of each custom call agree, and returns the final items.
func customEvents(t *testing.T, events []map[string]any) []any {
	t.Helper()
	deltas, done := map[any]string{}, map[any]any{}
	var items, final []any
	for _, ev := range events {
		switch ev["type"] {
		case "response.custom_tool_call_input.delta":
			deltas[ev["item_id"]] += ev["delta"].(string)
		case "response.custom_tool_call_input.done":
			done[ev["item_id"]] = ev["input"]
		case responseItemDone:
			item := ev["item"].(map[string]any)
			items = append(items, item)
			if item["type"] == itemCustomCall {
				assert.Equal(t, item["input"], deltas[item["id"]])
				assert.Equal(t, item["input"], done[item["id"]])
			}
		case "response.completed":
			final = ev["response"].(map[string]any)["output"].([]any)
		}
	}
	assert.Equal(t, items, final)

	return items
}

func chatToolChunk(index int, id, name, arguments string) string {
	call := wireObject{"index": index, "function": wireObject{"arguments": arguments}}
	if id != "" {
		call["id"], call["type"], call["function"] = id, "function", wireObject{"name": name, "arguments": arguments}
	}
	b, _ := json.Marshal(wireObject{"id": "u", "choices": []any{wireObject{"index": 0, "delta": wireObject{"tool_calls": []any{call}}}}})

	return string(b)
}

func TestStreamRestoresClientTools(t *testing.T) {
	opts := EncodeOpts{ID: "r", ToolRefs: declaredTools(t, OpenAIResponses, codexTools)}
	wantItems := []any{
		map[string]any{"id": "ctc_r_0", "status": "completed", "type": "custom_tool_call", "call_id": "c1", "name": "apply_patch", "input": "*** \"é\"\n"},
		map[string]any{"id": "fc_r_1", "status": "completed", "type": "function_call", "call_id": "c2", "namespace": "mcp__demo", "name": "lookup", "arguments": "{}"},
		map[string]any{"id": "tsc_r_2", "status": "completed", "type": "tool_search_call", "call_id": "c3", "execution": "client", "arguments": map[string]any{"query": "q"}},
	}

	chat := streamThrough(t, OpenAIChat, OpenAIResponses, opts,
		chatToolChunk(0, "c1", "apply_patch", ""), chatToolChunk(0, "", "", `{"inp`), chatToolChunk(0, "", "", `ut": "*** \`),
		chatToolChunk(0, "", "", `"\u00`), chatToolChunk(0, "", "", `e9\"\n"}`),
		chatToolChunk(1, "c2", "mcp__demo__lookup", ""),
		chatToolChunk(2, "c3", "tool_search", `{"query":`), chatToolChunk(2, "", "", `"q"}`),
		`{"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`, chatDone)
	assert.Equal(t, wantItems, customEvents(t, chat))

	block := func(index int, id, name string, parts ...string) []string {
		out := []string{fmt.Sprintf(`{"type":"content_block_start","index":%d,"content_block":{"type":"tool_use","id":%q,"name":%q,"input":{}}}`, index, id, name)}
		for _, p := range parts {
			out = append(out, fmt.Sprintf(`{"type":"content_block_delta","index":%d,"delta":{"type":"input_json_delta","partial_json":%q}}`, index, p))
		}

		return append(out, fmt.Sprintf(`{"type":"content_block_stop","index":%d}`, index))
	}
	frames := []string{`{"type":"message_start","message":{"id":"u"}}`,
		`{"type":"content_block_start","index":0,"content_block":{"type":"server_tool_use","id":"s","name":"web_search"}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{}"}}`,
		`{"type":"content_block_stop","index":0}`}
	frames = append(frames, block(1, "c1", "apply_patch", `{"input":"*** \"`, `é\"\n"}`)...)
	frames = append(frames, block(2, "c2", "mcp__demo__lookup")...)
	frames = append(frames, block(3, "c3", "tool_search", `{"query":"q"}`)...)
	frames = append(frames, `{"type":"message_delta","delta":{"stop_reason":"tool_use"}}`, `{"type":"message_stop"}`)
	anthropic := streamThrough(t, AnthropicMessages, OpenAIResponses, opts, frames...)
	assert.Equal(t, wantItems, customEvents(t, anthropic))

	// The gateway's own stream must survive the native path that response hooks use.
	frames = nil
	for _, ev := range chat {
		b, err := json.Marshal(ev)
		require.NoError(t, err)
		frames = append(frames, string(b))
	}
	assert.Equal(t, wantItems, customEvents(t, streamThrough(t, OpenAIResponses, OpenAIResponses, EncodeOpts{ID: "r"}, frames...)))

	observer := wireCodec(OpenAIResponses).NewStreamObserver(StreamOptions{})
	for _, data := range frames {
		forward, err := observer.Push(Frame{HasData: true, Data: []byte(data)}, func(Event) error { return nil })
		require.NoError(t, err)
		require.True(t, forward)
	}
	require.NoError(t, observer.Finish())
}

func TestResponsesCustomCallWithoutDeltas(t *testing.T) {
	const added = `{"type":"response.output_item.added","output_index":0,"item":{"type":"custom_tool_call","call_id":"c","name":"p","input":""}}`
	const done = `{"type":"response.output_item.done","output_index":0,"item":{"type":"custom_tool_call","call_id":"c","name":"p","input":"a\"b"}}`
	const end = `{"type":"response.completed","response":{"id":"u"}}`

	for _, frames := range [][]string{{added, done, end}, {done, end}} {
		items := customEvents(t, streamThrough(t, OpenAIResponses, OpenAIResponses, EncodeOpts{ID: "r"}, frames...))
		require.Len(t, items, 1)
		assert.Equal(t, `a"b`, items[0].(map[string]any)["input"])
	}
}

func TestChatCustomTools(t *testing.T) {
	const tools = `[{"type":"custom","custom":{"name":"sql","description":"d","format":{"type":"grammar","grammar":{"syntax":"regex","definition":"s+"}}}}]`
	body, dropped := convertRequest(t, OpenAIChat, OpenAIResponses, `{"model":"m","tools":`+tools+`,"tool_choice":{"type":"custom","custom":{"name":"sql"}},"messages":[
		{"role":"assistant","tool_calls":[{"id":"c","type":"custom","custom":{"name":"sql","input":"select 1"}}]},{"role":"tool","tool_call_id":"c","content":"1"}]}`)
	assert.Empty(t, dropped)
	assert.Contains(t, field(t, body, "tools"), "regex grammar")
	assert.JSONEq(t, `{"type":"function","name":"sql"}`, field(t, body, "tool_choice"))
	assert.JSONEq(t, `[{"type":"function_call","call_id":"c","name":"sql","arguments":"{\"input\":\"select 1\"}"},
		{"type":"function_call_output","call_id":"c","output":"1"}]`, field(t, body, "input"))

	opts := EncodeOpts{ID: "r", ToolRefs: declaredTools(t, OpenAIChat, tools)}
	const call = `{"id":"c","type":"custom","custom":{"name":"sql","input":"a\n"}}`
	response, err := wireCodec(OpenAIResponses).DecodeResponse([]byte(`{"id":"u","status":"completed","output":[{"type":"function_call","call_id":"c","name":"sql","arguments":"{\"input\":\"a\\n\"}"}]}`))
	require.NoError(t, err)
	encoded, err := wireCodec(OpenAIChat).EncodeResponse(response, opts)
	require.NoError(t, err)
	assert.Contains(t, string(encoded), `"finish_reason":"tool_calls"`)
	native, err := wireCodec(OpenAIChat).DecodeResponse(encoded)
	require.NoError(t, err)
	encoded, err = wireCodec(OpenAIChat).EncodeResponse(native, EncodeOpts{})
	require.NoError(t, err)
	var chat struct {
		Choices []struct {
			Message struct {
				Calls []json.RawMessage `json:"tool_calls"`
			}
		}
	}
	require.NoError(t, json.Unmarshal(encoded, &chat))
	assert.JSONEq(t, call, string(chat.Choices[0].Message.Calls[0]))

	input := func(events []map[string]any) string {
		var text strings.Builder
		for _, ev := range events {
			delta := ev["choices"].([]any)[0].(map[string]any)["delta"].(map[string]any)
			calls, _ := delta["tool_calls"].([]any)
			for _, c := range calls {
				custom := c.(map[string]any)["custom"].(map[string]any)
				text.WriteString(custom["input"].(string))
			}
		}

		return text.String()
	}
	streamed := streamThrough(t, OpenAIResponses, OpenAIChat, opts,
		`{"type":"response.output_item.added","output_index":0,"item":{"type":"function_call","call_id":"c","name":"sql","arguments":""}}`,
		`{"type":"response.function_call_arguments.delta","output_index":0,"delta":"{\"input\":\"a\\"}`,
		`{"type":"response.function_call_arguments.delta","output_index":0,"delta":"n\"}"}`,
		`{"type":"response.output_item.done","output_index":0,"item":{"type":"function_call","call_id":"c","name":"sql","arguments":"{\"input\":\"a\\n\"}"}}`,
		`{"type":"response.completed","response":{"id":"u"}}`)
	assert.Equal(t, "a\n", input(streamed))

	var frames []string
	for _, ev := range streamed {
		b, _ := json.Marshal(ev)
		frames = append(frames, string(b))
	}
	assert.Equal(t, "a\n", input(streamThrough(t, OpenAIChat, OpenAIChat, EncodeOpts{ID: "r"}, append(frames, chatDone)...)))
}

func TestUpstreamToolNamesAreDistinct(t *testing.T) {
	const first = `{"type":"namespace","name":"a","tools":[{"type":"function","name":"b__c","description":"first"}]}`
	const second = `{"type":"namespace","name":"a__b","tools":[{"type":"function","name":"c","description":"second"}]}`
	const own = `{"type":"function","name":"tool_search","description":"own"}`
	const search = `{"type":"tool_search","execution":"client","description":"search"}`
	const history = `{"type":"function_call","call_id":"1","namespace":"a","name":"b__c","arguments":"{}"},{"type":"function_call_output","call_id":"1","output":"r"},
		{"type":"function_call","call_id":"2","namespace":"a__b","name":"c","arguments":"{}"},{"type":"function_call_output","call_id":"2","output":"r"},
		{"type":"function_call","call_id":"3","name":"tool_search","arguments":"{}"},{"type":"function_call_output","call_id":"3","output":"r"},
		{"type":"tool_search_call","call_id":"4","execution":"client","arguments":{}},{"type":"tool_search_output","call_id":"4","execution":"client","tools":[]}`

	var messages string
	// The same history must convert the same way whatever tools this turn declares.
	for _, declared := range [][]string{{first, second, own, search}, {search, own, second, first}, {first}, {own}} {
		env, err := Inspect([]byte(`{"model":"m","tools":[` + strings.Join(declared, ",") + `],"tool_choice":{"type":"function","name":"tool_search"},"input":[` + history + `]}`))
		require.NoError(t, err)
		req, err := wireCodec(OpenAIResponses).DecodeRequest(env)
		require.NoError(t, err)
		require.Len(t, req.Tools, len(declared))
		body, err := wireCodec(OpenAIChat).EncodeRequest(req, EncodeOpts{})
		require.NoError(t, err)
		if messages == "" {
			messages = field(t, string(body), "messages")
		}
		assert.Equal(t, messages, field(t, string(body), "messages"))

		descriptions := map[string]string{}
		for _, tool := range req.Tools {
			descriptions[tool.Name] = tool.Description
		}
		assert.Len(t, descriptions, len(declared))

		var chat []struct {
			Calls []struct{ Function struct{ Name string } } `json:"tool_calls"`
		}
		require.NoError(t, json.Unmarshal([]byte(messages), &chat))
		for i, want := range []string{"first", "second", "own", "search"} {
			name := chat[2*i].Calls[0].Function.Name
			if got, ok := descriptions[name]; ok {
				assert.Equal(t, want, got, name)
			}
			if want == "own" && descriptions[name] != "" {
				assert.Equal(t, name, req.ToolName)
			}
		}

		for _, tool := range req.Tools {
			response := Response{FinishReason: finishTools, Blocks: []Block{{Kind: blockCall, ID: "c", Name: tool.Name, Data: json.RawMessage(`{}`)}}}
			raw, err := wireCodec(OpenAIResponses).EncodeResponse(response, EncodeOpts{ToolRefs: req.ToolRefs()})
			require.NoError(t, err)
			var out []struct{ Type, Namespace, Name string }
			require.NoError(t, json.Unmarshal([]byte(field(t, string(raw), "output")), &out))
			want := map[string]struct{ Type, Namespace, Name string }{
				"first": {itemCall, "a", "b__c"}, "second": {itemCall, "a__b", "c"},
				"own": {itemCall, "", "tool_search"}, "search": {itemSearchCall, "", ""},
			}[tool.Description]
			assert.Equal(t, want, out[0])
		}
	}

	// Chat and Messages have no tool_search type, so a function may use the name.
	body, _ := convertRequest(t, OpenAIChat, OpenAIResponses, `{"model":"m","messages":[],"tools":[{"type":"function","function":{"name":"tool_search"}}]}`)
	assert.Contains(t, field(t, body, "tools"), `"name":"tool_search"`)
}

func TestToolNameConflictIsReported(t *testing.T) {
	const raw = `{"model":"m","input":[],"tools":[{"type":"custom","name":"p","description":"kept"},{"type":"custom","name":"p"},%s]}`

	body, dropped := convertRequest(t, OpenAIResponses, OpenAIChat, fmt.Sprintf(raw, `{"type":"function","name":"p"}`))
	assert.Equal(t, []string{"tools.name_conflict"}, dropped)
	assert.Equal(t, 1, strings.Count(field(t, body, "tools"), `"name":"p"`))

	_, dropped = convertRequest(t, OpenAIResponses, OpenAIChat, fmt.Sprintf(raw, `{"type":"function","name":"q"}`))
	assert.Empty(t, dropped)
}

func TestCustomInputOfAnotherShapeStaysLinear(t *testing.T) {
	const size = 256 << 10
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	var c customInput
	c.push(`{"patch":"`)
	for range size / 4 {
		c.push("abcd")
	}
	c.push(`"}`)
	got := c.close()
	runtime.ReadMemStats(&after)

	assert.Equal(t, strings.Repeat("abcd", size/4), got)
	assert.Less(t, after.TotalAlloc-before.TotalAlloc, uint64(32*size))
}

func TestToolNamespaceNameIsBounded(t *testing.T) {
	for length, ok := range map[int]bool{maxNamespace: true, maxNamespace + 1: false} {
		set := toolSet{wire: OpenAIResponses, dropped: new(Dropped)}
		_, err := set.add(json.RawMessage(`[{"type":"namespace","name":"`+strings.Repeat("n", length)+`","tools":[{"type":"function","name":"f"}]}]`), "")
		assert.Equal(t, ok, err == nil, length)
	}
}
