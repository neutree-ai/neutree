package protocol

import (
	"encoding/json"
	"errors"
	"reflect"
	"testing"
)

func TestReasoningOnTargetWire(t *testing.T) {
	const manual = `{"thinking":{"type":"enabled","budget_tokens":1500}}`
	const mixed = `{"reasoning_effort":"medium","thinking":{"type":"disabled"},"reasoning":{"effort":"high"}}`
	for _, tc := range []struct {
		name                  string
		from, to              ID
		input, defaults, want string
	}{
		{"chat to responses", OpenAIChat, OpenAIResponses, `"reasoning_effort":"xhigh"`, mixed, `{"reasoning":{"effort":"xhigh"}}`},
		{"responses to chat", OpenAIResponses, OpenAIChat, `"reasoning":{"effort":"max","summary":"detailed"},"max_output_tokens":4096`, mixed, `{"reasoning_effort":"max","max_completion_tokens":4096}`},
		{"summary only to chat", OpenAIResponses, OpenAIChat, `"reasoning":{"summary":"concise"}`, mixed, `{}`},
		{"minimal adaptive", OpenAIResponses, AnthropicMessages, `"reasoning":{"effort":"minimal","summary":"concise"}`, mixed, `{"thinking":{"type":"adaptive","display":"summarized"},"output_config":{"effort":"low"},"max_tokens":4096}`},
		{"summary only to anthropic", OpenAIResponses, AnthropicMessages, `"reasoning":{"summary":"detailed"}`, "", `{"thinking":{"type":"adaptive","display":"summarized"},"max_tokens":4096}`},
		{"disable overrides manual", OpenAIResponses, AnthropicMessages, `"reasoning":{"effort":"none","summary":"auto"}`, manual, `{"thinking":{"type":"disabled"},"max_tokens":4096}`},
		{"manual capped", OpenAIChat, AnthropicMessages, `"reasoning_effort":"high","max_completion_tokens":4096`, manual, `{"thinking":{"type":"enabled","budget_tokens":3072},"max_tokens":4096}`},
		{"manual minimum", OpenAIChat, AnthropicMessages, `"reasoning_effort":"high","max_tokens":1025`, manual, `{"thinking":{"type":"enabled","budget_tokens":1024},"max_tokens":1025}`},
		{"manual too small", OpenAIChat, AnthropicMessages, `"reasoning_effort":"low","max_tokens":1024`, manual, ""},
		{"manual implicit cap", OpenAIChat, AnthropicMessages, `"reasoning_effort":"medium"`, manual, `{"thinking":{"type":"enabled","budget_tokens":8192},"max_tokens":12288}`},
		{"summarized to responses", AnthropicMessages, OpenAIResponses, `"thinking":{"type":"adaptive","display":"summarized"},"output_config":{"effort":"max"}`, "", `{"reasoning":{"effort":"max","summary":"auto"}}`},
		{"omitted to responses", AnthropicMessages, OpenAIResponses, `"thinking":{"type":"enabled","budget_tokens":2048,"display":"omitted"}`, "", `{"reasoning":{"effort":"low"}}`},
		{"disabled to chat", AnthropicMessages, OpenAIChat, `"thinking":{"type":"disabled"}`, "", `{"reasoning_effort":"none"}`},
		{"native effort overrides default thinking", AnthropicMessages, AnthropicMessages, `"output_config":{"effort":"max"}`, manual, `{"output_config":{"effort":"max"},"max_tokens":4096}`},
		{"native output format with translated default", AnthropicMessages, AnthropicMessages, `"output_config":{"format":{"type":"json_schema"}}`, `{"reasoning_effort":"high"}`, `{"thinking":{"type":"adaptive"},"output_config":{"format":{"type":"json_schema"},"effort":"high"},"max_tokens":4096}`},
		{"target native default group", OpenAIChat, AnthropicMessages, `"model":"m"`, `{"reasoning_effort":"low","thinking":{"type":"adaptive"},"output_config":{"effort":"high"}}`, `{"thinking":{"type":"adaptive"},"output_config":{"effort":"high"},"max_tokens":4096}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := `"messages":[]`
			if tc.from == OpenAIResponses {
				input = `"input":[]`
			}
			env, err := Inspect([]byte("{" + input + "," + tc.input + "}"))
			if err != nil {
				t.Fatal(err)
			}
			var defaults map[string]json.RawMessage
			if tc.defaults != "" {
				if err := json.Unmarshal([]byte(tc.defaults), &defaults); err != nil {
					t.Fatal(err)
				}
			}
			var body []byte
			if tc.from == tc.to {
				body, err = RewriteSame(tc.to, env, defaults)
			} else {
				r, decodeErr := wireCodec(tc.from).DecodeRequest(env)
				if decodeErr != nil {
					t.Fatal(decodeErr)
				}
				body, err = wireCodec(tc.to).EncodeRequest(r, EncodeOpts{Defaults: defaults})
			}
			if tc.want == "" {
				var unsupported *UnsupportedError
				if !errors.As(err, &unsupported) || unsupported.Feature != maxTokens {
					t.Fatalf("body=%s err=%v", body, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			var got, want map[string]any
			if err := json.Unmarshal(body, &got); err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal([]byte(tc.want), &want); err != nil {
				t.Fatal(err)
			}
			for _, key := range []string{"model", "stream", "messages", "input", "store"} {
				delete(got, key)
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("target request %s, want options %s", body, tc.want)
			}
		})
	}
}
