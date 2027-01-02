package protocol

import (
	"bytes"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

func TestRequestOptionsOnTargetWire(t *testing.T) {
	const manual = `{"thinking":{"type":"enabled","budget_tokens":1500}}`
	const mixed = `{"reasoning_effort":"medium","thinking":{"type":"disabled"},"reasoning":{"effort":"high"}}`
	const schema = `{"type":"object","properties":{"total":{"minimum":9007199254740993}}}`
	const chat = `"response_format":{"type":"json_schema","json_schema":{"name":"bill","description":"in cents","schema":` + schema + `,"strict":false}}`
	const responses = `"text":{"format":{"type":"json_schema","name":"bill","description":"in cents","schema":` + schema + `,"strict":false}}`
	const anthropic = `"output_config":{"format":{"type":"json_schema","schema":` + schema + `}}`
	const nativeDefaults = `{"response_format":{"type":"json_object"},"text":{"format":{"type":"json_object"},"verbosity":"low"},"output_config":{"effort":"medium","format":{"type":"json_schema","schema":{}}}}`
	for _, tc := range []struct {
		name                  string
		from, to              ID
		input, defaults, want string
	}{
		{"native responses skips default stop", OpenAIResponses, OpenAIResponses, `"model":"m"`, `{"stop":["END"],"temperature":0.5}`, `{"temperature":0.5}`},
		{"chat to responses skips default stop sequences", OpenAIChat, OpenAIResponses, `"model":"m"`, `{"stop_sequences":["END"],"temperature":0.5}`, `{"temperature":0.5}`},
		{"schema chat to responses", OpenAIChat, OpenAIResponses, chat, "", "{" + responses + "}"},
		{"schema responses to chat", OpenAIResponses, OpenAIChat, responses, "", "{" + chat + "}"},
		{"schema to anthropic with outer description", OpenAIChat, AnthropicMessages, chat, "", `{"max_tokens":4096,"output_config":{"format":{"type":"json_schema","schema":{"description":"in cents","type":"object","properties":{"total":{"minimum":9007199254740993}}}}}}`},
		{"matching descriptions", OpenAIResponses, AnthropicMessages, `"text":{"format":{"type":"json_schema","name":"n","description":"amount","schema":{"description":"amount"}}}`, "", `{"max_tokens":4096,"output_config":{"format":{"type":"json_schema","schema":{"description":"amount"}}}}`},
		{"constrained schema to responses", AnthropicMessages, OpenAIResponses, anthropic, "", `{"text":{"format":{"type":"json_schema","name":"output","strict":true,"schema":` + schema + `}}}`},
		{"constrained schema to chat", AnthropicMessages, OpenAIChat, anthropic, "", `{"response_format":{"type":"json_schema","json_schema":{"name":"output","strict":true,"schema":` + schema + `}}}`},
		{"object to responses", OpenAIChat, OpenAIResponses, `"response_format":{"type":"json_object"}`, "", `{"text":{"format":{"type":"json_object"}}}`},
		{"object to chat", OpenAIResponses, OpenAIChat, `"text":{"format":{"type":"json_object"}}`, "", `{"response_format":{"type":"json_object"}}`},
		{"omitted strict replaces whole default format", OpenAIChat, OpenAIResponses, `"response_format":{"type":"json_schema","json_schema":{"name":"n","schema":{}}}`, nativeDefaults, `{"text":{"format":{"type":"json_schema","name":"n","schema":{}},"verbosity":"low"}}`},
		{"explicit text keeps effort", OpenAIResponses, AnthropicMessages, `"text":{"format":{"type":"text"}}`, nativeDefaults, `{"max_tokens":4096,"output_config":{"effort":"medium"}}`},
		{"explicit text keeps verbosity", OpenAIChat, OpenAIResponses, `"response_format":{"type":"text"}`, nativeDefaults, `{"text":{"format":{"type":"text"},"verbosity":"low"}}`},
		{"explicit text to chat", OpenAIResponses, OpenAIChat, `"text":{"format":{"type":"text"}}`, nativeDefaults, `{"response_format":{"type":"text"}}`},
		{"null uses target default", OpenAIResponses, OpenAIChat, `"text":{"format":null}`, nativeDefaults, `{"response_format":{"type":"json_object"}}`},
		{"native responses keeps verbosity and extensions", OpenAIResponses, OpenAIResponses, `"text":{"verbosity":"high","extra":1}`, nativeDefaults, `{"text":{"format":{"type":"json_object"},"verbosity":"high","extra":1}}`},
		{"native responses keeps format", OpenAIResponses, OpenAIResponses, `"text":{"format":{"type":"text"}}`, nativeDefaults, `{"text":{"format":{"type":"text"},"verbosity":"low"}}`},
		{"chat to responses", OpenAIChat, OpenAIResponses, `"reasoning_effort":"xhigh"`, mixed, `{"reasoning":{"effort":"xhigh"}}`},
		{"responses to chat", OpenAIResponses, OpenAIChat, `"reasoning":{"effort":"max","summary":"detailed"},"max_output_tokens":4096`, mixed, `{"reasoning_effort":"max","max_tokens":4096}`},
		{"messages to chat keeps max_tokens", AnthropicMessages, OpenAIChat, `"max_tokens":40,"output_config":{"effort":"high"}`, "", `{"max_tokens":40}`},
		{"model effort replaces client effort", AnthropicMessages, OpenAIChat, `"thinking":{"type":"adaptive"},"output_config":{"effort":"high"}`, `{"reasoning_effort":"low"}`, `{"reasoning_effort":"low"}`},
		{"model effort replaces adaptive", AnthropicMessages, OpenAIChat, `"thinking":{"type":"adaptive","display":"summarized"}`, `{"reasoning_effort":"low"}`, `{"reasoning_effort":"low"}`},
		{"model effort replaces budget", AnthropicMessages, OpenAIChat, `"thinking":{"type":"enabled","budget_tokens":16384}`, `{"reasoning_effort":"low"}`, `{"reasoning_effort":"low"}`},
		{"model effort with summary only", AnthropicMessages, OpenAIChat, `"thinking":{"type":"enabled","display":"summarized"}`, `{"reasoning_effort":"low"}`, `{"reasoning_effort":"low"}`},
		{"disabled overrides model effort", AnthropicMessages, OpenAIChat, `"thinking":{"type":"disabled"}`, `{"reasoning_effort":"low"}`, `{"reasoning_effort":"none"}`},
		{"default effort keeps max_tokens", AnthropicMessages, OpenAIChat, `"max_tokens":40`, `{"reasoning_effort":"low"}`, `{"reasoning_effort":"low","max_tokens":40}`},
		{"native chat keeps max_tokens", OpenAIChat, OpenAIChat, `"reasoning_effort":"high","max_tokens":40`, `{"temperature":0.5}`, `{"reasoning_effort":"high","max_tokens":40,"temperature":0.5}`},
		{"native chat keeps max_completion_tokens", OpenAIChat, OpenAIChat, `"max_completion_tokens":40`, `{"reasoning_effort":"low","max_tokens":9}`, `{"reasoning_effort":"low","max_completion_tokens":40}`},
		{"native chat keeps both limits", OpenAIChat, OpenAIChat, `"reasoning_effort":"high","max_tokens":40,"max_completion_tokens":50`, `{"temperature":0.5}`, `{"reasoning_effort":"high","max_tokens":40,"max_completion_tokens":50,"temperature":0.5}`},
		{"summary only to chat", OpenAIResponses, OpenAIChat, `"reasoning":{"summary":"concise"}`, mixed, `{}`},
		{"minimal adaptive", OpenAIResponses, AnthropicMessages, `"reasoning":{"effort":"minimal","summary":"concise"}`, mixed, `{"thinking":{"type":"adaptive","display":"summarized"},"output_config":{"effort":"low"},"max_tokens":4096}`},
		{"summary only to anthropic", OpenAIResponses, AnthropicMessages, `"reasoning":{"summary":"detailed"}`, "", `{"thinking":{"type":"adaptive","display":"summarized"},"max_tokens":4096}`},
		{"disable overrides manual", OpenAIResponses, AnthropicMessages, `"reasoning":{"effort":"none","summary":"auto"}`, manual, `{"thinking":{"type":"disabled"},"max_tokens":4096}`},
		{"manual capped", OpenAIChat, AnthropicMessages, `"reasoning_effort":"high","max_completion_tokens":4096`, manual, `{"thinking":{"type":"enabled","budget_tokens":3072},"max_tokens":4096}`},
		{"manual minimum", OpenAIChat, AnthropicMessages, `"reasoning_effort":"high","max_tokens":1025`, manual, `{"thinking":{"type":"enabled","budget_tokens":1024},"max_tokens":1025}`},
		{"manual too small", OpenAIChat, AnthropicMessages, `"reasoning_effort":"low","max_tokens":1024`, manual, `{"max_tokens":1024}`},
		{"native manual too small", AnthropicMessages, AnthropicMessages, `"max_tokens":512`, manual, `{"max_tokens":512}`},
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
			if err != nil {
				t.Fatal(err)
			}
			var got, want map[string]any
			decoder := json.NewDecoder(bytes.NewReader(body))
			decoder.UseNumber()
			if err := decoder.Decode(&got); err != nil {
				t.Fatal(err)
			}
			decoder = json.NewDecoder(strings.NewReader(tc.want))
			decoder.UseNumber()
			if err := decoder.Decode(&want); err != nil {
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

func TestReasoningBudgetLadder(t *testing.T) {
	for _, tc := range []struct {
		budget int
		effort string
	}{
		{1024, "minimal"},
		{2048, "low"},
		{8192, "medium"},
		{16384, "high"},
		{32000, "xhigh"},
		{32001, "max"},
	} {
		if got := effortForReasoningBudget(tc.budget); got != tc.effort {
			t.Errorf("budget %d: got %q, want %q", tc.budget, got, tc.effort)
		}
	}

	if got := reasoningBudgetForEffort("max"); got != 32000 {
		t.Errorf("max budget: got %d, want 32000", got)
	}
}

func TestAnthropicManualReasoningUsesDefaultMaxTokens(t *testing.T) {
	body, err := wireCodec(AnthropicMessages).EncodeRequest(Request{
		Reasoning: Reasoning{Effort: "high"},
	}, EncodeOpts{Defaults: map[string]json.RawMessage{
		blockThink: json.RawMessage(`{"type":"enabled"}`),
		maxTokens:  json.RawMessage(`1025`),
	}})
	if err != nil {
		t.Fatal(err)
	}

	var got struct {
		MaxTokens int `json:"max_tokens"`
		Thinking  struct {
			Budget int `json:"budget_tokens"`
		}
	}
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatal(err)
	}

	if got.MaxTokens != 1025 || got.Thinking.Budget != 1024 {
		t.Fatalf("max_tokens=%d budget=%d", got.MaxTokens, got.Thinking.Budget)
	}
}
