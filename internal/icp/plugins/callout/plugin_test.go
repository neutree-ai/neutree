package callout

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/neutree-ai/neutree/internal/icp/event"
	"github.com/neutree-ai/neutree/internal/icp/protocol"
	"github.com/neutree-ai/neutree/internal/icp/proxy"
	"github.com/neutree-ai/neutree/internal/icp/source"
	"github.com/neutree-ai/neutree/internal/icp/state"
)

type recordSink chan proxy.Record

func (s recordSink) Enqueue(r proxy.Record) bool {
	select {
	case s <- r:
		return true
	default:
		return false
	}
}
func (recordSink) Drain(context.Context) error { return nil }

// Use a local interface address; the production dialer deliberately rejects loopback.
func policyServer(t *testing.T, handler http.HandlerFunc) *httptest.Server {
	t.Helper()
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range addrs {
		ip, _, err := net.ParseCIDR(a.String())
		if err != nil || ip.To4() == nil || !ip.IsGlobalUnicast() {
			continue
		}
		ln, err := net.Listen("tcp4", net.JoinHostPort(ip.String(), "0"))
		if err != nil {
			continue
		}
		s := httptest.NewUnstartedServer(handler)
		s.Listener.Close()
		s.Listener = ln
		s.Start()
		t.Cleanup(s.Close)
		return s
	}
	t.Fatal("callout integration requires a non-loopback IPv4 interface")
	return nil
}
func calloutApp(t *testing.T, kong string, service *httptest.Server, chain state.PolicyChain) *proxy.Server {
	t.Helper()
	s, _ := calloutAppWithPlugin(t, kong, service, chain)
	return s
}

func calloutAppWithPlugin(t *testing.T, kong string, service *httptest.Server, chain state.PolicyChain) (*proxy.Server, *Plugin) {
	t.Helper()
	host, _, err := net.SplitHostPort(service.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	var opts Options
	o, err := proxy.ParseOptions([]string{
		"--sse-keepalive-seconds=0",
		"--callout-allow-cidrs=" + host + "/32",
	}, &opts)
	if err != nil {
		t.Fatal(err)
	}
	cfg := &state.Store{}
	if err := cfg.Apply(state.ConfigReplaceEvent(state.ConfigSnapshot{Kong: kong})); err != nil {
		t.Fatal(err)
	}
	s := proxy.NewServer(o, cfg)
	plugin := New(opts)
	s.Plugins = append(s.Plugins, plugin.Factory())
	s.MetricsWriters = append(s.MetricsWriters, plugin.WriteMetrics)
	if err := s.Store.Apply(state.PolicyUpsertEvent("global", chain)); err != nil {
		t.Fatal(err)
	}
	return s, plugin
}

const chatPath = "/workspace/ws/endpoint/ep/v1/chat/completions"
const proxyInternal = "X-Neutree-Internal-"

func post(path, body string) *http.Request {
	r := httptest.NewRequest("POST", path, strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	return r
}

func TestCalloutMutatesRequestAndSameWireResponse(t *testing.T) {
	orig := `{"model":"A","messages":[{"role":"user","content":"before"}],"vendor_field":9}`
	policy := policyServer(t, func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Stage   string
			Headers http.Header
			Blocks  []struct {
				ID   int
				Text string
			}
			Principal any
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			return
		}
		if req.Principal != nil || req.Headers.Get("Authorization") != "" || r.Header.Get("Authorization") != "" || req.Headers.Get("X-Team") != "platform" || req.Headers.Get("X-Tenant-Id") != "tenant" {
			t.Error("incorrect callout header projection")
		}
		switch req.Stage {
		case "ingress":
			io.WriteString(w, `{"decision":"allow","mutations":{"set_headers":{"X-Dept":"risk"}}}`)
		case "request":
			io.WriteString(w, `{"decision":"allow","mutations":{"model":"B","messages":[{"id":0,"text":"after"}]}}`)
		case "response":
			if len(req.Blocks) != 1 || req.Blocks[0].Text != "original" {
				t.Error(req.Blocks)
			}
			io.WriteString(w, `{"decision":"allow","mutations":{"text":[{"id":0,"text":"edited"}]}}`)
		default:
			t.Error(req.Stage)
		}
	})
	kong := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		env, err := protocol.Inspect(b)
		if err != nil {
			t.Error(err)
			return
		}
		if env.Model != "B" || r.Header.Get(proxyInternal+"Model") != "B" || !strings.Contains(string(b), "after") || env.Fields["vendor_field"] == nil || r.Header.Get("X-Dept") != "risk" {
			t.Error("inconsistent rewritten request", string(b), r.Header.Get(proxyInternal+"Model"))
		}
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"model":"B","choices":[{"message":{"role":"assistant","content":"original"},"finish_reason":"stop"}]}`)
	}))
	defer kong.Close()
	p := state.PolicyItem{ID: "iam", URL: policy.URL, ForwardHeaders: []string{"X-Team", "x-tenant-id"}, AllowMutations: []string{"set_headers"}, WriteHeaders: []string{"X-Dept"}}
	q := p
	q.ID = "route"
	q.Input = "conversation"
	q.AllowMutations = []string{"model", "messages"}
	o := p
	o.ID = "output"
	o.AllowMutations = []string{"text"}
	app := calloutApp(t, kong.URL, policy, state.PolicyChain{Ingress: []state.PolicyItem{p}, Request: []state.PolicyItem{q}, Response: []state.PolicyItem{o}})
	r := post(chatPath, orig)
	r.Header.Set("Authorization", "Bearer secret")
	r.Header.Set("X-Team", "platform")
	r.Header.Set("X-Tenant-Id", "tenant")
	rec := httptest.NewRecorder()
	app.ServeHTTP(rec, r)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "edited") || strings.Contains(rec.Body.String(), "original") {
		t.Fatal(rec.Code, rec.Body.String())
	}
}

func TestAnthropicCalloutMutationPreservesToolArgumentsForOpenAIUpstream(t *testing.T) {
	const (
		prefix = "/workspace/ws/external-endpoint/ep"
		want   = `{"z":1,"command":"go vet ./... && ls > /tmp/x","a":2}`
		body   = `{"model":"m","max_tokens":8,"messages":[{"role":"assistant","content":[{"type":"text","text":"before"},{"type":"tool_use","id":"call-1","name":"bash","input":` + want + `}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"call-1","content":[{"type":"text","text":"result"}]}]},{"role":"user","content":"latest"}]}`
	)
	var upstreamBody []byte
	policy := policyServer(t, func(w http.ResponseWriter, _ *http.Request) {
		io.WriteString(w, `{"decision":"allow","mutations":{"messages":[{"id":0,"text":"after"}]}}`)
	})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamBody, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`)
	}))
	defer upstream.Close()
	app := calloutApp(t, upstream.URL, policy, state.PolicyChain{Request: []state.PolicyItem{{ID: "edit", URL: policy.URL, Input: state.InputConversation, AllowMutations: []string{"messages"}}}})
	if err := app.Store.Apply(state.RouteUpsertEvent(prefix, state.Route{SupportedProtocols: []string{string(protocol.OpenAIChat)}})); err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	app.ServeHTTP(rec, post(prefix+"/anthropic/v1/messages", body))
	var req struct {
		Messages []struct {
			ToolCalls []struct {
				Function struct{ Arguments string } `json:"function"`
			} `json:"tool_calls"`
		} `json:"messages"`
	}
	if rec.Code != http.StatusOK || json.Unmarshal(upstreamBody, &req) != nil || len(req.Messages) != 3 || len(req.Messages[0].ToolCalls) != 1 || req.Messages[0].ToolCalls[0].Function.Arguments != want {
		t.Fatalf("status=%d args=%+v raw=%s", rec.Code, req.Messages, upstreamBody)
	}
}

