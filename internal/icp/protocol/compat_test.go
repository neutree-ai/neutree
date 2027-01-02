package protocol

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func convertRequest(t *testing.T, from, to ID, raw string) (string, []string) {
	t.Helper()
	env, err := Inspect([]byte(raw))
	require.NoError(t, err)
	req, err := wireCodec(from).DecodeRequest(env)
	require.NoError(t, err)
	body, err := wireCodec(to).EncodeRequest(req, EncodeOpts{})
	require.NoError(t, err)

	return string(body), *req.Dropped
}

func field(t *testing.T, body, key string) string {
	t.Helper()
	var fields map[string]json.RawMessage
	require.NoError(t, json.Unmarshal([]byte(body), &fields))

	return string(fields[key])
}

func TestAnthropicToChatDropsWhatChatCannotExpress(t *testing.T) {
	const user = `{"role":"user","content":"hi"}`
	const tools = `[{"name":"f","input_schema":{"type":"object"}}]`
	const chatTools = `[{"type":"function","function":{"name":"f","parameters":{"type":"object"}}}]`

	for _, tc := range []struct {
		name, fields, messages string
		wantMessages           string
		want                   map[string]string
		dropped                []string
	}{
		{name: "context management", fields: `"context_management":{"edits":[{"type":"clear_thinking_20251015","keep":"all"}]}`, dropped: []string{"context_management"}},
		{name: "container", fields: `"container":"c"`, dropped: []string{"container"}},
		{name: "mcp servers", fields: `"mcp_servers":[{"type":"url","url":"https://mcp.example","name":"n"}]`, dropped: []string{"mcp_servers"}},
		{name: "service tier", fields: `"service_tier":"standard_only"`, dropped: []string{"service_tier"}},
		{name: "stateful fields of other protocols", fields: `"store":true,"previous_response_id":"r"`, dropped: []string{"previous_response_id", "store"}},
		{name: "output config keys", fields: `"output_config":{"effort":"high","task_budget":{"total":1}}`,
			want: map[string]string{"reasoning_effort": ""}, dropped: []string{"output_config.task_budget", "output_config.effort"}},
		{name: "effort value", fields: `"output_config":{"effort":"ultra"}`, want: map[string]string{"reasoning_effort": ""}, dropped: []string{"output_config.effort"}},
		{name: "format with unsupported key", fields: `"output_config":{"format":{"type":"json_schema","name":"n","schema":{"type":"object"}}}`,
			want:    map[string]string{"response_format": `{"type":"json_schema","json_schema":{"name":"output","schema":{"type":"object"},"strict":true}}`},
			dropped: []string{"output_config.format.name"}},
		{name: "thinking mode", fields: `"thinking":{"type":"future"}`, want: map[string]string{"reasoning_effort": ""}, dropped: []string{"thinking.type"}},
		{name: "thinking keys", fields: `"thinking":{"type":"adaptive","display":"full","budget_tokens":2048,"x":1}`,
			want: map[string]string{"reasoning_effort": ""}, dropped: []string{"thinking.x", "thinking.display", "thinking.budget_tokens", "thinking.type"}},
		{name: "disabled thinking with effort", fields: `"thinking":{"type":"disabled"},"output_config":{"effort":"high"}`,
			want: map[string]string{"reasoning_effort": `"none"`}, dropped: []string{"output_config.effort"}},
		{name: "small budget", fields: `"thinking":{"type":"enabled","budget_tokens":1}`, want: map[string]string{"reasoning_effort": ""}, dropped: []string{"thinking.budget_tokens"}},
		{name: "summary only", fields: `"thinking":{"type":"enabled","display":"summarized"}`, want: map[string]string{"reasoning_effort": ""}, dropped: []string{"thinking.display"}},
		{name: "missing budget", fields: `"thinking":{"type":"enabled"}`, want: map[string]string{"reasoning_effort": ""}},
		{name: "server tools", fields: `"tools":[{"type":"web_search_20250305","name":"web_search","max_uses":5},{"name":"f","input_schema":{"type":"object"}},{"type":"bash_20250124","name":"bash"}],"tool_choice":{"type":"tool","name":"web_search"}`,
			want: map[string]string{"tools": chatTools, "tool_choice": ""}, dropped: []string{"tools.web_search_20250305", "tools.bash_20250124", "tool_choice"}},
		{name: "only server tools", fields: `"tools":[{"type":"web_search_20250305","name":"web_search"}],"tool_choice":{"type":"any","disable_parallel_tool_use":true}`,
			want: map[string]string{"tools": "", "tool_choice": "", "parallel_tool_calls": ""}, dropped: []string{"tools.web_search_20250305"}},
		{name: "remaining tool can still be forced", fields: `"tools":` + tools + `,"tool_choice":{"type":"tool","name":"f"}`,
			want: map[string]string{"tools": chatTools, "tool_choice": `{"type":"function","function":{"name":"f"}}`}},
		{name: "blocks", messages: `{"role":"user","content":[
				{"type":"document","source":{"type":"base64","media_type":"application/pdf","data":"YQ=="}},
				{"type":"search_result","source":"https://x.example","title":"t","content":[{"type":"text","text":"r"}]},
				{"type":"future","text":{"a":1}},{"type":"text","text":"keep"}]},
			{"role":"assistant","content":[{"type":"server_tool_use","id":"s","name":"web_search","input":{}},
				{"type":"web_search_tool_result","tool_use_id":"s","content":[]},{"type":"text","text":"answer"}]}`,
			wantMessages: `[{"role":"user","content":"keep"},{"role":"assistant","content":"answer"}]`,
			dropped:      []string{"content.document", "content.search_result", "content.future", "content.server_tool_use", "content.web_search_tool_result"}},
		{name: "images", messages: `{"role":"user","content":[{"type":"image","source":{"type":"file","file_id":"f"}},{"type":"image","source":{"type":"url","url":"file:///etc/passwd"}},
				{"type":"image","source":{"type":"url","url":"https://x.example/a.png"}},{"type":"text","text":"look"}]}`,
			wantMessages: `[{"role":"user","content":[{"type":"image_url","image_url":{"url":"https://x.example/a.png"}},{"type":"text","text":"look"}]}]`,
			dropped:      []string{"content.image"}},
		{name: "tool result with only dropped content", messages: `{"role":"assistant","content":[{"type":"tool_use","id":"c1","name":"f","input":{}}]},
			{"role":"user","content":[{"type":"tool_result","tool_use_id":"c1","content":[{"type":"document"}]}]}`,
			wantMessages: `[{"role":"assistant","content":null,"tool_calls":[{"id":"c1","type":"function","function":{"name":"f","arguments":"{}"}}]},{"role":"tool","tool_call_id":"c1","content":"[Unsupported content omitted]"}]`,
			dropped:      []string{"content.document"}},
		{name: "tool references after text", messages: `{"role":"user","content":[{"type":"tool_result","tool_use_id":"c1","content":[{"type":"text","text":"found"},{"type":"tool_reference","tool_name":"g"}]}]}`,
			wantMessages: `[{"role":"tool","tool_call_id":"c1","content":"found\nTools now available: g"}]`},
		{name: "tool result keeps its message", messages: `{"role":"assistant","content":[{"type":"tool_use","id":"c1","name":"f","input":{}},{"type":"tool_use","id":"c2","name":"f","input":{}}]},
			{"role":"user","content":[{"type":"tool_result","tool_use_id":"c1","content":[{"type":"tool_reference","tool_name":"g"},{"type":"tool_reference","tool_name":"h"}]},
				{"type":"tool_result","tool_use_id":"c2","content":[{"type":"tool_reference"},{"type":"search_result","source":"s","title":"t","content":[]},{"type":"text","text":"two"}]}]}`,
			wantMessages: `[{"role":"assistant","content":null,"tool_calls":[{"id":"c1","type":"function","function":{"name":"f","arguments":"{}"}},{"id":"c2","type":"function","function":{"name":"f","arguments":"{}"}}]},
				{"role":"tool","tool_call_id":"c1","content":"Tools now available: g, h"},{"role":"tool","tool_call_id":"c2","content":"two"}]`,
			dropped: []string{"content.tool_reference", "content.search_result"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			messages, wantMessages := tc.messages, tc.wantMessages
			if messages == "" {
				messages, wantMessages = user, "["+user+"]"
			}
			raw := `{"model":"m","max_tokens":8,"messages":[` + messages + `]`
			if tc.fields != "" {
				raw += "," + tc.fields
			}
			body, dropped := convertRequest(t, AnthropicMessages, OpenAIChat, raw+"}")
			assert.JSONEq(t, wantMessages, field(t, body, "messages"))
			assert.ElementsMatch(t, tc.dropped, dropped)
			for key, want := range tc.want {
				if got := field(t, body, key); want == "" {
					assert.Empty(t, got, key)
				} else {
					assert.JSONEq(t, want, got, key)
				}
			}
		})
	}
}

