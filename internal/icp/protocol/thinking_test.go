package protocol

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestPlainThinkingHistoryReachesMessages(t *testing.T) {
	const user = `{"role":"user","content":[{"type":"text","text":"u"}]}`
	const call = `{"type":"tool_use","id":"c","name":"f","input":{}}`
	const result = `{"role":"user","content":[{"type":"tool_result","tool_use_id":"c","content":"r"}]}`
	const responsesCall = `{"type":"function_call","call_id":"c","name":"f","arguments":"{}"},{"type":"function_call_output","call_id":"c","output":"r"}`

	for _, tc := range []struct {
		name string
		from ID
		raw  string
		want string
	}{
		{"chat", OpenAIChat, `{"model":"m","messages":[{"role":"user","content":"u"},
			{"role":"assistant","content":"a","reasoning_content":"why","tool_calls":[{"id":"c","type":"function","function":{"name":"f","arguments":"{}"}}]},
			{"role":"tool","tool_call_id":"c","content":"r"}]}`,
			`[` + user + `,{"role":"assistant","content":[{"type":"thinking","thinking":"why"},{"type":"text","text":"a"},` + call + `]},` + result + `]`},
		{"responses summary", OpenAIResponses, `{"model":"m","input":[{"role":"user","content":"u"},
			{"type":"reasoning","summary":[{"type":"summary_text","text":"why"}],"encrypted_content":"private"},` + responsesCall + `]}`,
			`[` + user + `,{"role":"assistant","content":[{"type":"thinking","thinking":"why"},` + call + `]},` + result + `]`},
		{"responses reasoning text", OpenAIResponses, `{"model":"m","input":[{"role":"user","content":"u"},
			{"type":"reasoning","summary":[],"content":[{"type":"reasoning_text","text":"why"}]},` + responsesCall + `]}`,
			`[` + user + `,{"role":"assistant","content":[{"type":"thinking","thinking":"why"},` + call + `]},` + result + `]`},
		{"thinking moves to the start of the message", OpenAIResponses, `{"model":"m","input":[{"role":"user","content":"u"},
			{"type":"reasoning","summary":[{"text":"one"}]},{"role":"assistant","content":"a"},{"type":"reasoning","summary":[{"text":"two"}]},` + responsesCall + `]}`,
			`[` + user + `,{"role":"assistant","content":[{"type":"thinking","thinking":"one"},{"type":"thinking","thinking":"two"},{"type":"text","text":"a"},` + call + `]},` + result + `]`},
		{"encrypted reasoning without text", OpenAIResponses, `{"model":"m","input":[{"role":"user","content":"u"},
			{"type":"reasoning","summary":[],"encrypted_content":"private"},` + responsesCall + `]}`,
			`[` + user + `,{"role":"assistant","content":[` + call + `]},` + result + `]`},
		{"only assistant messages hold thinking", OpenAIChat, `{"model":"m","messages":[{"role":"user","content":"u","reasoning_content":"odd"}]}`,
			`[` + user + `]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body, _ := convertRequest(t, tc.from, AnthropicMessages, tc.raw)
			assert.JSONEq(t, tc.want, field(t, body, "messages"))
		})
	}
}