func TestCalloutNoOpMessagesSkipsRewriteRequest(t *testing.T) {
	const original = `{ "model" : "m", "messages" : [ { "role" : "user", "content" : "same" } ] }`
	var got string
	policy := policyServer(t, func(w http.ResponseWriter, _ *http.Request) {
		io.WriteString(w, `{"decision":"allow","mutations":{"messages":[]}}`)
	})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		got = string(raw)
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"choices":[]}`)
	}))
	defer upstream.Close()
	app := calloutApp(t, upstream.URL, policy, state.PolicyChain{Request: []state.PolicyItem{{ID: "noop", URL: policy.URL, Input: state.InputConversation, AllowMutations: []string{"messages"}}}})
	rec := httptest.NewRecorder()
	app.ServeHTTP(rec, post(chatPath, original))
	if rec.Code != http.StatusOK || got != original {
		t.Fatalf("status=%d body=%q", rec.Code, got)
	}
}

func TestCalloutSameWireStreamRewritePreservesUnescapedChars(t *testing.T) {
	const body = `{"model":"m","stream":true,"messages":[{"role":"assistant","content":null,"tool_calls":[{"id":"c1","type":"function","function":{"name":"sh","arguments":"{\"cmd\":\"a < b && c > d\"}"}}]},{"role":"user","content":"before"}]}`
	var got string
	policy := policyServer(t, func(w http.ResponseWriter, _ *http.Request) {
		io.WriteString(w, `{"decision":"allow","mutations":{"messages":[{"id":0,"text":"x < y && y > z"}]}}`)
	})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		got = string(raw)
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer upstream.Close()
	app := calloutApp(t, upstream.URL, policy, state.PolicyChain{Request: []state.PolicyItem{{ID: "edit", URL: policy.URL, Input: state.InputConversation, AllowMutations: []string{"messages"}}}})
	rec := httptest.NewRecorder()
	app.ServeHTTP(rec, post(chatPath, body))
	if rec.Code != http.StatusOK || !strings.Contains(got, `"include_usage":true`) || !strings.Contains(got, `a < b && c > d`) || !strings.Contains(got, `x < y && y > z`) {
		t.Fatalf("status=%d body=%s", rec.Code, got)
	}
}

func compactRaw(t *testing.T, raw json.RawMessage) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := json.Compact(&buf, raw); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func assertRequestPrefix(t *testing.T, previous, next string) {
	t.Helper()
	old, err := protocol.Inspect([]byte(previous))
	if err != nil {
		t.Fatal(err)
	}
	now, err := protocol.Inspect([]byte(next))
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"system", "instructions", "tools"} {
		if old.Fields[key] != nil && !bytes.Equal(compactRaw(t, old.Fields[key]), compactRaw(t, now.Fields[key])) {
			t.Fatalf("%s changed across turns: %s -> %s", key, old.Fields[key], now.Fields[key])
		}
	}
	listKey := "messages"
	if old.Fields["input"] != nil {
		listKey = "input"
	}
	var oldItems, newItems []json.RawMessage
	if err := json.Unmarshal(old.Fields[listKey], &oldItems); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(now.Fields[listKey], &newItems); err != nil {
		t.Fatal(err)
	}
	if len(newItems) < len(oldItems) {
		t.Fatalf("%s shrank: %d -> %d", listKey, len(oldItems), len(newItems))
	}
	for i := range oldItems {
		if !bytes.Equal(compactRaw(t, oldItems[i]), compactRaw(t, newItems[i])) {
			t.Fatalf("%s[%d] changed across turns: %s -> %s", listKey, i, oldItems[i], newItems[i])
		}
	}
}

func TestChainedCalloutEditsPreserveCrossTurnPrefixes(t *testing.T) {
	const (
		prefix    = "/workspace/ws/external-endpoint/ep"
		inputTool = `{"z": 1, "command": "echo  hello && ls > /tmp/x", "a": 2}`
		chatResp  = `{"choices":[{"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`
		anthResp  = `{"id":"msg_1","type":"message","role":"assistant","model":"m","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`
		respResp  = `{"id":"resp_1","object":"response","status":"completed","model":"m","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}]}]}`
	)
	for _, tc := range []struct {
		name, path, body1, body2, upstreamResp string
		upstreamWire                           protocol.ID
	}{
		{
			name:         "anthropic to chat",
			path:         prefix + "/anthropic/v1/messages",
			upstreamWire: protocol.OpenAIChat,
			upstreamResp: chatResp,
			body1:        `{"model":"m","system":[{"type":"text","text":"rules"}],"tools":[{"name":"shell","description":"run commands","input_schema":{"type":"object"}}],"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"call-1","name":"shell","input":` + inputTool + `}]},{"role":"user","content":"history"}]}`,
			body2:        `{"model":"m","system":[{"type":"text","text":"rules"}],"tools":[{"name":"shell","description":"run commands","input_schema":{"type":"object"}}],"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"call-1","name":"shell","input":` + inputTool + `}]},{"role":"user","content":"history"},{"role":"user","content":"seed"}]}`,
		},
		{
			name:         "anthropic to anthropic",
			path:         prefix + "/anthropic/v1/messages",
			upstreamWire: protocol.AnthropicMessages,
			upstreamResp: anthResp,
			body1:        `{"model":"m","max_tokens":8,"system":[{"type":"text","text":"rules"}],"tools":[{"name":"shell","description":"run commands","input_schema":{"type":"object"}}],"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"call-1","name":"shell","input":` + inputTool + `}]},{"role":"user","content":"history"}]}`,
			body2:        `{"model":"m","max_tokens":8,"system":[{"type":"text","text":"rules"}],"tools":[{"name":"shell","description":"run commands","input_schema":{"type":"object"}}],"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"call-1","name":"shell","input":` + inputTool + `}]},{"role":"user","content":"history"},{"role":"user","content":"seed"}]}`,
		},
		{
			name:         "chat to chat",
			path:         chatPath,
			upstreamWire: protocol.OpenAIChat,
			upstreamResp: chatResp,
			body1:        `{"model":"m","messages":[{"role":"system","content":"rules"},{"role":"assistant","tool_calls":[{"id":"call-1","type":"function","function":{"name":"shell","arguments":"{\"z\": 1, \"command\": \"echo  hello && ls > /tmp/x\", \"a\": 2}"}}]},{"role":"user","content":"history"}],"tools":[{"type":"function","function":{"name":"shell","description":"run commands","parameters":{"type":"object"}}}]}`,
			body2:        `{"model":"m","messages":[{"role":"system","content":"rules"},{"role":"assistant","tool_calls":[{"id":"call-1","type":"function","function":{"name":"shell","arguments":"{\"z\": 1, \"command\": \"echo  hello && ls > /tmp/x\", \"a\": 2}"}}]},{"role":"user","content":"history"},{"role":"user","content":"seed"}],"tools":[{"type":"function","function":{"name":"shell","description":"run commands","parameters":{"type":"object"}}}]}`,
		},
		{
			name:         "responses to responses",
			path:         prefix + "/v1/responses",
			upstreamWire: protocol.OpenAIResponses,
			upstreamResp: respResp,
			body1:        `{"model":"m","instructions":"rules","tools":[{"type":"function","name":"shell","description":"run commands","parameters":{"type":"object"}}],"input":[{"type":"function_call","call_id":"call-1","name":"shell","arguments":"{\"z\": 1, \"command\": \"echo  hello && ls > /tmp/x\", \"a\": 2}"},{"type":"function_call_output","call_id":"call-1","output":"history"}]}`,
			body2:        `{"model":"m","instructions":"rules","tools":[{"type":"function","name":"shell","description":"run commands","parameters":{"type":"object"}}],"input":[{"type":"function_call","call_id":"call-1","name":"shell","arguments":"{\"z\": 1, \"command\": \"echo  hello && ls > /tmp/x\", \"a\": 2}"},{"type":"function_call_output","call_id":"call-1","output":"history"},{"role":"user","content":"seed"}]}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			policy := policyServer(t, func(w http.ResponseWriter, r *http.Request) {
				var request Request
				if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
					t.Error(err)
					return
				}
				var last MessagePart
				if len(request.Messages) > 0 && len(request.Messages[len(request.Messages)-1].Parts) > 0 {
					last = request.Messages[len(request.Messages)-1].Parts[0]
				}
				text := ""
				switch {
				case strings.HasSuffix(request.PolicyID, "/A") && last.Text == "seed":
					text = "A:seed"
				case strings.HasSuffix(request.PolicyID, "/B") && last.Text == "A:seed":
					text = "B:A:seed"
				}
				if text == "" {
					io.WriteString(w, `{"decision":"allow"}`)
					return
				}
				response := fmt.Sprintf(`{"decision":"allow","mutations":{"messages":[{"id":%d,"text":%q}]}}`, last.ID, text)
				io.WriteString(w, response)
			})
			upstreamBodies := make([]string, 0, 2)
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				upstreamBodies = append(upstreamBodies, string(body))
				w.Header().Set("Content-Type", "application/json")
				io.WriteString(w, tc.upstreamResp)
			}))
			defer upstream.Close()
			app := calloutApp(t, upstream.URL, policy, state.PolicyChain{Request: []state.PolicyItem{
				{ID: "A", URL: policy.URL, Input: state.InputConversation, AllowMutations: []string{"messages"}},
				{ID: "B", URL: policy.URL, Input: state.InputConversation, AllowMutations: []string{"messages"}},
			}})
			if err := app.Store.Apply(state.RouteUpsertEvent(prefix, state.Route{SupportedProtocols: []string{string(tc.upstreamWire)}})); err != nil {
				t.Fatal(err)
			}
			for _, body := range []string{tc.body1, tc.body2} {
				rec := httptest.NewRecorder()
				app.ServeHTTP(rec, post(tc.path, body))
				if rec.Code != http.StatusOK {
					t.Fatalf("status=%d body=%s", rec.Code, rec.Body)
				}
			}
			if len(upstreamBodies) != 2 {
				t.Fatalf("upstream requests = %d", len(upstreamBodies))
			}
			assertRequestPrefix(t, upstreamBodies[0], upstreamBodies[1])
			if !strings.Contains(upstreamBodies[1], `"B:A:seed"`) {
				t.Fatalf("chained edit did not reach upstream: %s", upstreamBodies[1])
			}
		})
	}
}

func TestChainedConversationLimits(t *testing.T) {
	var calls atomic.Int32
	svc := policyServer(t, func(w http.ResponseWriter, r *http.Request) {
		var req Request
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			return
		}
		calls.Add(1)
		switch req.PolicyID {
		case "global/short", "global/again":
			if !req.Truncated || req.Messages[0].Parts[0].Text != "abc" {
				t.Errorf("expected truncated text, got %+v", req.Messages)
			}
		case "global/full":
			if req.Truncated || req.Messages[0].Parts[0].Text != "abcdef" {
				t.Errorf("expected full text, got %+v", req.Messages)
			}
		default:
			t.Errorf("unexpected call to %s", req.PolicyID)
		}
		io.WriteString(w, `{"decision":"allow"}`)
	})
	item := func(id string, limit int, action string) state.PolicyItem {
		return state.PolicyItem{ID: id, URL: svc.URL, Input: state.InputConversation, MaxRequestBytes: limit, OnOversize: action}
	}
	app := calloutApp(t, "http://unused.invalid", svc, state.PolicyChain{Request: []state.PolicyItem{
		item("full", 6, "truncate"), item("short", 3, "truncate"), item("again", 3, "truncate"), item("reject", 3, "reject"),
	}})
	rec := httptest.NewRecorder()
	app.ServeHTTP(rec, post(chatPath, `{"model":"m","messages":[{"role":"user","content":"abcdef"}]}`))
	if rec.Code != http.StatusRequestEntityTooLarge || calls.Load() != 3 {
		t.Fatalf("status=%d calls=%d body=%s", rec.Code, calls.Load(), rec.Body)
	}
}

type allowTransport struct{}

func (allowTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r.Body.Close()
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"decision":"allow"}`))}, nil
}

