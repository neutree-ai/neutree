package protocol

import (
	"bytes"
	"encoding/json"
	"testing"
)

func TestInspectAndRewrite(t *testing.T) {
	for _, raw := range []string{`{"mo\u0064el":"a","model":"b"}`, `{"Model":"a","model":"b"}`, `{"messages":[],"messages":[]}`, `{}{}`} {
		if _, err := Inspect([]byte(raw)); err == nil {
			t.Errorf("accepted %s", raw)
		}
	}
	raw := []byte(`{ "model": "v", "temperature":0, "max_completion_tokens":0, "extra":false, "messages":[{"role":"user","content":"hi"}] }`)
	e, err := Inspect(raw)
	if err != nil {
		t.Fatal(err)
	}
	out, err := RewriteSame(OpenAIChat, e, map[string]json.RawMessage{"max_tokens": []byte("256"), "temperature": []byte("0.8"), "extra": []byte("true")})
	if err != nil || &out[0] != &raw[0] || !e.HasPrefix {
		t.Fatal("lost original bytes or affinity", err)
	}
	e, err = Inspect([]byte(`{"model":"v","stream":true,"stream_options":{"other":4}}`))
	if err != nil {
		t.Fatal(err)
	}
	out, err = RewriteSame(OpenAIChat, e, nil)
	if err != nil || e.ClientUsage || !bytes.Contains(out, []byte(`"other":4`)) || !bytes.Contains(out, []byte(`"include_usage":true`)) {
		t.Fatal(string(out), err)
	}
	for _, tc := range []struct {
		wire                   ID
		body, defaultKey, want string
	}{
		{OpenAIChat, `{"max_completion_tokens":null,"temperature":null}`, maxTokens, `{"max_tokens":128,"temperature":null}`},
		{OpenAIChat, `{"max_tokens":null}`, completionMaxTokens, `{"max_completion_tokens":128}`},
		{OpenAIChat, `{"max_tokens":0,"max_completion_tokens":null}`, "temperature", `{"max_tokens":0,"temperature":128}`},
		{OpenAIChat, `{ "max_tokens":0, "max_completion_tokens":null }`, completionMaxTokens, `{ "max_tokens":0, "max_completion_tokens":null }`},
		{AnthropicMessages, `{"temperature":null,"max_tokens":null}`, "temperature", `{"max_tokens":4096,"temperature":128}`},
	} {
		env, err := Inspect([]byte(tc.body))
		if err != nil {
			t.Fatal(err)
		}
		out, err := RewriteSame(tc.wire, env, map[string]json.RawMessage{tc.defaultKey: []byte("128")})
		if err != nil || string(out) != tc.want {
			t.Fatalf("%s → %s, want %s: %v", tc.body, out, tc.want, err)
		}
	}
}

func TestSystemAndInputAffinity(t *testing.T) {
	// Equivalent roles across the three APIs should select the same prefix.
	var want Envelope
	for _, body := range []string{
		`{"messages":[{"role":"developer","content":"system"},{"role":"user","content":"question"}]}`,
		`{"system":"system","messages":[{"role":"user","content":"question"}]}`,
		`{"system":null,"instructions":"system","input":"question"}`,
		`{"instructions":null,"input":[{"type":"message","role":"system","content":"system"},{"role":"user","content":"question"}]}`,
	} {
		got, err := Inspect([]byte(body))
		if err != nil || !got.HasPrefix {
			t.Fatal(body, err)
		}
		if want.HasPrefix && got.PrefixHash != want.PrefixHash {
			t.Fatal(body, got.PrefixHash, want.PrefixHash)
		}
		want = got
	}
}

func TestNativeResponsesDefaults(t *testing.T) {
	e, err := Inspect([]byte(`{"input":"hi","tools":[{"type":"function","name":"f","description":"preserve me"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	out, err := RewriteSame(OpenAIResponses, e, nil)
	if err != nil || !bytes.Contains(out, []byte(`"store":false`)) || !bytes.Contains(out, []byte(`"strict":false`)) || !bytes.Contains(out, []byte("preserve me")) {
		t.Fatal(string(out), err)
	}
}