func TestResponsesConversionRemovesServerTools(t *testing.T) {
	const raw = `{"model":"m","text":{"verbosity":"low"},"truncation":"auto","tool_choice":"auto","parallel_tool_calls":true,
		"tools":[{"type":"web_search","external_web_access":false},{"type":"function","name":"f","parameters":{"type":"object"}}],
		"input":[{"role":"user","content":[{"type":"input_text","text":"q"},{"type":"input_file","file_id":"x"},{"type":"input_image","file_id":"y"}]},
			{"type":"web_search_call","id":"ws","status":"completed","action":{"type":"search","query":"q"}},
			{"type":"local_shell_call","call_id":"gone","status":"completed","action":{"type":"exec","command":["ls"]}},
			{"type":"function_call_output","call_id":"gone","output":"orphan"},
			{"type":"function_call","call_id":"c","name":"f","arguments":"{}"},
			{"type":"function_call_output","call_id":"c","output":"ok"}]}`

	for _, to := range []ID{OpenAIChat, AnthropicMessages} {
		body, dropped := convertRequest(t, OpenAIResponses, to, raw)
		assert.NotContains(t, body, "gone")
		assert.NotContains(t, body, "orphan")
		assert.Equal(t, 2, strings.Count(body, `"c"`), body)
		assert.Contains(t, field(t, body, "tools"), `"name":"f"`)
		assert.NotContains(t, body, "web_search")
		assert.Subset(t, dropped, []string{"text.verbosity", "truncation", "tools.web_search", "input.web_search_call",
			"input.local_shell_call", "input.function_call_output", "content.input_file", "content.input_image"})
	}
}

