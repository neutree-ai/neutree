package gatewaypolicies

import (
	"bytes"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/neutree-ai/neutree/internal/icp/state"
)

func TestNormalizeAndCompileBuiltins(t *testing.T) {
	guard := json.RawMessage(`{"keywords":["FORBIDDEN"],"keyword_action":"deny","pii_types":["email","credit_card"],"pii_action":"mask"}`)
	explicitDeny := json.RawMessage(`{"deny_message":"` + defaultGuardrailDeny + `","keywords":["FORBIDDEN"],"keyword_action":"deny","pii_types":["email","credit_card"],"pii_action":"mask"}`)
	chain := apiChain[intentItem]{
		Request: []intentItem{
			{PolicyItem: state.PolicyItem{ID: "headers"}, Builtin: builtinHeaderModifier, Config: json.RawMessage(`{"headers":[{"name":"X-Tenant","value":"dept-a"},{"name":"x-Region","value":"west"}]}`)},
			{PolicyItem: state.PolicyItem{ID: "prompt"}, Builtin: builtinSystemPrompt, Config: json.RawMessage(`{"prefix":"follow policy"}`)},
			{PolicyItem: state.PolicyItem{ID: "guard"}, Builtin: builtinContentGuardrail, Config: guard},
		},
		Response:       []intentItem{{PolicyItem: state.PolicyItem{ID: "guard"}, Builtin: builtinContentGuardrail, Config: guard}},
		ResponseStream: []intentItem{{PolicyItem: state.PolicyItem{ID: "guard"}, Builtin: builtinContentGuardrail, Config: explicitDeny}},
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

	const rejectOversize = "reject"
	header := compiled.Request[0]
	if header.URL != "http://neutree-callout:8090/v1/header-modifier" || header.Input != "metadata" ||
		header.OnOversize != rejectOversize || !slices.Equal(header.WriteHeaders, []string{"X-Tenant", "x-Region"}) {
		t.Fatalf("unexpected header policy: %+v", header)
	}
	prompt := compiled.Request[1]
	if prompt.URL != "http://neutree-callout:8090/v1/system-prompt" || prompt.Input != "conversation" || prompt.OnOversize != "truncate" {
		t.Fatalf("unexpected prompt policy: %+v", prompt)
	}
	if compiled.Request[2].OnOversize != rejectOversize {
		t.Fatalf("unexpected guardrail oversize mode: %+v", compiled.Request[2])
	}
	stream := compiled.ResponseStream[0]
	if stream.WindowBytes != 256 || stream.HoldbackBytes != 128 || stream.ContextTailBytes != 128 || stream.WindowMaxWaitMS != 80 {
		t.Fatalf("unexpected stream limits: %+v", stream)
	}
}

func TestContentGuardrailStreamHoldbackFollowsRules(t *testing.T) {
	for _, tc := range []struct {
		name, config string
		want         int
	}{
		{
			name:   "longest keyword in bytes",
			config: `{"keywords":["go","private","秘密"],"keyword_action":"audit"}`,
			want:   6,
		},
		{
			name:   "single byte keyword",
			config: `{"keywords":["x"],"keyword_action":"deny"}`,
			want:   0,
		},
		{
			name:   "pii keeps conservative holdback",
			config: `{"keywords":["private"],"keyword_action":"audit","pii_types":["cn_phone"],"pii_action":"mask"}`,
			want:   128,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			item := intentItem{
				PolicyItem: state.PolicyItem{ID: "guard"},
				Builtin:    builtinContentGuardrail,
				Config:     json.RawMessage(tc.config),
			}
			chain := apiChain[intentItem]{
				Response:       []intentItem{item},
				ResponseStream: []intentItem{item},
			}
			_, compiled, err := NormalizeAndCompile("http://neutree-callout:8090/", "global", chain)
			if err != nil {
				t.Fatal(err)
			}
			if got := compiled.ResponseStream[0].HoldbackBytes; got != tc.want {
				t.Fatalf("holdback = %d, want %d", got, tc.want)
			}
		})
	}
}

func TestBuiltinIntentAndResponseOmitEmptyURL(t *testing.T) {
	chain := apiChain[intentItem]{
		Request: []intentItem{{PolicyItem: state.PolicyItem{ID: "prompt"}, Builtin: builtinSystemPrompt, Config: json.RawMessage(`{"prefix":"policy"}`)}},
	}

	normalized, _, err := NormalizeAndCompile("http://neutree-callout:8090", "global", chain)
	if err != nil {
		t.Fatal(err)
	}

	raw, err := json.Marshal(normalized)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(raw, []byte(`"url"`)) {
		t.Fatalf("builtin intent serialized an empty URL: %s", raw)
	}

	response, err := json.Marshal(redact(GatewayPolicy{Chain: normalized}))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(response, []byte(`"url"`)) {
		t.Fatalf("builtin response serialized an empty URL: %s", response)
	}
}