func BenchmarkConversationPolicies(b *testing.B) {
	env, err := protocol.Inspect([]byte(`{"model":"m","messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"call","content":"` + strings.Repeat("x", 4<<20) + `"}]}]}`))
	if err != nil {
		b.Fatal(err)
	}
	for _, n := range []int{1, 3} {
		b.Run(fmt.Sprintf("%d", n), func(b *testing.B) {
			rt := NewRuntime(NetworkOptions{})
			rt.http.Transport = allowTransport{}
			var chain state.PolicyChain
			for i := range n {
				chain.Request = append(chain.Request, state.PolicyItem{ID: fmt.Sprintf("policy%d", i), URL: "http://policy.invalid", Input: state.InputConversation, MaxRequestBytes: state.MaxMaxRequestBytes})
			}
			cfg := &state.ConfigSnapshot{Policies: map[string]state.PolicyChain{"global": chain}}
			ic := proxy.IngressContext{Request: post("/v1/messages", ""), Wire: protocol.AnthropicMessages}
			m := &Metrics{}
			b.ReportAllocs()
			for b.Loop() {
				rc := proxy.RequestContext{IngressContext: ic, Envelope: env, Model: env.Model}
				for _, hook := range newHooks(cfg, rt, &rc.IngressContext, m) {
					if err := hook.(proxy.RequestHook).OnRequest(&rc); err != nil {
						b.Fatal(err)
					}
				}
			}
		})
	}
}

func TestCalloutAdmission(t *testing.T) {
	for _, stage := range []string{"ingress", "request"} {
		for _, mode := range []string{"deny", "error_open", "error_close"} {
			t.Run(stage+"/"+mode, func(t *testing.T) {
				var upstream atomic.Int32
				svc := policyServer(t, func(w http.ResponseWriter, r *http.Request) {
					if mode == "deny" {
						io.WriteString(w, `{"decision":"deny","deny":{"http_status":403,"code":"iam_blocked","message":"no access"},"mutations":{"audit_tags":{"rule_id":"42"}}}`)
					} else {
						w.WriteHeader(502)
					}
				})
				kong := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					upstream.Add(1)
					w.Header().Set("Content-Type", "application/json")
					io.WriteString(w, `{"choices":[]}`)
				}))
				defer kong.Close()
				p := state.PolicyItem{ID: "iam", URL: svc.URL, AllowMutations: []string{"audit_tags"}}
				if mode == "error_open" {
					p.FailMode = "open"
				}
				var chain state.PolicyChain
				if stage == "ingress" {
					chain.Ingress = []state.PolicyItem{p}
				} else {
					chain.Request = []state.PolicyItem{p}
				}
				app := calloutApp(t, kong.URL, svc, chain)
				sink := make(recordSink, 1)
				app.Sink = sink
				rec := httptest.NewRecorder()
				app.ServeHTTP(rec, post(chatPath, `{"model":"m"}`))
				audit, _ := json.Marshal((<-sink)["ai"].(proxy.Record)["policy"])
				want := 503
				if mode == "error_open" {
					want = 200
				} else if mode == "deny" {
					want = 403
				}
				if rec.Code != want || (upstream.Load() == 1) != (want == 200) || !strings.Contains(string(audit), mode) {
					t.Fatal(rec.Code, upstream.Load(), string(audit))
				}
				if mode == "deny" && (!strings.Contains(rec.Body.String(), "iam_blocked") || !strings.Contains(string(audit), `"rule_id":"42"`)) {
					t.Fatal(rec.Body.String(), string(audit))
				}
			})
		}
	}
}

