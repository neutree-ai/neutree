package callout

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/neutree-ai/neutree/internal/icp/plugins/access"
	"github.com/neutree-ai/neutree/internal/icp/protocol"
	"github.com/neutree-ai/neutree/internal/icp/proxy"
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
		"--mode=" + proxy.Front,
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
	s := proxy.NewServer(o, cfg, state.NewRuntime(1))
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

type attemptPlan func(*proxy.Attempt) error

func (p attemptPlan) OnAttemptStart(a *proxy.Attempt) error                { return p(a) }
func (attemptPlan) OnAttemptResponse(*proxy.Attempt, *http.Response) error { return nil }
func (attemptPlan) OnAttemptDone(*proxy.Attempt)                           {}

func TestDirectAccessAroundCallouts(t *testing.T) {
	var ingress, metadata, rewrite, upstream atomic.Int32
	policy := policyServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ingress":
			ingress.Add(1)
		case "/metadata":
			metadata.Add(1)
		case "/rewrite":
			rewrite.Add(1)
			io.WriteString(w, `{"decision":"allow","mutations":{"model":"B"}}`)
			return
		default:
			t.Errorf("unexpected policy %s", r.URL.Path)
		}
		io.WriteString(w, `{"decision":"allow"}`)
	})
	provider := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { upstream.Add(1) }))
	defer provider.Close()

	app, plugin := calloutAppWithPlugin(t, provider.URL, policy, state.PolicyChain{
		Ingress: []state.PolicyItem{{ID: "ingress", URL: policy.URL + "/ingress"}},
		Request: []state.PolicyItem{
			{ID: "metadata", URL: policy.URL + "/metadata", Input: "metadata"},
			{ID: "rewrite", URL: policy.URL + "/rewrite", Input: state.InputConversation, AllowMutations: []string{"model"}},
		},
	})
	app.Options.BackendMode = "direct"
	app.Plugins = []proxy.Plugin{access.Factory(), plugin.Factory(), access.FinalModel()}
	const endpoint = "/workspace/ws/endpoint/ep"
	const external = "/workspace/ws/external-endpoint/ee"
	require.NoError(t, app.Store.Apply(state.RouteUpsertEvent(endpoint, state.Route{EndpointType: "internal", TargetURL: provider.URL})))
	require.NoError(t, app.Store.Apply(state.RouteUpsertEvent(external, state.Route{
		EndpointType: "external", ModelRoutes: []state.ModelRoute{{Model: "A"}, {Model: "B"}},
	})))
	for _, id := range []string{"active", "disabled"} {
		require.NoError(t, app.Store.Apply(state.APIKeyUpsertEvent(id, state.APIKey{
			ID: id, Workspace: "ws", CanInvoke: true, Disabled: id == "disabled",
			SecretHash: state.HashSecret(id), AllowedModels: []state.AllowedModel{{Model: "A"}},
		})))
	}
	invoke := func(r *http.Request, key string, status int) string {
		t.Helper()
		r.Header.Set("X-Api-Key", key)
		w := httptest.NewRecorder()
		app.ServeHTTP(w, r)
		require.Equal(t, status, w.Code, w.Body.String())
		return w.Body.String()
	}
	const body = `{"model":"A","messages":[{"role":"user","content":"hello"}]}`
	invoke(post(chatPath, body), "", 401)
	invoke(post(chatPath, body), "disabled", 403)
	invoke(post("/workspace/ws/endpoint/gone/v1/chat/completions", body), "active", 404)
	require.Zero(t, ingress.Load())

	invoke(post(chatPath, `{"model":"B"}`), "active", 403)
	require.Zero(t, metadata.Load())
	require.Zero(t, rewrite.Load())
	require.Contains(t, invoke(post(chatPath, body), "active", 403), "model_not_permitted")
	require.EqualValues(t, 1, rewrite.Load())
	require.Zero(t, upstream.Load())

	list := invoke(httptest.NewRequest("GET", external+"/v1/models", nil), "active", 200)
	require.Contains(t, list, `"id":"A"`)
	require.NotContains(t, list, `"id":"B"`)
	require.EqualValues(t, 3, ingress.Load())
	require.EqualValues(t, 2, metadata.Load())
	require.EqualValues(t, 1, rewrite.Load())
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
		if req.Principal != nil || req.Headers.Get("Authorization") != "" || r.Header.Get("Authorization") != "" || req.Headers.Get("X-Team") != "platform" {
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
		if env.Model != "B" || r.Header.Get(proxyInternal+"Model") != "B" || r.Header.Get(proxyInternal+"Prefix-Hash") != strconv.FormatUint(env.PrefixHash, 16) || !strings.Contains(string(b), "after") || env.Fields["vendor_field"] == nil || r.Header.Get("X-Dept") != "risk" {
			t.Error("inconsistent rewritten request", string(b), r.Header.Get(proxyInternal+"Model"))
		}
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"model":"B","choices":[{"message":{"role":"assistant","content":"original"},"finish_reason":"stop"}]}`)
	}))
	defer kong.Close()
	p := state.PolicyItem{ID: "iam", URL: policy.URL, ForwardHeaders: []string{"X-Team", "Authorization"}, AllowMutations: []string{"set_headers"}, WriteHeaders: []string{"X-Dept"}}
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
	rec := httptest.NewRecorder()
	app.ServeHTTP(rec, r)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "edited") || strings.Contains(rec.Body.String(), "original") {
		t.Fatal(rec.Code, rec.Body.String())
	}
}

func TestCalloutRewriteIsStableAcrossReplayAttempts(t *testing.T) {
	var decisions atomic.Int32
	policy := policyServer(t, func(w http.ResponseWriter, _ *http.Request) {
		decisions.Add(1)
		io.WriteString(w, `{"decision":"allow","mutations":{"model":"B","messages":[{"id":0,"text":"rewritten"}]}}`)
	})

	type request struct {
		body, hash, model string
		length            int64
	}
	received := make(chan request, 2)
	backend := func(status int) *httptest.Server {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, err := io.ReadAll(r.Body)
			if err != nil {
				t.Error(err)
			}
			received <- request{string(body), r.Header.Get(proxyInternal + "Prefix-Hash"), r.Header.Get(proxyInternal + "Model"), r.ContentLength}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			io.WriteString(w, `{"model":"B","choices":[]}`)
		}))
		t.Cleanup(server.Close)
		return server
	}
	primary, backup := backend(http.StatusServiceUnavailable), backend(http.StatusOK)
	item := state.PolicyItem{ID: "rewrite", URL: policy.URL, Input: "conversation", AllowMutations: []string{"model", "messages"}}
	app := calloutApp(t, primary.URL, policy, state.PolicyChain{Request: []state.PolicyItem{item}})
	app.Plugins = append(app.Plugins, func(*proxy.RequestContext) any {
		return attemptPlan(func(a *proxy.Attempt) error {
			a.CanRetry = a.Number == 1
			if a.Number == 2 {
				a.Target.URL = backup.URL
			}
			return nil
		})
	})
	rec := httptest.NewRecorder()
	app.ServeHTTP(rec, post(chatPath, `{"model":"A","messages":[{"role":"user","content":"original"}]}`))
	if rec.Code != http.StatusOK || decisions.Load() != 1 || len(received) != 2 {
		t.Fatalf("status=%d policy calls=%d attempts=%d", rec.Code, decisions.Load(), len(received))
	}
	first, second := <-received, <-received
	env, err := protocol.Inspect([]byte(first.body))
	if err != nil || first != second || first.length != int64(len(first.body)) || first.model != "B" || env.Model != "B" ||
		!env.HasPrefix || first.hash != strconv.FormatUint(env.PrefixHash, 16) || !strings.Contains(first.body, `"content":"rewritten"`) {
		t.Fatalf("inconsistent replay: first=%+v second=%+v err=%v", first, second, err)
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
	app.Plugins = append(app.Plugins, func(*proxy.RequestContext) any {
		return attemptPlan(func(a *proxy.Attempt) error { a.CanRetry = a.Number == 1; return nil })
	})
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
	app.Plugins = append(app.Plugins, func(*proxy.RequestContext) any {
		return attemptPlan(func(a *proxy.Attempt) error { a.CanRetry = a.Number == 1; return nil })
	})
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
			rc := proxy.RequestContext{Request: post(chatPath, "{}"), Config: app.Store.Config(), RouteKey: "/workspace/ws/endpoint/ep", Wire: protocol.OpenAIChat}
			hooks := plugin.Hooks(&rc)
			h := hooks[0].(proxy.StreamHook)
			var output []string
			emit := func(e protocol.Event) error {
				output = append(output, fmt.Sprintf("%d:%s", e.Index, e.Block.Text))
				return nil
			}
			push := func(index int, text string) error {
				return h.OnStreamEvent(&protocol.Event{Kind: "block", Index: index, Block: protocol.Block{Kind: "text", Text: text}}, emit)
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
			if err := h.OnStreamEnd(emit); err != nil || strings.Join(output, ",") != "0:a,1:bcde" {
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
	b := state.PolicyItem{ID: "second", URL: svc.URL, MaxBufferBytes: 8}
	app, plugin := calloutAppWithPlugin(t, "http://kong", svc, state.PolicyChain{ResponseStream: []state.PolicyItem{a, b}})
	rc := proxy.RequestContext{Request: post(chatPath, "{}"), Config: app.Store.Config(), RouteKey: "/workspace/ws/endpoint/ep", Wire: protocol.OpenAIChat}
	hooks := plugin.Hooks(&rc)
	h0, h1 := hooks[0].(proxy.StreamHook), hooks[1].(proxy.StreamHook)
	push := func(text string) error {
		return h0.OnStreamEvent(&protocol.Event{Kind: "block", Block: protocol.Block{Kind: "text", Text: text}}, func(ev protocol.Event) error {
			return h1.OnStreamEvent(&ev, func(protocol.Event) error {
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
