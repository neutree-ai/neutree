package gatewaypolicies

import (
	"bytes"
	"encoding/json"
	"testing"
)

func TestNormalizeAndCompileBuiltins(t *testing.T) {
	guard := json.RawMessage(`{"keywords":["FORBIDDEN"],"keyword_action":"deny","pii_types":["cn_phone"],"pii_action":"mask"}`)
	chain := apiChain[intentItem]{
		Request: []intentItem{
			{ID: "headers", Builtin: builtinHeaderModifier, Config: json.RawMessage(`{"headers":[{"name":"X-Tenant","value":"dept-a"}]}`)},
			{ID: "prompt", Builtin: builtinSystemPrompt, Config: json.RawMessage(`{"prefix":"follow policy"}`)},
			{ID: "guard", Builtin: builtinContentGuardrail, Config: guard},
		},
		Response:       []intentItem{{ID: "guard", Builtin: builtinContentGuardrail, Config: guard}},
		ResponseStream: []intentItem{{ID: "guard", Builtin: builtinContentGuardrail, Config: guard}},
	}

	normalized, compiled, err := NormalizeAndCompile("http://neutree-callout:8090/", chain)
	if err != nil {
		t.Fatal(err)
	}
	if normalized.Request[0].FailMode != "open" || normalized.Request[1].FailMode != "close" {
		t.Fatalf("unexpected builtin fail modes: %+v", normalized.Request)
	}
	if !bytes.Contains(normalized.Request[2].Config, []byte(defaultGuardrailDeny)) {
		t.Fatalf("guardrail default deny message missing: %s", normalized.Request[2].Config)
	}

	header := compiled.Request[0]
	if header.URL != "http://neutree-callout:8090/v1/header-modifier" || header.Input != "metadata" || len(header.WriteHeaders) != 1 || header.WriteHeaders[0] != "X-Tenant" {
		t.Fatalf("unexpected header policy: %+v", header)
	}
	prompt := compiled.Request[1]
	if prompt.URL != "http://neutree-callout:8090/v1/system-prompt" || prompt.Input != "conversation" {
		t.Fatalf("unexpected prompt policy: %+v", prompt)
	}
	stream := compiled.ResponseStream[0]
	if stream.WindowBytes != 256 || stream.HoldbackBytes != 128 || stream.ContextTailBytes != 128 || stream.WindowMaxWaitMS != 80 {
		t.Fatalf("unexpected stream limits: %+v", stream)
	}
}

func TestNormalizeRejectsInvalidBuiltinChains(t *testing.T) {
	guard := intentItem{ID: "guard", Builtin: builtinContentGuardrail, Config: json.RawMessage(`{"pii_types":["cn_phone"],"pii_action":"mask"}`)}
	for _, tc := range []struct {
		name  string
		chain apiChain[intentItem]
	}{
		{name: "output response without stream", chain: apiChain[intentItem]{Response: []intentItem{guard}}},
		{name: "header in response", chain: apiChain[intentItem]{Response: []intentItem{{ID: "h", Builtin: builtinHeaderModifier, Config: json.RawMessage(`{"headers":[{"name":"X-Tenant","value":"a"}]}`)}}}},
		{name: "inconsistent output config", chain: apiChain[intentItem]{Response: []intentItem{guard}, ResponseStream: []intentItem{{ID: "guard", Builtin: builtinContentGuardrail, Config: json.RawMessage(`{"pii_types":["cn_id_card"],"pii_action":"mask"}`)}}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := normalizeChain(tc.chain); err == nil {
				t.Fatal("accepted invalid builtin chain")
			}
		})
	}
}

func TestIntentItemStrictDecode(t *testing.T) {
	var item intentItem
	if err := json.Unmarshal([]byte(`{"id":"p","url":"http://policy","unknown":true}`), &item); err == nil {
		t.Fatal("accepted unknown policy item field")
	}
	if err := json.Unmarshal([]byte(`{"id":"p","builtin":"header_modifier","url":""}`), &item); err != nil {
		t.Fatal(err)
	}
	if _, err := normalizeChain(apiChain[intentItem]{Request: []intentItem{item}}); err == nil {
		t.Fatal("accepted external field on builtin policy")
	}
}
