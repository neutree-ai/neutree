package callout

import (
	"encoding/json"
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
			raw:   `{"input":[{"type":"function_call_output","call_id":"call-1","output":"result"},{"type":"function_call_output","call_id":"call-2","output":[{"type":"input_text","text":"array result"},{"type":"input_image","image_url":"https://images.example/i.png"}]},{"role":"user","content":"next"}]}`,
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
	raw := `{"messages":[{"role":"assistant","content":null,"tool_calls":[{"id":"call-null"}]},{"role":"assistant","content":[{"type":"text","text":"one"},{"type":"tool_use","input":` + preservedToolArgs + `},{"type":"text","text":"two"}]},{"role":"user","content":"before"}]}`
	view := projectForEdit(t, protocol.OpenAIChat, raw)
	if len(view.messages) != 3 || len(view.messages[0].Parts) != 0 {
		t.Fatalf("null content projected a phantom text part: %+v", view.messages)
	}
	fields := map[string]json.RawMessage{}
	if err := view.edit(fields, protocol.OpenAIChat, map[string]json.RawMessage{
		"messages": json.RawMessage(`[{"id":0,"text":"ONE"},{"id":1,"text":"TWO"},{"id":2,"text":"after"}]`),
	}); err != nil {
		t.Fatal(err)
	}
	body := string(fields["messages"])
	for _, want := range []string{`"text":"ONE"`, `"text":"TWO"`, `"content":"after"`, preservedToolArgs} {
		if !strings.Contains(body, want) {
			t.Fatalf("rewritten messages lost %s: %s", want, body)
		}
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
