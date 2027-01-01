package protocol

import (
	"bytes"
	"encoding/json"
	"testing"
)

func TestInspectFieldBoundaries(t *testing.T) {
	raw := []byte(`{ "model" : "m" , "a" : [ {"text":"a,}\"b"} ]  , "b": null , "c": -1.20e+2 }`)
	env, err := Inspect(raw)
	if err != nil {
		t.Fatal(err)
	}
	for key, want := range map[string]string{"a": `[ {"text":"a,}\"b"} ]`, "b": "null", "c": "-1.20e+2"} {
		got := env.Fields[key]
		if string(got) != want || cap(got) != len(got) || &got[0] != &raw[bytes.Index(raw, got)] {
			t.Fatalf("%s: expected bounded view of %s, got %s", key, want, got)
		}
	}
}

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
	if err != nil || &out[0] != &raw[0] {
		t.Fatal("lost original bytes", err)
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

func TestInspectLocatesFields(t *testing.T) {
	raw := " {\"mod\\u0065l\" : \"m\" ,\r\n\t\"a\\\\\":\"}\\\\\\\",\\\\\", \"b\":[{\"]\":[\"[\"]},-1.5e3 ]\n,\"c\" : { } , \"stream\":true } "
	e, err := Inspect([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"model": `"m"`, `a\`: `"}\\\",\\"`, "b": `[{"]":["["]},-1.5e3 ]`, "c": "{ }", "stream": "true"}
	if len(e.Fields) != len(want) || e.Model != "m" || !e.Stream {
		t.Fatalf("%+v", e)
	}
	for k, v := range want {
		if got := e.Fields[k]; string(got) != v || cap(got) != len(got) {
			t.Errorf("%q = %q, want %q", k, got, v)
		}
	}
	for _, bad := range []string{"", "[]", "{", `{"a":1,}`, `{"a":1}{`, `{"a":1,"\u0061":2}`, `{"Model":"m"}`, `{"a":"`} {
		if _, err := Inspect([]byte(bad)); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
}