func TestSharedOpenAIFields(t *testing.T) {
	const fields = `"prompt_cache_key":"k","safety_identifier":"s","user":"u","metadata":{"a":"b"}`
	chat := `{"model":"m","messages":[],` + fields + `}`
	responses := `{"model":"m","input":[],` + fields + `}`
	anthropic := `{"model":"m","max_tokens":8,"messages":[],` + fields + `}`

	for _, tc := range []struct {
		from, to ID
		raw      string
		dropped  []string
	}{
		{OpenAIChat, OpenAIResponses, chat, nil},
		{OpenAIResponses, OpenAIChat, responses, []string{"metadata"}},
		{OpenAIChat, AnthropicMessages, chat, openAIFields},
		{OpenAIResponses, AnthropicMessages, responses, openAIFields},
		{AnthropicMessages, OpenAIChat, anthropic, openAIFields},
		{AnthropicMessages, OpenAIResponses, anthropic, openAIFields},
	} {
		t.Run(string(tc.from)+" to "+string(tc.to), func(t *testing.T) {
			body, dropped := convertRequest(t, tc.from, tc.to, tc.raw)
			assert.ElementsMatch(t, tc.dropped, dropped)
			for _, key := range openAIFields {
				assert.Equal(t, !slices.Contains(tc.dropped, key), field(t, body, key) != "", key)
			}
		})
	}
}

func TestDroppedNamesAreBounded(t *testing.T) {
	var d Dropped
	for i := range 100 {
		d.add(strings.Repeat("x", 100+i) + "y")
		d.add(string(rune('a'+i%26)) + strings.Repeat("z", i))
	}
	assert.Len(t, d, maxDropped)
	assert.Len(t, d[0], maxDroppedName)
}

