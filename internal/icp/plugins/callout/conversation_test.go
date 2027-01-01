package callout

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/neutree-ai/neutree/internal/icp/protocol"
	"github.com/neutree-ai/neutree/internal/icp/state"
)

const preservedToolArgs = `{"z":1,"command":"go vet ./... && ls > /tmp/x","a":2}`

func projectForEdit(t *testing.T, wire protocol.ID, raw string) *conversationView {
	t.Helper()
	env, err := protocol.Inspect([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	v, err := projectConversation(env, wire, state.PolicyItem{})
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func TestProjectConversationProjectsToolResultsAndFunctionOutputs(t *testing.T) {
	tests := []struct {
		name, wire, field, raw string
		roles                  []string
		wantTexts              []string
		wantMedia              int
	}{
		{
			name:  "anthropic tool result",
			wire:  string(protocol.AnthropicMessages),
			field: "messages",
			raw:   `{"messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"call-1","content":[{"type":"text","text":"inner"},{"type":"image","source":{"type":"base64","media_type":"image/png","data":"YWJj"}}]}]}]}`,
			roles: []string{"user"}, wantTexts: []string{"inner"}, wantMedia: 1,
		},
		{
			name:  "responses function outputs",
			wire:  string(protocol.OpenAIResponses),
			field: "input",
			raw:   `{"input":[{"type":"function_call_output","call_id":"call-1","output":"result"},{"type":"custom_tool_call_output","call_id":"call-2","output":[{"type":"input_text","text":"array result"},{"type":"input_image","image_url":"https://images.example/i.png"}]},{"role":"user","content":"next"}]}`,
			roles: []string{"tool", "tool", "user"}, wantTexts: []string{"result", "array result", "next"}, wantMedia: 1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env, err := protocol.Inspect([]byte(tt.raw))
			if err != nil {
				t.Fatal(err)
			}
			view, err := projectConversation(env, protocol.ID(tt.wire), state.PolicyItem{})
			if err != nil {
				t.Fatal(err)
			}
			if len(view.messages) != len(tt.roles) || len(view.media) != tt.wantMedia {
				t.Fatalf("messages=%+v media=%+v", view.messages, view.media)
			}
			var got []string
			for i, message := range view.messages {
				if message.Role != tt.roles[i] {
					t.Fatalf("message %d role=%q, want %q", i, message.Role, tt.roles[i])
				}
				for _, part := range message.Parts {
					got = append(got, part.Text)
				}
			}
			if len(got) != len(tt.wantTexts) {
				t.Fatalf("texts=%v, want %v", got, tt.wantTexts)
			}
			for i := range got {
				if got[i] != tt.wantTexts[i] {
					t.Fatalf("texts=%v, want %v", got, tt.wantTexts)
				}
			}

			fields := map[string]json.RawMessage{}
			if err := view.edit(fields, protocol.ID(tt.wire), map[string]json.RawMessage{"messages": json.RawMessage(`[{"id":0,"text":"edited"}]`), "system_prompt_prefix": json.RawMessage(`"prefix"`)}); err != nil {
				t.Fatal(err)
			}
			var projected any
			if err := json.Unmarshal(fields[tt.field], &projected); err != nil {
				t.Fatal(err)
			}
			body, _ := json.Marshal(projected)
			if string(body) == "" || !containsJSONString(body, "edited") {
				t.Fatalf("edited conversation missing: %s", body)
			}
			if !containsJSONString(body, "call-1") {
				t.Fatalf("function call identity lost: %s", body)
			}
		})
	}
}

func TestProjectConversationSkipsNullSystemRoots(t *testing.T) {
	env, err := protocol.Inspect([]byte(`{"system":null,"messages":[{"role":"user","content":"hi"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	view, err := projectConversation(env, protocol.OpenAIChat, state.PolicyItem{})
	if err != nil {
		t.Fatal(err)
	}
	if len(view.messages) != 1 || view.messages[0].Role != "user" || view.messages[0].Parts[0].Text != "hi" {
		t.Fatalf("null system created a phantom message: %+v", view.messages)
	}
}

func TestProjectConversationPrefixUsesProtocolBlockType(t *testing.T) {
	for _, tc := range []struct {
		name     string
		wire     protocol.ID
		key      string
		raw      string
		wantType string
	}{
		{"responses instructions array", protocol.OpenAIResponses, "instructions", `{"instructions":[{"type":"input_text","text":"existing"}],"input":"hi"}`, "input_text"},
		{"anthropic system array", protocol.AnthropicMessages, "system", `{"system":[{"type":"text","text":"existing"}],"messages":[{"role":"user","content":"hi"}]}`, "text"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env, err := protocol.Inspect([]byte(tc.raw))
			if err != nil {
				t.Fatal(err)
			}
			view, err := projectConversation(env, tc.wire, state.PolicyItem{})
			if err != nil {
				t.Fatal(err)
			}
			fields := map[string]json.RawMessage{}
			if err := view.edit(fields, tc.wire, map[string]json.RawMessage{"system_prompt_prefix": json.RawMessage(`"prefix"`)}); err != nil {
				t.Fatal(err)
			}
			var parts []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			}
			if err := json.Unmarshal(fields[tc.key], &parts); err != nil || len(parts) != 2 || parts[0].Type != tc.wantType || parts[0].Text != "prefix" {
				t.Fatalf("parts=%+v err=%v", parts, err)
			}
		})
	}
}
func TestConversationEditPreservesLeafPathsAndRawSiblings(t *testing.T) {
	raw := `{"messages":[{"role":"assistant","content":null,"tool_calls":[{"id":"call-null"}]},{"role":"assistant","content":[{"type":"text","text":"one"},{"type":"tool_use","input":` + preservedToolArgs + `},{"type":"text","text":"two"},{"type":"tool_result","tool_use_id":"call-null","content":[{"type":"text","text":"nested"}]}]},{"role":"user","content":"before"}]}`
	view := projectForEdit(t, protocol.OpenAIChat, raw)
	if len(view.messages) != 3 || len(view.messages[0].Parts) != 0 {
		t.Fatalf("null content projected a phantom text part: %+v", view.messages)
	}
	fields := map[string]json.RawMessage{}
	if err := view.edit(fields, protocol.OpenAIChat, map[string]json.RawMessage{
		"messages": json.RawMessage(`[{"id":0,"text":"ONE"},{"id":1,"text":"TWO"},{"id":2,"text":"NESTED"},{"id":3,"text":"after"}]`),
	}); err != nil {
		t.Fatal(err)
	}
	body := string(fields["messages"])
	for _, want := range []string{`"text":"ONE"`, `"text":"TWO"`, `"text":"NESTED"`, `"content":"after"`, preservedToolArgs} {
		if !strings.Contains(body, want) {
			t.Fatalf("rewritten messages lost %s: %s", want, body)
		}
	}
}

func TestNestedSearchResultsStayCheap(t *testing.T) {
	const depth = 4900
	nested := strings.Repeat(`{"type":"search_result","source":"s","title":"t","content":[`, depth) + strings.Repeat("]}", depth)

	for name, content := range map[string]string{
		"message":     nested,
		"tool result": `{"type":"tool_result","tool_use_id":"c","content":[` + nested + `]}`,
	} {
		t.Run(name, func(t *testing.T) {
			view := projectForEdit(t, protocol.AnthropicMessages, `{"messages":[{"role":"user","content":[`+content+`]}]}`)
			elements := 0
			for _, leaf := range view.leaves {
				elements += len(leaf.path)
			}
			if len(view.leaves) != 2 || elements > 20 {
				t.Fatalf("leaves=%d path elements=%d", len(view.leaves), elements)
			}
		})
	}
}

func TestSearchResultTextCanBeEdited(t *testing.T) {
	const result = `{"type":"search_result","source":"s","title":"t","content":[{"type":"text","text":"one"},{"type":"text","text":"two"}]}`
	view := projectForEdit(t, protocol.AnthropicMessages, `{"messages":[{"role":"user","content":[`+result+`,
		{"type":"tool_result","tool_use_id":"c","content":[{"type":"text","text":"before"},`+result+`,{"type":"image","source":{"type":"base64","media_type":"image/png","data":"YWJj"}}]}]}]}`)

	var texts []string
	for _, part := range view.messages[0].Parts {
		texts = append(texts, part.Text)
	}
	if got := strings.Join(texts, "|"); got != "t|s|one|two|before|t|s|one|two" || len(view.media) != 1 {
		t.Fatalf("texts=%s media=%+v", got, view.media)
	}

	fields := map[string]json.RawMessage{}
	if err := view.edit(fields, protocol.AnthropicMessages, map[string]json.RawMessage{
		"messages": json.RawMessage(`[{"id":3,"text":"TWO"},{"id":7,"text":"ONE"}]`),
	}); err != nil {
		t.Fatal(err)
	}
	var messages []struct {
		Content []struct {
			Content []struct {
				Text    string
				Content []struct{ Text string }
			}
		}
	}
	if err := json.Unmarshal(fields["messages"], &messages); err != nil {
		t.Fatal(err)
	}
	direct, inTool := messages[0].Content[0].Content, messages[0].Content[1].Content[1].Content
	if direct[0].Text != "one" || direct[1].Text != "TWO" || inTool[0].Text != "ONE" || inTool[1].Text != "two" {
		t.Fatal(string(fields["messages"]))
	}
}

func largeConversationFixture(t testing.TB, messages, textBytes int) (json.RawMessage, *conversationView) {
	t.Helper()
	var raw strings.Builder
	raw.WriteString(`{"messages":[`)
	text := strings.Repeat("x", textBytes)
	for i := 0; i < messages; i++ {
		if i > 0 {
			raw.WriteByte(',')
		}
		fmt.Fprintf(&raw, `{"role":"user","content":[{"type":"text","text":"%s"},{"type":"tool_use","id":"call-%d","name":"keep","input":{"z":1,"a":2}}]}`, text, i)
	}
	raw.WriteString("]}")
	env, err := protocol.Inspect([]byte(raw.String()))
	if err != nil {
		t.Fatal(err)
	}
	view, err := projectConversation(env, protocol.OpenAIChat, state.PolicyItem{MaxRequestBytes: 2 << 20})
	if err != nil {
		t.Fatal(err)
	}
	return json.RawMessage(raw.String()), view
}

func conversationEdits(messages, edits int) json.RawMessage {
	var raw strings.Builder
	raw.WriteByte('[')
	for i := 0; i < edits; i++ {
		if i > 0 {
			raw.WriteByte(',')
		}
		id := (i * 37) % messages
		fmt.Fprintf(&raw, `{"id":%d,"text":"edited-%d"}`, id, id)
	}
	raw.WriteByte(']')
	return json.RawMessage(raw.String())
}

func TestConversationEditManyMessagesBatchesRootTraversal(t *testing.T) {
	raw, view := largeConversationFixture(t, 1000, 950)
	if len(raw) < 1<<20 {
		t.Fatalf("fixture is too small: %d bytes", len(raw))
	}
	fields := map[string]json.RawMessage{}
	if err := view.edit(fields, protocol.OpenAIChat, map[string]json.RawMessage{"messages": conversationEdits(1000, 1000)}); err != nil {
		t.Fatal(err)
	}

	var messages []struct {
		Content []struct {
			Text  string          `json:"text"`
			Input json.RawMessage `json:"input"`
		}
	}
	if err := json.Unmarshal(fields["messages"], &messages); err != nil {
		t.Fatal(err)
	}
	if len(messages) != 1000 {
		t.Fatalf("messages = %d", len(messages))
	}
	for i, message := range messages {
		if message.Content[0].Text != fmt.Sprintf("edited-%d", i) {
			t.Fatalf("message %d was not edited: %q", i, message.Content[0].Text)
		}
		if string(message.Content[1].Input) != `{"z":1,"a":2}` {
			t.Fatalf("message %d changed untouched tool input: %s", i, message.Content[1].Input)
		}
	}
}

func BenchmarkConversationEdit(b *testing.B) {
	for _, tc := range []struct {
		name            string
		messages, edits int
		textBytes       int
	}{
		{"100x100", 100, 100, 10_000},
		{"1000x1000", 1000, 1000, 900},
		{"1000x1", 1000, 1, 900},
	} {
		b.Run(tc.name, func(b *testing.B) {
			raw, view := largeConversationFixture(b, tc.messages, tc.textBytes)
			mut := map[string]json.RawMessage{"messages": conversationEdits(tc.messages, tc.edits)}
			b.ReportAllocs()
			b.SetBytes(int64(len(raw)))
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if err := view.edit(map[string]json.RawMessage{}, protocol.OpenAIChat, mut); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func TestConversationEditPrefixNoOpAndValidation(t *testing.T) {
	for _, tc := range []struct {
		name, raw, messages, prefix string
		wants                       []string
	}{
		{"string", `{"system":"before","messages":[{"role":"user","content":"hi"}]}`, `[{"id":0,"text":"edited"}]`, `"prefix "`, []string{`"prefix edited"`}},
		{"array", `{"system":[{"type":"text","text":"before","cache_control":{"z":1,"type":"ephemeral"}}],"messages":[{"role":"user","content":"hi"}]}`, `[{"id":0,"text":"edited"}]`, `"prefix "`, []string{`"text":"prefix "`, `"text":"edited"`, `"cache_control":{"z":1,"type":"ephemeral"}`}},
		{"prefix only", `{"system":"guide","messages":[{"role":"assistant","content":[{"type":"tool_use","input":` + preservedToolArgs + `}]}]}`, "", `"prefix "`, []string{`"prefix guide"`}},
	} {
		fields := map[string]json.RawMessage{}
		mut := map[string]json.RawMessage{"system_prompt_prefix": json.RawMessage(tc.prefix)}
		if tc.messages != "" {
			mut["messages"] = json.RawMessage(tc.messages)
		}
		if err := projectForEdit(t, protocol.AnthropicMessages, tc.raw).edit(fields, protocol.AnthropicMessages, mut); err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if _, ok := fields["messages"]; ok {
			t.Fatalf("%s: system mutation unexpectedly rewrote messages", tc.name)
		}
		for _, w := range tc.wants {
			if !strings.Contains(string(fields["system"]), w) {
				t.Fatalf("%s: system=%s, missing %s", tc.name, fields["system"], w)
			}
		}
	}

	view := projectForEdit(t, protocol.OpenAIChat, `{ "messages" : [ { "role" : "user", "content" : "same" } ] }`)
	for _, tc := range []struct {
		mut     string
		wantErr bool
	}{{`[]`, false}, {`[{"id":0,"text":"same"}]`, false}, {`[{"id":99,"text":"bad"}]`, true}, {`[{"id":0,"text":"a"},{"id":0,"text":"b"}]`, true}} {
		fields := map[string]json.RawMessage{}
		err := view.edit(fields, protocol.OpenAIChat, map[string]json.RawMessage{"messages": json.RawMessage(tc.mut)})
		if (err != nil) != tc.wantErr || !tc.wantErr && len(fields) != 0 {
			t.Fatalf("mut=%s err=%v fields=%#v", tc.mut, err, fields)
		}
	}

	for _, tc := range []struct {
		raw  string
		wire protocol.ID
	}{{`{"system":{"bad":1},"messages":[]}`, protocol.AnthropicMessages}, {`{"messages":{},"model":"m"}`, protocol.OpenAIChat}} {
		if err := projectForEdit(t, tc.wire, tc.raw).edit(map[string]json.RawMessage{}, tc.wire, map[string]json.RawMessage{"system_prompt_prefix": json.RawMessage(`""`)}); err != ErrUnavailable {
			t.Fatalf("raw=%s err=%v", tc.raw, err)
		}
	}
}

func containsJSONString(body []byte, want string) bool {
	var value any
	if json.Unmarshal(body, &value) != nil {
		return false
	}
	return containsValue(value, want)
}

func containsValue(value any, want string) bool {
	switch v := value.(type) {
	case string:
		return v == want
	case []any:
		for _, item := range v {
			if containsValue(item, want) {
				return true
			}
		}
	case map[string]any:
		for _, item := range v {
			if containsValue(item, want) {
				return true
			}
		}
	}
	return false
}