func TestPostgRESTInvalidPolicyColdStartAndLifecycle(t *testing.T) {
	const (
		pathA = "/workspace/a/endpoint/ep/v1/chat/completions"
		pathB = "/workspace/b/endpoint/ep/v1/chat/completions"
	)

	var calloutHits, upstreamHits atomic.Int32
	var seenGuardHeader atomic.Value
	svc := policyServer(t, func(w http.ResponseWriter, _ *http.Request) {
		calloutHits.Add(1)
		io.WriteString(w, `{"decision":"allow","mutations":{"set_headers":{"X-Guard":"active"}}}`)
	})
	kong := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamHits.Add(1)
		seenGuardHeader.Store(r.Header.Get("X-Guard"))
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"choices":[]}`)
	}))
	defer kong.Close()

	validPayload := fmt.Sprintf(`{"ingress":[{"id":"g","url":%q,"write_headers":["X-Guard"],"allow_mutations":["set_headers"]}]}`, svc.URL)
	const invalidPayload = `{"ingress":[{"id":"g","url":"not-a-valid-url"}]}`

	runGatewayWithPolls := func(t *testing.T, initialRows string) (*proxy.Server, recordSink, func(rows string)) {
		t.Helper()
		type pollPayload struct {
			raw   string
			count int
		}
		makePayload := func(raw string) pollPayload {
			var arr []json.RawMessage
			if err := json.Unmarshal([]byte(raw), &arr); err != nil {
				t.Fatal(err)
			}
			return pollPayload{raw: raw, count: len(arr)}
		}
		var stateVal atomic.Value
		stateVal.Store(makePayload(initialRows))

		applied := make(chan struct{}, 16)
		postgrest := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			cur := stateVal.Load().(pollPayload)
			if cur.count == 0 {
				w.Header().Set("Content-Range", "*/0")
			} else {
				w.Header().Set("Content-Range", fmt.Sprintf("0-%d/%d", cur.count-1, cur.count))
			}
			io.WriteString(w, cur.raw)
		}))
		t.Cleanup(postgrest.Close)

		tokenFile := t.TempDir() + "/reader.jwt"
		if err := os.WriteFile(tokenFile, []byte("test-jwt"), 0o600); err != nil {
			t.Fatal(err)
		}

		host, _, err := net.SplitHostPort(svc.Listener.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		var opts Options
		o, err := proxy.ParseOptions([]string{"--sse-keepalive-seconds=0", "--callout-allow-cidrs=" + host + "/32"}, &opts)
		if err != nil {
			t.Fatal(err)
		}
		store := &state.Store{}
		app := proxy.NewServer(o, store)
		plugin := New(opts)
		app.Plugins = append(app.Plugins, plugin.Factory())
		sink := make(recordSink, 8)
		app.Sink = sink

		src := source.PostgRESTConfigSource{
			URL:          postgrest.URL,
			TokenFile:    tokenFile,
			Base:         source.StaticConfigSource{Config: state.ConfigSnapshot{Kong: kong.URL}},
			PollInterval: 10 * time.Millisecond,
			OnReject:     plugin.RecordConfigRejected,
		}
		ctx, cancel := context.WithCancel(t.Context())
		t.Cleanup(cancel)
		go func() {
			_ = src.Run(ctx, func(_ context.Context, e event.Event) error {
				if applyErr := store.Apply(e); applyErr != nil {
					return applyErr
				}
				select {
				case applied <- struct{}{}:
				default:
				}
				return nil
			})
		}()

		waitApply := func() {
			select {
			case <-applied:
			case <-time.After(2 * time.Second):
				t.Fatal("timed out waiting for PostgREST config poll apply")
			}
		}
		waitApply()

		return app, sink, func(nextRows string) {
			stateVal.Store(makePayload(nextRows))
			waitApply()
		}
	}

	// Case 1: First poll returns an invalid global policy -> 503, upstream untouched.
	t.Run("cold_start_invalid_global", func(t *testing.T) {
		calloutHits.Store(0)
		upstreamHits.Store(0)
		app, sink, _ := runGatewayWithPolls(t, fmt.Sprintf(`[{"resource":"policy","key":"global","payload":%s}]`, invalidPayload))
		rec := httptest.NewRecorder()
		app.ServeHTTP(rec, post(pathA, `{"model":"m"}`))
		if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "policy_config_invalid") {
			t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
		}
		if calloutHits.Load() != 0 || upstreamHits.Load() != 0 {
			t.Fatalf("callout=%d upstream=%d", calloutHits.Load(), upstreamHits.Load())
		}
		if audit := (<-sink)["ai"].(proxy.Record)["policy"].(proxy.Record); audit["global#ingress"].(proxy.Record)["outcome"] != "error_close" {
			t.Fatalf("audit=%v", audit)
		}
	})

	// Cases 2, 3, 4: Invalid workspace:a isolated from workspace:b -> fixed -> broken while running retains last valid -> deleted restores direct passthrough.
	t.Run("workspace_isolation_recovery_and_hot_reload", func(t *testing.T) {
		calloutHits.Store(0)
		upstreamHits.Store(0)
		app, _, updatePoll := runGatewayWithPolls(t, fmt.Sprintf(`[{"resource":"policy","key":"workspace:a","payload":%s}]`, invalidPayload))

		recA := httptest.NewRecorder()
		app.ServeHTTP(recA, post(pathA, `{"model":"m"}`))
		recB := httptest.NewRecorder()
		app.ServeHTTP(recB, post(pathB, `{"model":"m"}`))
		if recA.Code != http.StatusServiceUnavailable || recB.Code != http.StatusOK || upstreamHits.Load() != 1 || calloutHits.Load() != 0 {
			t.Fatalf("a=%d b=%d upstream=%d callout=%d", recA.Code, recB.Code, upstreamHits.Load(), calloutHits.Load())
		}

		// Fix workspace:a -> requests work again and run the active policy.
		updatePoll(fmt.Sprintf(`[{"resource":"policy","key":"workspace:a","payload":%s}]`, validPayload))
		seenGuardHeader.Store("")
		recFixed := httptest.NewRecorder()
		app.ServeHTTP(recFixed, post(pathA, `{"model":"m"}`))
		if recFixed.Code != http.StatusOK || calloutHits.Load() != 1 || upstreamHits.Load() != 2 || seenGuardHeader.Load() != "active" {
			t.Fatalf("fixed: status=%d callout=%d upstream=%d guard=%v", recFixed.Code, calloutHits.Load(), upstreamHits.Load(), seenGuardHeader.Load())
		}

		// Break workspace:a while running -> last valid policy stays active.
		updatePoll(fmt.Sprintf(`[{"resource":"policy","key":"workspace:a","payload":%s}]`, invalidPayload))
		seenGuardHeader.Store("")
		recKept := httptest.NewRecorder()
		app.ServeHTTP(recKept, post(pathA, `{"model":"m"}`))
		if recKept.Code != http.StatusOK || calloutHits.Load() != 2 || upstreamHits.Load() != 3 || seenGuardHeader.Load() != "active" {
			t.Fatalf("kept: status=%d callout=%d upstream=%d guard=%v", recKept.Code, calloutHits.Load(), upstreamHits.Load(), seenGuardHeader.Load())
		}

		// Delete workspace:a -> requests pass directly to upstream without callout.
		updatePoll(`[]`)
		seenGuardHeader.Store("")
		recDeleted := httptest.NewRecorder()
		app.ServeHTTP(recDeleted, post(pathA, `{"model":"m"}`))
		if recDeleted.Code != http.StatusOK || calloutHits.Load() != 2 || upstreamHits.Load() != 4 || seenGuardHeader.Load() != "" {
			t.Fatalf("deleted: status=%d callout=%d upstream=%d guard=%v", recDeleted.Code, calloutHits.Load(), upstreamHits.Load(), seenGuardHeader.Load())
		}
	})
}

func TestDenyIgnoresInvalidMutationsAndFailOpen(t *testing.T) {
	var hits atomic.Int32
	svc := policyServer(t, func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		message, _ := json.Marshal(strings.Repeat("界", 200))
		fmt.Fprintf(w, `{"decision":"deny","deny":{"http_status":422,"code":"bad/code","message":%s},"mutations":{"model":"ignored","audit_tags":{"rule_id":"42","bad/key":"drop"}}}`, message)
	})
	kong := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		t.Fatal("denied request reached upstream")
	}))
	defer kong.Close()

	item := state.PolicyItem{ID: "guard", URL: svc.URL, FailMode: state.FailOpen, AllowMutations: []string{"audit_tags"}}
	app := calloutApp(t, kong.URL, svc, state.PolicyChain{Request: []state.PolicyItem{item}})
	for i := 0; i < 2; i++ {
		rec := httptest.NewRecorder()
		app.ServeHTTP(rec, post(chatPath, `{"model":"m"}`))
		if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), `"code":"policy_denied"`) {
			t.Fatalf("request %d: %d %s", i, rec.Code, rec.Body.String())
		}
	}
	if hits.Load() != 2 {
		t.Fatalf("confirmed deny did not reach healthy policy service twice: %d", hits.Load())
	}
}

func TestConversationRequestPolicySkipsNonConversationalRoutes(t *testing.T) {
	var policyHits atomic.Int32
	svc := policyServer(t, func(w http.ResponseWriter, _ *http.Request) {
		policyHits.Add(1)
		io.WriteString(w, `{"decision":"allow"}`)
	})
	kong := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"choices":[]}`)
	}))
	defer kong.Close()

	item := state.PolicyItem{ID: "conversation", URL: svc.URL, Input: state.InputConversation}
	app := calloutApp(t, kong.URL, svc, state.PolicyChain{Request: []state.PolicyItem{item}})
	for _, tc := range []struct {
		method, path, body string
	}{
		{http.MethodGet, "/workspace/ws/endpoint/ep/v1/models", ""},
		{http.MethodPost, "/workspace/ws/endpoint/ep/v1/embeddings", `{"model":"m","input":[1]}`},
		{http.MethodPost, "/workspace/ws/endpoint/ep/v1/completions", `{"model":"m","prompt":"hi"}`},
		{http.MethodPost, "/workspace/ws/endpoint/ep/v1/rerank", `{"model":"m","query":"q","documents":["x"]}`},
	} {
		var body io.Reader
		if tc.body != "" {
			body = strings.NewReader(tc.body)
		}
		r := httptest.NewRequest(tc.method, tc.path, body)
		if tc.method == http.MethodPost {
			r.Header.Set("Content-Type", "application/json")
		}
		rec := httptest.NewRecorder()
		app.ServeHTTP(rec, r)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s %s: %d %s", tc.method, tc.path, rec.Code, rec.Body.String())
		}
	}
	if policyHits.Load() != 0 {
		t.Fatalf("conversation policy ran on non-conversational traffic: %d", policyHits.Load())
	}
}