func TestConvertedMessagesStayComplete(t *testing.T) {
	const omitted = "[Unsupported content omitted]"
	const document = `{"type":"document","source":{"type":"text","media_type":"text/plain","data":"x"}}`
	const search = `{"type":"server_tool_use","id":"s","name":"web_search","input":{}},{"type":"web_search_tool_result","tool_use_id":"s","content":[]}`
	const badCall = `{"type":"function_call","call_id":"c","name":"f","arguments":"{\"a\":"},{"type":"function_call_output","call_id":"c","output":"r"}`

	for _, tc := range []struct {
		name     string
		from, to ID
		items    string
		want     string
	}{
		{"user to chat", AnthropicMessages, OpenAIChat, `{"role":"user","content":[` + document + `]}`, `[{"role":"user","content":"` + omitted + `"}]`},
		{"user with empty text", AnthropicMessages, OpenAIChat, `{"role":"user","content":[{"type":"text","text":""},` + document + `]}`, `[{"role":"user","content":"` + omitted + `"}]`},
		{"user to responses", OpenAIChat, OpenAIResponses, `{"role":"user","content":[{"type":"file","file":{"file_id":"f"}}]}`,
			`[{"type":"message","role":"user","content":[{"type":"input_text","text":"` + omitted + `"}]}]`},
		{"user to messages", OpenAIResponses, AnthropicMessages, `{"role":"user","content":[{"type":"input_file","file_id":"f"}]}`,
			`[{"role":"user","content":[{"type":"text","text":"` + omitted + `"}]}]`},
		{"tool result to chat", AnthropicMessages, OpenAIChat, `{"role":"user","content":[{"type":"tool_result","tool_use_id":"t","content":[` + document + `]}]}`,
			`[{"role":"tool","tool_call_id":"t","content":"` + omitted + `"}]`},
		{"tool result keeps text", AnthropicMessages, OpenAIChat, `{"role":"user","content":[{"type":"tool_result","tool_use_id":"t","content":[` + document + `,{"type":"text","text":"hi"}]}]}`,
			`[{"role":"tool","tool_call_id":"t","content":"hi"}]`},
		{"empty tool result", AnthropicMessages, OpenAIChat, `{"role":"user","content":[{"type":"tool_result","tool_use_id":"t","content":[]}]}`,
			`[{"role":"tool","tool_call_id":"t","content":""}]`},
		{"tool output to chat", OpenAIResponses, OpenAIChat, `{"type":"function_call_output","call_id":"t","output":[{"type":"input_file","file_id":"f"}]}`,
			`[{"role":"tool","tool_call_id":"t","content":"` + omitted + `"}]`},
		{"tool message to messages", OpenAIChat, AnthropicMessages, `{"role":"tool","tool_call_id":"t","content":[{"type":"file","file":{"file_id":"f"}}]}`,
			`[{"role":"user","content":[{"type":"tool_result","tool_use_id":"t","content":"` + omitted + `"}]}]`},
		{"user keeps other content", AnthropicMessages, OpenAIChat, `{"role":"user","content":[` + document + `,{"type":"text","text":"hi"}]}`, `[{"role":"user","content":"hi"}]`},
		{"assistant to chat", AnthropicMessages, OpenAIChat, `{"role":"assistant","content":[` + search + `]}`, `[{"role":"assistant","content":""}]`},
		{"assistant with only thinking", AnthropicMessages, OpenAIChat, `{"role":"assistant","content":[{"type":"thinking","thinking":"T","signature":"s"},` + search + `]}`,
			`[{"role":"assistant","content":"","reasoning_content":"T"}]`},
		{"assistant with only redacted thinking", AnthropicMessages, OpenAIChat, `{"role":"assistant","content":[{"type":"redacted_thinking","data":"x"}]}`, `[{"role":"assistant","content":""}]`},
		{"reasoning item", OpenAIResponses, OpenAIChat, `{"type":"reasoning","summary":[{"type":"summary_text","text":"T"}]},{"type":"web_search_call","id":"w"}`,
			`[{"role":"assistant","content":"","reasoning_content":"T"}]`},
		{"assistant to messages", OpenAIChat, AnthropicMessages, `{"role":"user","content":"a"},{"role":"assistant","content":[{"type":"audio"}]},{"role":"user","content":"b"}`,
			`[{"role":"user","content":[{"type":"text","text":"a"},{"type":"text","text":"b"}]}]`},
		{"empty text with a tool call", OpenAIChat, AnthropicMessages, `{"role":"assistant","content":"","tool_calls":[{"id":"c","type":"function","function":{"name":"f","arguments":"{}"}}]}`,
			`[{"role":"assistant","content":[{"type":"tool_use","id":"c","name":"f","input":{}}]}]`},
		{"blank text with a tool call", OpenAIChat, AnthropicMessages, `{"role":"assistant","content":"\n\n","tool_calls":[{"id":"c","type":"function","function":{"name":"f","arguments":"{}"}}]}`,
			`[{"role":"assistant","content":[{"type":"tool_use","id":"c","name":"f","input":{}}]}]`},
		{"empty thinking", AnthropicMessages, OpenAIResponses, `{"role":"assistant","content":[{"type":"thinking","thinking":"","signature":"s"},{"type":"text","text":"a"}]}`,
			`[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"a","annotations":[]}]}]`},
		{"malformed arguments to chat", OpenAIResponses, OpenAIChat, badCall,
			`[{"role":"assistant","content":null,"tool_calls":[{"id":"c","type":"function","function":{"name":"f","arguments":"{\"raw\":\"{\\\"a\\\":\"}"}}]},{"role":"tool","tool_call_id":"c","content":"r"}]`},
		{"malformed arguments to messages", OpenAIResponses, AnthropicMessages, badCall,
			`[{"role":"assistant","content":[{"type":"tool_use","id":"c","name":"f","input":{"raw":"{\"a\":"}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"c","content":"r"}]}]`},
		{"malformed arguments to responses", OpenAIChat, OpenAIResponses, `{"role":"assistant","content":null,"tool_calls":[{"id":"c","type":"function","function":{"name":"f","arguments":"{\"a\":"}}]}`,
			`[{"type":"function_call","call_id":"c","name":"f","arguments":"{\"raw\":\"{\\\"a\\\":\"}"}]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			key, target := "messages", "messages"
			if tc.from == OpenAIResponses {
				key = "input"
			}
			if tc.to == OpenAIResponses {
				target = "input"
			}
			body, _ := convertRequest(t, tc.from, tc.to, `{"model":"m","max_tokens":8,"`+key+`":[`+tc.items+`]}`)
			assert.JSONEq(t, tc.want, field(t, body, target))
		})
	}

	// A response keeps the arguments of the model and an empty reasoning item.
	response, err := wireCodec(OpenAIResponses).DecodeResponse([]byte(`{"id":"u","status":"completed","output":[{"type":"reasoning","summary":[]},{"type":"function_call","call_id":"c","name":"f","arguments":"{"}]}`))
	require.NoError(t, err)
	body, err := wireCodec(OpenAIResponses).EncodeResponse(response, EncodeOpts{})
	require.NoError(t, err)
	assert.Contains(t, string(body), `"type":"reasoning"`)
	assert.Contains(t, string(body), `"arguments":"{"`)
}

func TestChatRejectsLocalImages(t *testing.T) {
	for part, reject := range map[string]bool{
		`{"type":"image_url","image_url":{"url":"file:///a.png"}}`:                                             true,
		`{"type":"image_url","image_url":{"url":" FILE:///a.png"}}`:                                            true,
		`{"type":"image_url","image_url":"file:///a.png"}`:                                                     true,
		`{"type":"image_url","\u0069mage_url":{"url":"\u0066ile:///a.png"}}`:                                   true,
		`{"type":"image_url","image_url":{"url":"file:///a.png"},"Image_url":{"url":"https://example.com/a"}}`: true,
		`{"type":"image_url","image_url":{"url":"https://example.com/file:a.png"}}`:                            false,
		`{"type":"image_url","image_url":{"url":"data:image/png;base64,eA=="}}`:                                false,
		`{"type":"image_url","image_url":{"url":"asset-id"}}`:                                                  false,
		`{"type":"text","text":"open file:///a.png as image_url"}`:                                             false,
	} {
		e, err := Inspect([]byte(`{"model":"m","messages":[{"role":"system","content":"s"},{"role":"user","content":[` + part + `]}]}`))
		require.NoError(t, err)

		var unsupported *UnsupportedError
		assert.Equal(t, reject, errors.As(ValidateRequest(OpenAIChat, e), &unsupported), part)
	}
}
