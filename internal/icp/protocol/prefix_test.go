package protocol

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var conversationTurns = map[ID][][]string{
	AnthropicMessages: {
		{`{"role":"user","content":"one"}`, `{"role":"system","content":"reminder"}`},
		{`{"role":"assistant","content":[{"type":"text","text":"a"},{"type":"tool_use","id":"c","name":"f","input":{}}]}`,
			`{"role":"user","content":[{"type":"tool_result","tool_use_id":"c","content":"r"},{"type":"text","text":"two"}]}`},
		{`{"role":"assistant","content":"b"}`, `{"role":"system","content":[{"type":"text","text":"later"}]}`, `{"role":"user","content":"three"}`},
	},
	OpenAIChat: {
		{`{"role":"system","content":"base"}`, `{"role":"user","content":"one"}`, `{"role":"developer","content":"reminder"}`},
		{`{"role":"assistant","content":"a","reasoning_content":"why","tool_calls":[{"id":"c","type":"function","function":{"name":"f","arguments":"{}"}}]}`,
			`{"role":"tool","tool_call_id":"c","content":"r"}`, `{"role":"system","content":"later"}`},
		{`{"role":"assistant","content":"b"}`, `{"role":"user","content":"three"}`},
	},
	OpenAIResponses: {
		{`{"role":"developer","content":"base"}`, `{"role":"developer","content":"more"}`, `{"role":"user","content":"one"}`},
		{`{"type":"function_call","call_id":"c","name":"f","arguments":"{}"}`, `{"role":"developer","content":"early"}`,
			`{"type":"function_call_output","call_id":"c","output":"r"}`},
		{`{"type":"reasoning","summary":[{"type":"summary_text","text":"why"}]}`, `{"type":"custom_tool_call","call_id":"p","name":"patch","input":"x"}`, `{"type":"custom_tool_call_output","call_id":"p","output":"ok"}`},
		{`{"type":"web_search_call","status":"completed"}`, `{"type":"tool_search_call","call_id":"s","execution":"client","arguments":{"query":"q"}}`,
			`{"type":"tool_search_output","call_id":"s","execution":"client","tools":[{"type":"function","name":"late"}]}`},
		{`{"role":"assistant","content":"b"}`, `{"role":"developer","content":"later"}`, `{"role":"user","content":"three"}`},
	},
}

func TestEarlierTurnIsPrefixOfLaterTurn(t *testing.T) {
	for from, turns := range conversationTurns {
		for _, to := range []ID{OpenAIChat, AnthropicMessages, OpenAIResponses} {
			if from == to {
				continue
			}
			t.Run(fmt.Sprintf("%s to %s", from, to), func(t *testing.T) {
				var items []string
				var previous []any
				var head string
				for _, turn := range turns {
					items = append(items, turn...)
					body, _ := convertRequest(t, from, to, requestWith(from, items))
					var got struct {
						Instructions, System string
						Input, Messages      []any
					}
					require.NoError(t, json.Unmarshal([]byte(body), &got))
					current := append(got.Input, got.Messages...)
					if previous != nil {
						assert.Equal(t, head, got.Instructions+got.System)
						require.Greater(t, len(current), len(previous))
						assert.Equal(t, previous, current[:len(previous)])
					}
					previous, head = current, got.Instructions+got.System
				}
			})
		}
	}
}

func requestWith(wire ID, items []string) string {
	key, extra := "messages", ""
	switch wire {
	case OpenAIResponses:
		key, extra = "input", `,"instructions":"top"`
	case AnthropicMessages:
		extra = `,"max_tokens":8,"system":"top"`
	}

	return fmt.Sprintf(`{"model":"m"%s,"%s":[%s]}`, extra, key, strings.Join(items, ","))
}

func TestSystemMessagePlacement(t *testing.T) {
	const input = `{"model":"m","instructions":"top","input":[
		{"role":"developer","content":"base"},{"role":"user","content":"u"},
		{"type":"function_call","call_id":"1","name":"f","arguments":"{}"},{"type":"function_call","call_id":"2","name":"f","arguments":"{}"},
		{"type":"function_call_output","call_id":"1","output":"r1"},{"role":"developer","content":"note"},
		{"type":"function_call_output","call_id":"2","output":"r2"}]}`

	body, _ := convertRequest(t, OpenAIResponses, OpenAIChat, input)
	var chat struct {
		Messages []struct {
			Role    string
			Content any
		}
	}
	require.NoError(t, json.Unmarshal([]byte(body), &chat))
	var got []string
	for _, m := range chat.Messages {
		got = append(got, fmt.Sprint(m.Role, ":", m.Content))
	}
	assert.Equal(t, "system:top\n\nbase|user:u|assistant:<nil>|tool:r1|tool:r2|user:note", strings.Join(got, "|"))

	body, _ = convertRequest(t, OpenAIResponses, AnthropicMessages, input)
	assert.JSONEq(t, `"top\n\nbase"`, field(t, body, "system"))
	assert.Less(t, strings.Index(body, "r2"), strings.Index(body, "note"))

	body, _ = convertRequest(t, AnthropicMessages, OpenAIResponses,
		`{"model":"m","max_tokens":8,"messages":[{"role":"user","content":"u"},{"role":"system","content":"note"}]}`)
	assert.JSONEq(t, `[{"type":"message","role":"user","content":[{"type":"input_text","text":"u"}]},
		{"type":"message","role":"system","content":[{"type":"input_text","text":"note"}]}]`, field(t, body, "input"))
}

func TestSystemMessageDoesNotWaitForLostResult(t *testing.T) {
	const call = `{"role":"assistant","content":[{"type":"tool_use","id":"lost","name":"f","input":{}}]}`
	const system = `{"role":"system","content":"SYS"}`

	for _, tc := range []struct {
		name  string
		items []string
		want  string
	}{
		{"user message", []string{`{"role":"user","content":"u1"}`, call, system, `{"role":"user","content":"u2"}`, `{"role":"assistant","content":"a2"}`, `{"role":"system","content":"SYS2"}`, `{"role":"user","content":"u3"}`},
			"user:u1|assistant:<nil>|user:SYS|user:u2|assistant:a2|user:SYS2|user:u3"},
		{"assistant message", []string{call, system, `{"role":"assistant","content":"a2"}`, `{"role":"user","content":"u2"}`},
			"assistant:<nil>|user:SYS|assistant:a2|user:u2"},
		{"partial results", []string{`{"role":"assistant","content":[{"type":"tool_use","id":"c1","name":"f","input":{}},{"type":"tool_use","id":"lost","name":"f","input":{}}]}`,
			system, `{"role":"user","content":[{"type":"tool_result","tool_use_id":"c1","content":"r"}]}`, `{"role":"assistant","content":"a2"}`},
			"assistant:<nil>|tool:r|user:SYS|assistant:a2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body, _ := convertRequest(t, AnthropicMessages, OpenAIChat, requestWith(AnthropicMessages, tc.items))
			var chat struct {
				Messages []struct {
					Role    string
					Content any
				}
			}
			require.NoError(t, json.Unmarshal([]byte(body), &chat))
			var got []string
			for _, m := range chat.Messages[1:] {
				got = append(got, fmt.Sprint(m.Role, ":", m.Content))
			}
			assert.Equal(t, tc.want, strings.Join(got, "|"))
		})
	}
}