func TestOutputTimeoutDoesNotReplay(t *testing.T) {
	var upstream atomic.Int32
	svc := policyServer(t, func(w http.ResponseWriter, r *http.Request) { io.Copy(io.Discard, r.Body); <-r.Context().Done() })
	kong := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstream.Add(1)
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"hello"}}]}`)
	}))
	defer kong.Close()
	app := calloutApp(t, kong.URL, svc, state.PolicyChain{Response: []state.PolicyItem{{ID: "slow", URL: svc.URL, TimeoutMS: 40}}})
	rec := httptest.NewRecorder()
	app.ServeHTTP(rec, post(chatPath, `{"model":"m"}`))
	if rec.Code != 503 || upstream.Load() != 1 || !strings.Contains(rec.Body.String(), "policy_service_unavailable") {
		t.Fatal(rec.Code, upstream.Load(), rec.Body.String())
	}
}

func TestStreamWindowApprovalAndPostCommitDeny(t *testing.T) {
	first := make(chan struct{})
	var calls atomic.Int32
	svc := policyServer(t, func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Window struct {
				Text, Lookahead string
				Tail            string `json:"context_tail"`
				Final           bool   `json:"is_final"`
			}
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			return
		}
		switch calls.Add(1) {
		case 1:
			if req.Window.Text != "abc" || req.Window.Lookahead != "XY" || req.Window.Final {
				t.Error(req.Window)
			}
			io.WriteString(w, `{"decision":"allow","mutations":{"text":"ok"}}`)
			close(first)
		case 2:
			if req.Window.Text != "XYZ" || req.Window.Tail != "abc" || !req.Window.Final {
				t.Error(req.Window)
			}
			io.WriteString(w, `{"decision":"deny","deny":{"code":"content_blocked","message":"blocked"}}`)
		default:
			t.Error("extra window")
		}
	})
	var upstream atomic.Int32
	kong := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstream.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"abcXY\"}}]}\n\n")
		w.(http.Flusher).Flush()
		select {
		case <-first:
		case <-r.Context().Done():
			return
		case <-time.After(2 * time.Second):
			t.Error("window stalled with heartbeat disabled")
			return
		}
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"Z\"}}]}\n\ndata: [DONE]\n\n")
	}))
	defer kong.Close()
	p := state.PolicyItem{ID: "guard", URL: svc.URL, WindowBytes: 512, HoldbackBytes: 2, WindowMaxWaitMS: 20, AllowMutations: []string{"text"}}
	app := calloutApp(t, kong.URL, svc, state.PolicyChain{ResponseStream: []state.PolicyItem{p}})
	rec := httptest.NewRecorder()
	app.ServeHTTP(rec, post(chatPath, `{"model":"m","stream":true}`))
	b := rec.Body.String()
	if rec.Code != 200 || !strings.Contains(b, `"content":"ok"`) || strings.Contains(b, "abc") || strings.Contains(b, "XY") || !strings.Contains(b, "content_blocked") || strings.Contains(b, "[DONE]") || upstream.Load() != 1 || calls.Load() != 2 {
		t.Fatal(rec.Code, b, calls.Load(), upstream.Load())
	}
}

func TestStreamEmptyFinalWindowMutation(t *testing.T) {
	kong := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data: "+`{"choices":[{"delta":{"content":"abcd"}}]}`+"\n\ndata: [DONE]\n\n")
	}))
	defer kong.Close()

	for _, tc := range []struct {
		name, replacement string
		wantError         bool
	}{
		{"empty no-op", "", false},
		{"reject insertion", "injected", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			svc := policyServer(t, func(w http.ResponseWriter, r *http.Request) {
				var req struct {
					Window struct {
						Text  *string
						Final bool `json:"is_final"`
					}
				}
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					t.Error(err)
					return
				}
				final := calls.Add(1) == 2
				want, replacement := "abcd", "safe"
				if final {
					want, replacement = "", tc.replacement
				}
				if req.Window.Final != final || req.Window.Text == nil || *req.Window.Text != want {
					t.Errorf("expected final=%t text=%q, got %+v", final, want, req.Window)
				}
				fmt.Fprintf(w, `{"decision":"allow","mutations":{"text":%q}}`, replacement)
			})
			p := state.PolicyItem{ID: "edit", URL: svc.URL, WindowBytes: 4, AllowMutations: []string{"text"}}
			app := calloutApp(t, kong.URL, svc, state.PolicyChain{ResponseStream: []state.PolicyItem{p}})
			rec := httptest.NewRecorder()
			app.ServeHTTP(rec, post(chatPath, `{"model":"m","stream":true}`))
			body := rec.Body.String()
			if rec.Code != http.StatusOK || calls.Load() != 2 || strings.Count(body, `"content":"safe"`) != 1 || strings.Contains(body, "injected") {
				t.Fatal(rec.Code, calls.Load(), body)
			}
			if tc.wantError {
				if !strings.Contains(body, `"code":"policy_service_unavailable"`) || strings.Contains(body, "[DONE]") {
					t.Fatal(body)
				}
			} else if strings.Contains(body, `"error"`) || !strings.HasSuffix(body, "data: [DONE]\n\n") {
				t.Fatal(body)
			}
		})
	}
}

func TestStreamAuditTagsAccumulate(t *testing.T) {
	var calls atomic.Int32
	svc := policyServer(t, func(w http.ResponseWriter, _ *http.Request) {
		if calls.Add(1) == 1 {
			io.WriteString(w, `{"decision":"allow","mutations":{"audit_tags":{"pii_match":"true","pii_action":"mask"}}}`)
			return
		}
		io.WriteString(w, `{"decision":"allow","mutations":{"audit_tags":{"guardrail_checked":"true"}}}`)
	})
	kong := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data: "+`{"choices":[{"delta":{"content":"abcd"}}]}`+"\n\ndata: [DONE]\n\n")
	}))
	defer kong.Close()

	item := state.PolicyItem{ID: "guard", URL: svc.URL, WindowBytes: 4, AllowMutations: []string{"audit_tags"}}
	app := calloutApp(t, kong.URL, svc, state.PolicyChain{ResponseStream: []state.PolicyItem{item}})
	sink := make(recordSink, 1)
	app.Sink = sink
	rec := httptest.NewRecorder()
	app.ServeHTTP(rec, post(chatPath, `{"model":"m","stream":true}`))
	if rec.Code != http.StatusOK || calls.Load() != 2 {
		t.Fatal(rec.Code, calls.Load(), rec.Body.String())
	}
	audit := (<-sink)["ai"].(proxy.Record)["policy"].(proxy.Record)
	grouped := audit["audit_tags"].(map[string]map[string]string)
	got := grouped["global/guard#response_stream"]
	want := map[string]string{"pii_match": "true", "pii_action": "mask", "guardrail_checked": "true"}
	if !maps.Equal(got, want) {
		t.Fatalf("audit tags = %#v, want %#v", got, want)
	}
}

func TestPolicyStagesIsolateGatesAndAuditTags(t *testing.T) {
	runtime := NewRuntime(NetworkOptions{})
	item := state.PolicyItem{ID: "guard", URL: "http://policy.example/check"}
	requestClient, err := runtime.Client("global/guard#request", item)
	if err != nil {
		t.Fatal(err)
	}
	responseClient, err := runtime.Client("global/guard#response", item)
	if err != nil {
		t.Fatal(err)
	}
	if requestClient.gate == responseClient.gate {
		t.Fatal("request and response stages share a breaker")
	}
	for i := 0; i < 5; i++ {
		generation, err := requestClient.gate.enter(1)
		if err != nil {
			t.Fatal(err)
		}
		requestClient.gate.leave(generation, true, false)
	}
	generation, err := responseClient.gate.enter(1)
	if err != nil {
		t.Fatal(err)
	}
	responseClient.gate.leave(generation, false, false)

	ic := &proxy.IngressContext{}
	requestHook := &policyHook{id: "global/guard", stage: state.StageRequest}
	responseHook := &policyHook{id: "global/guard", stage: state.StageResponse}
	requestHook.audit(ic, "allow", "r1", map[string]string{"request": "ok"})
	responseHook.audit(ic, "allow", "r2", map[string]string{"response": "ok"})
	grouped := ic.AuditAI["policy"].(proxy.Record)["audit_tags"].(map[string]map[string]string)
	if !maps.Equal(grouped["global/guard#request"], map[string]string{"request": "ok"}) || !maps.Equal(grouped["global/guard#response"], map[string]string{"response": "ok"}) {
		t.Fatalf("stage audit tags=%v", grouped)
	}
}

// Both policies retain the last block until EOF. Its replacement must traverse
// the second hook before the encoder creates the single terminal frame.
func TestTwoStreamPoliciesFinishInOrder(t *testing.T) {
	svc := policyServer(t, func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     string `json:"policy_id"`
			Window struct {
				Text  string
				Final bool `json:"is_final"`
			}
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			return
		}
		if !req.Window.Final {
			t.Error("holdback escaped before end")
		}
		switch req.ID {
		case "global/first":
			if req.Window.Text != "一" {
				t.Error(req.Window.Text)
			}
			io.WriteString(w, `{"decision":"allow","mutations":{"text":"二"}}`)
		case "global/second":
			if req.Window.Text != "二" {
				t.Error(req.Window.Text)
			}
			io.WriteString(w, `{"decision":"allow","mutations":{"text":"三"}}`)
		default:
			t.Error(req.ID)
		}
	})
	kong := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"一\"}}]}\n\ndata: [DONE]\n\n")
	}))
	defer kong.Close()
	a := state.PolicyItem{ID: "first", URL: svc.URL, HoldbackBytes: 4, AllowMutations: []string{"text"}}
	b := a
	b.ID = "second"
	app := calloutApp(t, kong.URL, svc, state.PolicyChain{ResponseStream: []state.PolicyItem{a, b}})
	rec := httptest.NewRecorder()
	app.ServeHTTP(rec, post(chatPath, `{"model":"m","stream":true}`))
	body := rec.Body.String()
	if strings.ContainsAny(body, "一二") || strings.Count(body, "三") != 1 || strings.Count(body, "[DONE]") != 1 {
		t.Fatal(body)
	}
}

// One block is still held while the next block gets a decision. On local
// overflow, fail-open must release original events once, in their wire order.
func TestStreamReplacementOverBudget(t *testing.T) {
	var calls atomic.Int32
	svc := policyServer(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		io.WriteString(w, `{"decision":"allow","mutations":{"text":"too long for this stream"}}`)
	})
	for _, mode := range []string{"open", "close"} {
		item := state.PolicyItem{ID: "p", URL: svc.URL, WindowBytes: 4, MaxBufferBytes: 12, FailMode: mode, AllowMutations: []string{"text"}}
		app, plugin := calloutAppWithPlugin(t, "http://kong", svc, state.PolicyChain{ResponseStream: []state.PolicyItem{item}})
		// The same healthy service can exceed different requests' local budgets.
		// Six requests also exercise the five-failure circuit threshold.
		before := calls.Load()
		for i := 0; i < 6; i++ {
			rc := proxy.RequestContext{IngressContext: proxy.IngressContext{
				Request: post(chatPath, "{}"), Config: app.Store.Config(), RouteKey: "/workspace/ws/endpoint/ep", Wire: protocol.OpenAIChat,
			}}
			hooks := plugin.Hooks(&rc.IngressContext)
			h := hooks[0].(proxy.StreamHook)
			var output []string
			emit := func(e protocol.Event) error {
				output = append(output, fmt.Sprintf("%d:%s", e.Index, e.Delta.Text))
				return nil
			}
			push := func(index int, text string) error {
				return h.OnStreamEvent(&rc, &protocol.Event{Kind: "block", Index: index, Delta: protocol.Delta{Kind: "text", Text: text}}, emit)
			}
			if err := push(0, "a"); err != nil || len(output) != 0 {
				t.Fatal("first block escaped its window", err, output)
			}
			err := push(1, "bcde")
			if mode == "close" {
				var e *proxy.HTTPError
				if !errors.As(err, &e) || e.Status != 502 || e.Code != "policy_buffer_limit" || len(output) != 0 {
					t.Fatal(err, output)
				}
				continue
			}
			if err != nil {
				t.Fatal(err)
			}
			if err := h.OnStreamEnd(&rc, emit); err != nil || strings.Join(output, ",") != "0:a,1:bcde" {
				t.Fatal(err, output)
			}
		}
		if got := calls.Load() - before; got != 6 {
			t.Fatalf("%s: service received %d of 6 requests", mode, got)
		}
	}
}

func TestStreamPoliciesShareRetainedByteLimit(t *testing.T) {
	var calls atomic.Int32
	svc := policyServer(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		io.WriteString(w, `{"decision":"allow"}`)
	})
	a := state.PolicyItem{ID: "first", URL: svc.URL, WindowBytes: 4, MaxBufferBytes: 8}
	b := state.PolicyItem{ID: "second", URL: svc.URL, WindowBytes: 8, MaxBufferBytes: 8}
	app, plugin := calloutAppWithPlugin(t, "http://kong", svc, state.PolicyChain{ResponseStream: []state.PolicyItem{a, b}})
	rc := proxy.RequestContext{IngressContext: proxy.IngressContext{
		Request: post(chatPath, "{}"), Config: app.Store.Config(), RouteKey: "/workspace/ws/endpoint/ep", Wire: protocol.OpenAIChat,
	}}
	hooks := plugin.Hooks(&rc.IngressContext)
	h0, h1 := hooks[0].(proxy.StreamHook), hooks[1].(proxy.StreamHook)
	push := func(text string) error {
		return h0.OnStreamEvent(&rc, &protocol.Event{Kind: "block", Delta: protocol.Delta{Kind: "text", Text: text}}, func(ev protocol.Event) error {
			return h1.OnStreamEvent(&rc, &ev, func(protocol.Event) error {
				t.Error("second policy released a pending window")
				return nil
			})
		})
	}
	// The first policy holds four bytes of history. The second holds the
	// same four bytes as pending input. Each alone could accept another byte.
	if err := push("abcd"); err != nil {
		t.Fatal(err)
	}
	var failure *proxy.HTTPError
	if err := push("e"); !errors.As(err, &failure) || failure.Code != "policy_buffer_limit" || calls.Load() != 1 {
		t.Fatal(err, calls.Load())
	}
}

func TestStreamCalloutCoalescesPendingBlocksAndMetadata(t *testing.T) {
	budget := streamBudget{}
	h := &policyHook{item: state.PolicyItem{ID: "text", WindowBytes: 1024}, metrics: &Metrics{}}
	s := newStreamCallout(h, &budget, nil)
	rc := proxy.RequestContext{IngressContext: proxy.IngressContext{Request: post(chatPath, "{}")}}
	var emitted []protocol.Event
	emit := func(ev protocol.Event) error {
		emitted = append(emitted, ev)
		return nil
	}
	if err := s.OnStreamEvent(&rc, &protocol.Event{Kind: "meta", ID: "up", Model: "m"}, emit); err != nil {
		t.Fatal(err)
	}
	for _, text := range []string{"a", "b"} {
		if err := s.OnStreamEvent(&rc, &protocol.Event{Kind: eventBlock, Index: 0, Delta: protocol.Delta{Kind: blockText, Text: text}}, emit); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.OnStreamEvent(&rc, &protocol.Event{Kind: "meta", ID: "up", Model: "m"}, emit); err != nil {
		t.Fatal(err)
	}
	if len(emitted) != 1 || len(s.queue) != 1 || s.queue[0].pending != "ab" {
		t.Fatalf("metadata or block was not coalesced: emitted=%v queue=%+v", emitted, s.queue)
	}
}

func TestStreamCalloutCoalescesToolArguments(t *testing.T) {
	budget := streamBudget{}
	h := &policyHook{item: state.PolicyItem{ID: "tool", WindowBytes: 1024, InspectBlocks: []string{blockToolUse}}, metrics: &Metrics{}}
	s := newStreamCallout(h, &budget, nil)
	rc := proxy.RequestContext{IngressContext: proxy.IngressContext{Request: post(chatPath, "{}")}}
	push := func(args string, id, name string) error {
		return s.OnStreamEvent(&rc, &protocol.Event{Kind: eventBlock, Index: 0, Delta: protocol.Delta{Kind: blockToolUse, ID: id, Name: name, Arguments: args}}, func(protocol.Event) error { return nil })
	}
	if err := push("{", "call-1", "search"); err != nil {
		t.Fatal(err)
	}
	if err := push(`"query":"x"}`, "", ""); err != nil {
		t.Fatal(err)
	}
	if len(s.queue) != 1 || strings.Join(s.queue[0].argumentParts, "") != `{"query":"x"}` || s.queue[0].event.Delta.Arguments != "" {
		t.Fatalf("tool arguments were not coalesced: %+v", s.queue)
	}
}

func TestInvalidToolArgumentsFollowFailMode(t *testing.T) {
	for _, tc := range []struct {
		mode    string
		wantErr bool
	}{
		{mode: state.FailOpen, wantErr: false},
		{mode: "close", wantErr: true},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			budget := streamBudget{limit: 4096}
			h := &policyHook{item: state.PolicyItem{ID: "tool", FailMode: tc.mode, InspectBlocks: []string{blockToolUse}}, metrics: &Metrics{}}
			s := newStreamCallout(h, &budget, nil)
			rc := proxy.RequestContext{IngressContext: proxy.IngressContext{Request: post(chatPath, "{}")}}
			var emitted []protocol.Event
			emit := func(ev protocol.Event) error {
				emitted = append(emitted, ev)
				return nil
			}
			if err := s.OnStreamEvent(&rc, &protocol.Event{Kind: eventBlock, Index: 0, Delta: protocol.Delta{Kind: blockToolUse, Arguments: "{"}}, emit); err != nil {
				t.Fatal(err)
			}
			err := s.OnStreamEvent(&rc, &protocol.Event{Kind: eventBlockEnd, Index: 0}, emit)
			if tc.wantErr {
				var httpErr *proxy.HTTPError
				if !errors.As(err, &httpErr) || httpErr.Status != http.StatusServiceUnavailable || httpErr.Code != "policy_service_unavailable" || len(emitted) != 0 {
					t.Fatalf("close mode: err=%v emitted=%v", err, emitted)
				}
				return
			}
			if err != nil || len(emitted) != 2 || emitted[0].Delta.Arguments != "{" || emitted[1].Kind != eventBlockEnd || s.metrics.Errors.Load() != 1 {
				t.Fatalf("open mode: err=%v emitted=%v errors=%d", err, emitted, s.metrics.Errors.Load())
			}
		})
	}
}

func TestStreamCalloutDrainChunksApprovedUTF8Output(t *testing.T) {
	budget := streamBudget{limit: 4096}
	s := &streamCallout{policyHook: &policyHook{item: state.PolicyItem{}}, budget: &budget, queue: []*streamEntry{{
		event:   protocol.Event{Kind: eventBlock, Index: 0, Delta: protocol.Delta{Kind: blockText}},
		pending: "holdback", output: []byte(strings.Repeat("界", 300)),
	}}}
	s.charge(s.queue[0].bytes())
	var chunks []string
	err := s.drain(func(ev protocol.Event) error {
		chunks = append(chunks, ev.Delta.Text)
		return nil
	})
	output, pending := "<missing>", "<missing>"
	if len(s.queue) == 1 {
		output, pending = string(s.queue[0].output), s.queue[0].pending
	}
	if err != nil || len(chunks) != 2 || strings.Join(chunks, "") != strings.Repeat("界", 300) || len(s.queue) != 1 || len(s.queue[0].output) != 0 || s.queue[0].pending != "holdback" || s.retained != len("holdback") || budget.used != len("holdback") {
		t.Fatalf("drain chunks=%d bytes=%d queue=%d output=%q pending=%q retained=%d budget=%d err=%v", len(chunks), len(strings.Join(chunks, "")), len(s.queue), output, pending, s.retained, budget.used, err)
	}
	for _, chunk := range chunks {
		if len(chunk) > drainChunkBytes || !utf8.ValidString(chunk) {
			t.Fatalf("invalid drain chunk %q", chunk)
		}
	}

	invalid := &streamCallout{policyHook: &policyHook{item: state.PolicyItem{}}, budget: &streamBudget{limit: 4096}, queue: []*streamEntry{{
		event: protocol.Event{Kind: eventBlock, Index: 0, Delta: protocol.Delta{Kind: blockText}},
		ready: true, output: []byte(strings.Repeat("\x80", drainChunkBytes+1)),
	}}}
	invalid.charge(invalid.queue[0].bytes())
	var invalidChunks []string
	if err := invalid.drain(func(ev protocol.Event) error {
		invalidChunks = append(invalidChunks, ev.Delta.Text)
		return nil
	}); err != nil || len(invalidChunks) != 2 || len(invalidChunks[0]) != drainChunkBytes || len(invalidChunks[1]) != 1 || invalid.retained != 0 {
		firstLen, secondLen := -1, -1
		if len(invalidChunks) > 0 {
			firstLen = len(invalidChunks[0])
		}
		if len(invalidChunks) > 1 {
			secondLen = len(invalidChunks[1])
		}
		t.Fatalf("invalid drain chunks=%v lengths=%d,%d retained=%d err=%v", invalidChunks, firstLen, secondLen, invalid.retained, err)
	}
}

func TestMetricsExposeCalloutConfigRejections(t *testing.T) {
	svc := policyServer(t, func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, `{"decision":"allow"}`) })
	app, plugin := calloutAppWithPlugin(t, "http://kong", svc, state.PolicyChain{})
	plugin.RecordConfigRejected()
	plugin.RecordConfigRejected()
	plugin.RecordConfigRejected()
	rec := httptest.NewRecorder()
	app.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "# TYPE neutree_callout_config_rejected_total counter") || !strings.Contains(rec.Body.String(), "neutree_callout_config_rejected_total 3") {
		t.Fatal(rec.Code, rec.Body.String())
	}
}

func TestCalloutInspectsConvertedClientTools(t *testing.T) {
	const (
		prefix    = "/workspace/ws/external-endpoint/ep"
		codex     = `{"model":"m","stream":%t,"text":{"verbosity":"low"},"instructions":"base","tools":[{"type":"custom","name":"apply_patch"},{"type":"web_search"}],"input":[{"role":"user","content":"u"},{"type":"custom_tool_call","call_id":"c0","name":"apply_patch","input":"old"},{"type":"custom_tool_call_output","call_id":"c0","output":"secret"}]}`
		claude    = `{"model":"m","max_tokens":8,"stream":%t,"context_management":{"edits":[]},"tools":[{"name":"apply_patch","input_schema":{"type":"object"}},{"type":"web_search_20250305","name":"web_search"}],"messages":[{"role":"user","content":"u"},{"role":"assistant","content":[{"type":"tool_use","id":"c0","name":"apply_patch","input":{}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"c0","content":"secret"}]}]}`
		arguments = `{"input":"new\n"}`
	)
	for _, tc := range []struct {
		name, path, body, want string
		stream                 bool
	}{
		{"responses", "/v1/responses", codex, `"input":"new\n"`, false},
		{"responses stream", "/v1/responses", codex, "event: response.custom_tool_call_input.delta", true},
		{"messages", "/anthropic/v1/messages", claude, `"input":{"input":"new\n"}`, false},
		{"messages stream", "/anthropic/v1/messages", claude, `"partial_json":"{\"input\"`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var inspected atomic.Int32
			policy := policyServer(t, func(w http.ResponseWriter, r *http.Request) {
				raw, _ := io.ReadAll(r.Body)
				if bytes.Contains(raw, []byte(`"stage":"request"`)) {
					var req struct {
						Messages []struct {
							Parts []struct {
								ID   int
								Text string
							}
						}
					}
					if err := json.Unmarshal(raw, &req); err != nil {
						t.Error(err)
					}
					last := req.Messages[len(req.Messages)-1].Parts[0]
					if last.Text != "secret" {
						t.Errorf("tool output was not inspected: %s", raw)
					}
					fmt.Fprintf(w, `{"decision":"allow","mutations":{"messages":[{"id":%d,"text":"masked"}]}}`, last.ID)
					return
				}
				if bytes.Contains(raw, []byte(`apply_patch`)) && bytes.Contains(raw, []byte(`new\\n`)) {
					inspected.Add(1)
				}
				io.WriteString(w, `{"decision":"allow"}`)
			})
			var upstreamBody string
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				raw, _ := io.ReadAll(r.Body)
				upstreamBody = string(raw)
				if tc.stream {
					w.Header().Set("Content-Type", "text/event-stream")
					fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"c1\",\"type\":\"function\",\"function\":{\"name\":\"apply_patch\",\"arguments\":%q}}]}}]}\n\n", arguments)
					fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"tool_calls\"}]}\n\ndata: [DONE]\n\n")
					return
				}
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprintf(w, `{"choices":[{"message":{"role":"assistant","tool_calls":[{"id":"c1","type":"function","function":{"name":"apply_patch","arguments":%q}}]},"finish_reason":"tool_calls"}]}`, arguments)
			}))
			defer upstream.Close()
			item := state.PolicyItem{ID: "p", URL: policy.URL, Input: state.InputConversation, AllowMutations: []string{"messages"}}
			guard := state.PolicyItem{ID: "g", URL: policy.URL, InspectBlocks: []string{blockToolUse}, WindowBytes: 1024}
			app := calloutApp(t, upstream.URL, policy, state.PolicyChain{Request: []state.PolicyItem{item}, Response: []state.PolicyItem{guard}, ResponseStream: []state.PolicyItem{guard}})
			if err := app.Store.Apply(state.RouteUpsertEvent(prefix, state.Route{SupportedProtocols: []string{string(protocol.OpenAIChat)}})); err != nil {
				t.Fatal(err)
			}
			rec := httptest.NewRecorder()
			app.ServeHTTP(rec, post(prefix+tc.path, fmt.Sprintf(tc.body, tc.stream)))
			if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), tc.want) || inspected.Load() != 1 {
				t.Fatalf("status=%d inspected=%d body=%s", rec.Code, inspected.Load(), rec.Body)
			}
			if !strings.Contains(upstreamBody, "masked") || strings.Contains(upstreamBody, "secret") || strings.Contains(upstreamBody, "web_search") {
				t.Fatal(upstreamBody)
			}
		})
	}
}

