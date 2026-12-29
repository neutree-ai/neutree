package gatewaypolicies

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/neutree-ai/neutree/internal/icp/state"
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

	normalized, compiled, err := NormalizeAndCompile("http://neutree-callout:8090/", "global", chain)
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

func TestIntentItemRejectsCaseFoldedFieldNames(t *testing.T) {
	for _, key := range []string{"Has_Credential", "ha\u017f_credential"} {
		var item intentItem
		if err := json.Unmarshal([]byte(`{"id":"p","url":"http://policy","`+key+`":true}`), &item); err == nil {
			t.Fatalf("accepted non-lowercase ASCII field %q", key)
		}
	}

	item := intentItem{ID: "p", URL: "http://policy", HasCredential: true}
	normalized, err := normalizeChain(apiChain[intentItem]{Request: []intentItem{item}})
	if err != nil {
		t.Fatal(err)
	}
	if normalized.Request[0].HasCredential {
		t.Fatal("custom write retained has_credential")
	}
}

func TestNormalizeAllowsEmptyBuiltinBaseOnlyForCustomChains(t *testing.T) {
	custom := apiChain[intentItem]{Request: []intentItem{{ID: "p", URL: "http://policy"}}}
	if _, _, err := NormalizeAndCompile("", "global", custom); err != nil {
		t.Fatalf("custom chain rejected empty builtin base URL: %v", err)
	}

	builtin := apiChain[intentItem]{Request: []intentItem{{ID: "prompt", Builtin: builtinSystemPrompt, Config: json.RawMessage(`{"prefix":"policy"}`)}}}
	if _, _, err := NormalizeAndCompile("", "global", builtin); err == nil || !strings.Contains(err.Error(), "built-in callout service is not configured") {
		t.Fatalf("unexpected empty builtin base URL error: %v", err)
	}
	if err := ValidateBuiltinBaseURL(""); err != nil {
		t.Fatalf("empty builtin base URL rejected at startup validation: %v", err)
	}
}

func TestNormalizeRejectsRuntimeIncompatibleCustomFields(t *testing.T) {
	for _, tc := range []struct {
		name  string
		stage string
		item  intentItem
	}{
		{name: "forbidden forward header", stage: state.StageRequest, item: intentItem{ID: "p", URL: "http://policy", ForwardHeaders: []string{"Authorization"}}},
		{name: "forbidden write header", stage: state.StageRequest, item: intentItem{ID: "p", URL: "http://policy", WriteHeaders: []string{"Content-Length"}}},
		{name: "write header on response", stage: state.StageResponse, item: intentItem{ID: "p", URL: "http://policy", WriteHeaders: []string{"X-Team"}}},
		{name: "empty hostname", stage: state.StageRequest, item: intentItem{ID: "p", URL: "http://:8080/hook"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			chain := apiChain[intentItem]{}
			switch tc.stage {
			case state.StageRequest:
				chain.Request = []intentItem{tc.item}
			case state.StageResponse:
				chain.Response = []intentItem{tc.item}
			}
			if _, _, err := NormalizeAndCompile("http://neutree-callout:8090", "global", chain); err == nil {
				t.Fatal("accepted runtime-incompatible policy")
			}
		})
	}
}

func TestNormalizeClearsNullParams(t *testing.T) {
	var item intentItem
	if err := json.Unmarshal([]byte(`{"id":"p","url":"http://policy","params":null}`), &item); err != nil {
		t.Fatal(err)
	}
	if item.Params != nil {
		t.Fatalf("params null decoded as %q", item.Params)
	}
}

func TestNormalizeRejectsOversizedRevisionAndBuffer(t *testing.T) {
	longRevision := make([]byte, 129)
	for i := range longRevision {
		longRevision[i] = 'x'
	}
	for _, chain := range []apiChain[intentItem]{
		{Request: []intentItem{{ID: "p", URL: "http://policy", RequiredRevision: string(longRevision)}}},
		{ResponseStream: []intentItem{{ID: "p", URL: "http://policy", HoldbackBytes: 8, MaxBufferBytes: 8}}},
	} {
		if _, _, err := NormalizeAndCompile("http://neutree-callout:8090", "global", chain); err == nil {
			t.Fatal("accepted invalid limits")
		}
	}
}