func TestNormalizeRejectsInvalidBuiltinChains(t *testing.T) {
	guard := intentItem{PolicyItem: state.PolicyItem{ID: "guard"}, Builtin: builtinContentGuardrail, Config: json.RawMessage(`{"pii_types":["cn_phone"],"pii_action":"mask"}`)}
	for _, tc := range []struct {
		name  string
		chain apiChain[intentItem]
	}{
		{name: "output response without stream", chain: apiChain[intentItem]{Response: []intentItem{guard}}},
		{name: "header in response", chain: apiChain[intentItem]{Response: []intentItem{{PolicyItem: state.PolicyItem{ID: "h"}, Builtin: builtinHeaderModifier, Config: json.RawMessage("{\"headers\":[{\"name\":\"X-Tenant\",\"value\":\"a\"}]}")}}}},
		{name: "inconsistent output config", chain: apiChain[intentItem]{Response: []intentItem{guard}, ResponseStream: []intentItem{{PolicyItem: state.PolicyItem{ID: "guard"}, Builtin: builtinContentGuardrail, Config: json.RawMessage(`{"pii_types":["cn_id_card"],"pii_action":"mask"}`)}}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, _, err := normalizeChain(tc.chain); err == nil {
				t.Fatal("accepted invalid builtin chain")
			}
		})
	}
}

func TestBuiltinRejectsExplicitExternalField(t *testing.T) {
	var item intentItem
	if err := json.Unmarshal([]byte(`{"id":"p","builtin":"header_modifier","url":"","config":{"headers":[{"name":"X-Team","value":"a"}]}}`), &item); err != nil {
		t.Fatal(err)
	}
	if _, _, err := normalizeChain(apiChain[intentItem]{Request: []intentItem{item}}); err == nil {
		t.Fatal("accepted external field on builtin policy")
	}
}

func TestNormalizeAcceptsAllBuiltinPIITypes(t *testing.T) {
	config := json.RawMessage(`{"pii_types":["email","credit_card","cn_phone","cn_id_card"],"pii_action":"audit"}`)
	chain := apiChain[intentItem]{Request: []intentItem{{PolicyItem: state.PolicyItem{ID: "guard"}, Builtin: builtinContentGuardrail, Config: config}}}
	if _, _, err := normalizeChain(chain); err != nil {
		t.Fatalf("accepted PII types were rejected: %v", err)
	}

	duplicate := apiChain[intentItem]{Request: []intentItem{{PolicyItem: state.PolicyItem{ID: "guard"}, Builtin: builtinContentGuardrail, Config: json.RawMessage(`{"pii_types":["email","email"],"pii_action":"audit"}`)}}}
	if _, _, err := normalizeChain(duplicate); err == nil {
		t.Fatal("accepted duplicate PII types")
	}
}

func TestNormalizeAllowsEmptyBuiltinBaseOnlyForCustomChains(t *testing.T) {
	custom := apiChain[intentItem]{Request: []intentItem{{PolicyItem: state.PolicyItem{ID: "p", URL: "http://policy"}}}}
	if _, _, err := NormalizeAndCompile("", "global", custom); err != nil {
		t.Fatalf("custom chain rejected empty builtin base URL: %v", err)
	}

	builtin := apiChain[intentItem]{Request: []intentItem{{PolicyItem: state.PolicyItem{ID: "prompt"}, Builtin: builtinSystemPrompt, Config: json.RawMessage(`{"prefix":"policy"}`)}}}
	if _, _, err := NormalizeAndCompile("", "global", builtin); err == nil || !strings.Contains(err.Error(), "built-in callout service is not configured") {
		t.Fatalf("unexpected empty builtin base URL error: %v", err)
	}

	builtin.Request[0].Config = json.RawMessage(`{"prefix":""}`)
	if _, _, err := NormalizeAndCompile("", "global", builtin); err == nil || !strings.Contains(err.Error(), "system_prompt prefix") {
		t.Fatalf("expected config error before missing service URL, got %v", err)
	}

	if err := ValidateBuiltinBaseURL(""); err != nil {
		t.Fatalf("empty builtin base URL rejected at startup validation: %v", err)
	}
}