func TestResponsePolicyNeverSkipsUnknownContent(t *testing.T) {
	const prefix = "/workspace/ws/external-endpoint/ep"
	type wireCase struct{ path, body, text string }
	wires := map[protocol.ID]wireCase{
		protocol.OpenAIResponses: {
			"/v1/responses", `{"model":"m","stream":%t,"input":"u"}`,
			`{"type":"message","role":"assistant","content":[{"type":"output_text","text":"hello"}]}`,
		},
		protocol.AnthropicMessages: {
			"/anthropic/v1/messages", `{"model":"m","max_tokens":8,"stream":%t,"messages":[{"role":"user","content":"u"}]}`,
			`{"type":"text","text":"hello"}`,
		},
	}
	reply := func(wire protocol.ID, stream bool, item string) string {
		text := wires[wire].text
		if wire == protocol.OpenAIResponses {
			if !stream {
				return fmt.Sprintf(`{"id":"u","status":"completed","output":[%s,%s]}`, item, text)
			}
			return strings.Join([]string{"",
				`{"type":"response.created","response":{"id":"u"}}`,
				`{"type":"response.output_item.added","output_index":0,"item":` + item + `}`,
				`{"type":"response.output_item.done","output_index":0,"item":` + item + `}`,
				`{"type":"response.output_item.added","output_index":1,"item":{"type":"message","role":"assistant","content":[]}}`,
				`{"type":"response.output_text.delta","output_index":1,"delta":"hello"}`,
				`{"type":"response.output_item.done","output_index":1,"item":` + text + `}`,
				`{"type":"response.completed","response":{"id":"u"}}`, ""}, "\n\ndata: ")
		}
		if !stream {
			return fmt.Sprintf(`{"id":"u","type":"message","role":"assistant","stop_reason":"end_turn","content":[%s,%s]}`, item, text)
		}
		return strings.Join([]string{"",
			`{"type":"message_start","message":{"id":"u"}}`,
			`{"type":"content_block_start","index":0,"content_block":` + item + `}`,
			`{"type":"content_block_stop","index":0}`,
			`{"type":"content_block_start","index":1,"content_block":{"type":"text","text":""}}`,
			`{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"hello"}}`,
			`{"type":"content_block_stop","index":1}`,
			`{"type":"message_delta","delta":{"stop_reason":"end_turn"}}`,
			`{"type":"message_stop"}`, ""}, "\n\ndata: ")
	}

	for _, tc := range []struct {
		wire protocol.ID
		item string
	}{
		{protocol.OpenAIResponses, `{"type":"mcp_call","name":"q","arguments":"{}","output":"SECRET"}`},
		{protocol.OpenAIResponses, `{"type":"custom_tool_call_output","call_id":"c","output":"SECRET"}`},
		{protocol.OpenAIResponses, `{"type":"function_call_output","call_id":"c","output":"SECRET"}`},
		{protocol.OpenAIResponses, `{"type":"tool_search_call","execution":"server","arguments":{"q":"SECRET"}}`},
		{protocol.OpenAIResponses, `{"type":"tool_search_output","call_id":"c","tools":[{"type":"function","name":"SECRET"}]}`},
		{protocol.AnthropicMessages, `{"type":"web_search_tool_result","tool_use_id":"s","content":"SECRET"}`},
		{protocol.AnthropicMessages, `{"type":"server_tool_use","id":"s","name":"SECRET","input":{}}`},
		{protocol.AnthropicMessages, `{"type":"tool_result","tool_use_id":"s","content":"SECRET"}`},
	} {
		for _, stream := range []bool{false, true} {
			for _, mode := range []string{"allow", "mutate", "convert", "no policy"} {
				var head struct{ Type string }
				_ = json.Unmarshal([]byte(tc.item), &head)
				t.Run(fmt.Sprintf("%s/stream=%t/%s", head.Type, stream, mode), func(t *testing.T) {
					policy := policyServer(t, func(w http.ResponseWriter, _ *http.Request) {
						switch {
						case mode != "mutate":
							io.WriteString(w, `{"decision":"allow"}`)
						case stream:
							io.WriteString(w, `{"decision":"allow","mutations":{"text":"masked"}}`)
						default:
							io.WriteString(w, `{"decision":"allow","mutations":{"text":[{"id":0,"text":"masked"}]}}`)
						}
					})
					upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
						w.Header().Set("Content-Type", "application/json")
						if stream {
							w.Header().Set("Content-Type", "text/event-stream")
						}
						io.WriteString(w, strings.TrimSuffix(strings.TrimPrefix(reply(tc.wire, stream, tc.item), "\n\n"), "data: "))
					}))
					defer upstream.Close()
					item := state.PolicyItem{ID: "g", URL: policy.URL, AllowMutations: []string{"text"}}
					chain := state.PolicyChain{Response: []state.PolicyItem{item}, ResponseStream: []state.PolicyItem{item}}
					if mode == "no policy" {
						chain = state.PolicyChain{}
					}
					app := calloutApp(t, upstream.URL, policy, chain)
					if err := app.Store.Apply(state.RouteUpsertEvent(prefix, state.Route{SupportedProtocols: []string{string(tc.wire)}})); err != nil {
						t.Fatal(err)
					}
					client := wires[tc.wire]
					if mode == "convert" {
						client = wireCase{path: "/v1/chat/completions", body: `{"model":"m","stream":%t,"messages":[{"role":"user","content":"u"}]}`}
					}
					rec := httptest.NewRecorder()
					app.ServeHTTP(rec, post(prefix+client.path, fmt.Sprintf(client.body, stream)))

					body := rec.Body.String()
					secret, hello := strings.Contains(body, "SECRET"), strings.Contains(body, "hello")
					failed := rec.Code == http.StatusBadGateway || stream && strings.Contains(body, `"type":"error"`)
					switch mode {
					case "no policy":
						if !secret || !hello || failed {
							t.Fatal(rec.Code, body)
						}
					case "convert": // The dropped item reaches neither the policy nor the client.
						if secret || !hello || failed {
							t.Fatal(rec.Code, body)
						}
					default:
						if secret || hello || !failed {
							t.Fatal(rec.Code, body)
						}
					}
				})
			}
		}
	}
}

