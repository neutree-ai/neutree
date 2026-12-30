package gatewaypolicies

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/neutree-ai/neutree/internal/icp/plugins/callout"
	"github.com/neutree-ai/neutree/internal/icp/proxy"
	"github.com/neutree-ai/neutree/internal/icp/state"
)

func TestNormalizeAndCompileBuiltins(t *testing.T) {
	guard := json.RawMessage(`{"keywords":["FORBIDDEN"],"keyword_action":"deny","pii_types":["cn_phone"],"pii_action":"mask"}`)
	explicitDeny := json.RawMessage(`{"deny_message":"` + defaultGuardrailDeny + `","keywords":["FORBIDDEN"],"keyword_action":"deny","pii_types":["cn_phone"],"pii_action":"mask"}`)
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
	require.Equal(t, state.MaxMaxRequestBytes, compiled.Request[2].MaxRequestBytes)
	require.Equal(t, 3000, compiled.Request[2].TimeoutMS)
	for _, stage := range []string{state.StageResponse, state.StageResponseStream} {
		item := compiled.Stage(stage)[0]
		require.Zero(t, item.MaxRequestBytes, stage)
		require.Zero(t, item.TimeoutMS, stage)
	}
	stream := compiled.ResponseStream[0]
	if stream.WindowBytes != 256 || stream.HoldbackBytes != 128 || stream.ContextTailBytes != 128 || stream.WindowMaxWaitMS != 80 {
		t.Fatalf("unexpected stream limits: %+v", stream)
	}
}

func TestContentGuardrailRequestLimit(t *testing.T) {
	guard := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload callout.RequestPayload
		if !assert.NoError(t, json.NewDecoder(r.Body).Decode(&payload)) ||
			!assert.Len(t, payload.Messages, 1) || !assert.Len(t, payload.Messages[0].Parts, 1) {
			return
		}
		part := payload.Messages[0].Parts[0]
		fmt.Fprintf(w, `{"decision":"allow","mutations":{"messages":[{"id":%d,"text":%q}]}}`,
			part.ID, strings.ReplaceAll(part.Text, "13800138000", "138****8000"))
	}))
	defer guard.Close()

	filler := strings.Repeat("x", 600<<10)
	var upstreamCalls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamCalls.Add(1)
		var body struct{ Messages []struct{ Content string } }
		if assert.NoError(t, json.NewDecoder(r.Body).Decode(&body)) && assert.Len(t, body.Messages, 1) {
			assert.True(t, body.Messages[0].Content == filler+"138****8000", "expected the full masked message")
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"choices":[{"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`)
	}))
	defer upstream.Close()

	chain := apiChain[intentItem]{Request: []intentItem{{
		PolicyItem: state.PolicyItem{ID: "guard"}, Builtin: builtinContentGuardrail,
		Config: json.RawMessage(`{"pii_types":["cn_phone"],"pii_action":"mask"}`),
	}}}
	_, compiled, err := NormalizeAndCompile(guard.URL, "global", chain)
	require.NoError(t, err)
	store := &state.Store{}
	require.NoError(t, store.Apply(state.ConfigReplaceEvent(state.ConfigSnapshot{
		Kong: upstream.URL, Policies: map[string]state.PolicyChain{"global": compiled},
	})))
	var opts callout.Options
	o, err := proxy.ParseOptions([]string{"--callout-allow-cidrs=127.0.0.1/32"}, &opts)
	require.NoError(t, err)
	app := proxy.NewServer(o, store)
	app.Plugins = append(app.Plugins, callout.New(opts).Factory())

	post := func(text string) *httptest.ResponseRecorder {
		body := `{"model":"m","messages":[{"role":"user","content":"` + text + `"}]}`
		req := httptest.NewRequest(http.MethodPost, "/workspace/ws/endpoint/ep/v1/chat/completions", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		app.ServeHTTP(rec, req)
		return rec
	}

	allowed := post(filler + "13800138000")
	require.Equal(t, http.StatusOK, allowed.Code, allowed.Body.String())
	require.EqualValues(t, 1, upstreamCalls.Load())

	rejected := post(strings.Repeat("x", state.MaxMaxRequestBytes+1))
	require.Equal(t, http.StatusRequestEntityTooLarge, rejected.Code)
	require.Contains(t, rejected.Body.String(), `"code":"payload_too_large"`)
	require.EqualValues(t, 1, upstreamCalls.Load())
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