func TestRequestPolicyNeverSkipsNativeContent(t *testing.T) {
	const prefix = "/workspace/ws/external-endpoint/ep"
	for _, tc := range []struct {
		name, path, body, text string
		wire                   protocol.ID
	}{
		{"previous response", "/v1/chat/completions", `{"model":"m","previous_response_id":"r","messages":[]}`, "", protocol.OpenAIChat},
		{"conversation", "/v1/chat/completions", `{"model":"m","conversation":"c","messages":[]}`, "", protocol.OpenAIChat},
		{"file id", "/v1/chat/completions", `{"model":"m","messages":[{"role":"user","content":[{"type":"file","file":{"file_id":"f"}}]}]}`, "", protocol.OpenAIChat},
		{"search result", "/anthropic/v1/messages", `{"model":"m","max_tokens":8,"messages":[{"role":"user","content":[{"type":"search_result","source":"https://s.example","title":"T1","content":[{"type":"text","text":"found"}]}]}]}`,
			"T1|https://s.example|found", protocol.AnthropicMessages},
		{"nested search result", "/anthropic/v1/messages", `{"model":"m","max_tokens":8,"messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"c","content":[{"type":"search_result","source":"s","title":"T1","content":[{"type":"text","text":"found"}]}]}]}]}`,
			"T1|s|found", protocol.AnthropicMessages},
	} {
		for _, inspect := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/inspect=%t", tc.name, inspect), func(t *testing.T) {
				var seen []string
				policy := policyServer(t, func(w http.ResponseWriter, r *http.Request) {
					var req Request
					if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
						t.Error(err)
					}
					for _, m := range req.Messages {
						for _, p := range m.Parts {
							seen = append(seen, p.Text)
						}
					}
					if len(seen) > 0 {
						io.WriteString(w, `{"decision":"allow","mutations":{"messages":[{"id":2,"text":"masked"}]}}`)
						return
					}
					io.WriteString(w, `{"decision":"allow"}`)
				})
				var got string
				upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					raw, _ := io.ReadAll(r.Body)
					got = string(raw)
					io.WriteString(w, `{}`)
				}))
				defer upstream.Close()
				var chain state.PolicyChain
				if inspect {
					chain.Request = []state.PolicyItem{{ID: "p", URL: policy.URL, Input: state.InputConversation, AllowMutations: []string{"messages"}}}
				}
				app := calloutApp(t, upstream.URL, policy, chain)
				if err := app.Store.Apply(state.RouteUpsertEvent(prefix, state.Route{SupportedProtocols: []string{string(tc.wire)}})); err != nil {
					t.Fatal(err)
				}
				rec := httptest.NewRecorder()
				app.ServeHTTP(rec, post(prefix+tc.path, tc.body))
				switch {
				case !inspect:
					if rec.Code != http.StatusOK || got != tc.body {
						t.Fatal(rec.Code, got)
					}
				case tc.text == "":
					if rec.Code != http.StatusBadRequest || got != "" {
						t.Fatal(rec.Code, got)
					}
				default:
					if rec.Code != http.StatusOK || strings.Join(seen, "|") != tc.text || !strings.Contains(got, "masked") || strings.Contains(got, "found") {
						t.Fatal(rec.Code, seen, got)
					}
				}
			})
		}
	}
}
