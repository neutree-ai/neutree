package main

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"

	"github.com/neutree-ai/neutree/internal/icp/event"
	"github.com/neutree-ai/neutree/internal/icp/plugins/callout"
	"github.com/neutree-ai/neutree/internal/icp/proxy"
	"github.com/neutree-ai/neutree/internal/icp/source"
	"github.com/neutree-ai/neutree/internal/icp/state"
)

const chatPath = "/workspace/ws/endpoint/ep/v1/chat/completions"

func post(path, body string) *http.Request {
	r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	return r
}

func directFront(t *testing.T, cidrs string) *proxy.Server {
	t.Helper()
	var opts callout.Options
	o, err := proxy.ParseOptions([]string{"--backend-mode=direct", "--callout-allow-cidrs=" + cidrs}, &opts)
	require.NoError(t, err)
	store := &state.Store{}
	require.NoError(t, store.Apply(state.ConfigReplaceEvent(state.ConfigSnapshot{})))
	app := proxy.NewServer(o, store, state.NewRuntime(1))
	configureFront(app, opts, nil)
	return app
}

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
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstream.Add(1)
		io.WriteString(w, `{"choices":[]}`)
	}))
	defer provider.Close()

	host, _, err := net.SplitHostPort(policy.Listener.Addr().String())
	require.NoError(t, err)
	app := directFront(t, host+"/32")
	require.NoError(t, app.Store.Apply(state.PolicyUpsertEvent("global", state.PolicyChain{
		Ingress: []state.PolicyItem{{ID: "ingress", URL: policy.URL + "/ingress"}},
		Request: []state.PolicyItem{
			{ID: "metadata", URL: policy.URL + "/metadata", Input: "metadata"},
			{ID: "rewrite", URL: policy.URL + "/rewrite", Input: state.InputConversation, AllowMutations: []string{"model"}},
		},
	})))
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

	key := *app.Store.Config().LookupAPIKey("active")
	limit := int64(5)
	key.AllowedModels = append(key.AllowedModels, state.AllowedModel{Model: "B", TokenLimit: &limit})
	require.NoError(t, app.Store.Apply(state.APIKeyUpsertEvent(key.ID, key)))
	bucket := state.QuotaBucket{KeyID: key.ID, Model: "B"}
	require.NoError(t, app.Store.ApplyQuota(state.QuotaSnapshotEvent(map[state.QuotaBucket]int64{bucket: 0})))
	require.Contains(t, invoke(post(chatPath, body), "active", 429), "quota_exceeded")
	require.EqualValues(t, 2, rewrite.Load())
	require.Zero(t, upstream.Load())

	// The list contains only models granted to this caller.
	key.AllowedModels = key.AllowedModels[:1]
	require.NoError(t, app.Store.Apply(state.APIKeyUpsertEvent(key.ID, key)))

	list := invoke(httptest.NewRequest("GET", external+"/v1/models", nil), "active", 200)
	require.Contains(t, list, `"id":"A"`)
	require.NotContains(t, list, `"id":"B"`)
	require.EqualValues(t, 4, ingress.Load())
	require.EqualValues(t, 3, metadata.Load())
	require.EqualValues(t, 2, rewrite.Load())
}

func TestQuotaRefreshAfterReset(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer db.Close()
	app := directFront(t, "")
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		io.WriteString(w, `{"choices":[],"usage":{"prompt_tokens":1,"completion_tokens":2,"total_tokens":3}}`)
	}))
	defer backend.Close()
	require.NoError(t, app.Store.Apply(state.RouteUpsertEvent("/workspace/ws/endpoint/ep", state.Route{EndpointType: "internal", TargetURL: backend.URL})))
	key := state.APIKey{ID: "k", Workspace: "ws", SecretHash: state.HashSecret("client"), CanInvoke: true, TokenQuota: &state.TokenQuota{Limit: 3}}
	require.NoError(t, app.Store.Apply(state.APIKeyUpsertEvent(key.ID, key)))
	invoke := func(status int) {
		t.Helper()
		r := post(chatPath, `{"model":"m","messages":[{"role":"user","content":"hi"}]}`)
		r.Header.Set("X-Api-Key", "client")
		w := httptest.NewRecorder()
		app.ServeHTTP(w, r)
		require.Equal(t, status, w.Code, w.Body.String())
		if status == 429 {
			require.Contains(t, w.Body.String(), "quota_exceeded")
		}
	}
	expectBalance := func(level int64) {
		mock.ExpectBegin()
		mock.ExpectExec("SET LOCAL").WillReturnResult(sqlmock.NewResult(0, 0))
		mock.ExpectQuery("api.api_key_own_remaining").WillReturnRows(sqlmock.NewRows([]string{"key", "owner", "model", "type", "endpoint", "level"}).
			AddRow(key.ID, nil, nil, nil, nil, level))
		mock.ExpectCommit()
	}
	expectBalance(0)
	mock.ExpectBegin().WillReturnError(errors.New("ledger unavailable"))
	expectBalance(3)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	changed := make(chan struct{}, 2)
	src := source.PGQuotaSource{DB: db, Store: app.Store, Changed: changed, Interval: time.Hour}
	initial, err := src.Snapshot(ctx)
	require.NoError(t, err)
	require.NoError(t, app.Store.ApplyQuota(initial))
	invoke(429)

	// The failed read must not publish a snapshot before the reset arrives.
	changed <- struct{}{}
	changed <- struct{}{}
	err = src.Run(ctx, func(ctx context.Context, snapshot event.Event) error {
		invoke(429)
		require.NoError(t, app.Store.ApplyQuota(snapshot))
		invoke(200)
		invoke(429)
		cancel()
		return ctx.Err()
	})
	require.ErrorIs(t, err, context.Canceled)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestDirectStreamAdmissionAndMetrics(t *testing.T) {
	const eePath = "/workspace/ws/external-endpoint/ee"
	const chatSuffix = "/v1/chat/completions"
	const answerFrame = "data: " + `{"id":"up","model":"served","choices":[{"delta":{"content":"answer"}}]}` + "\n\n"

	var ingress atomic.Int32
	service := policyServer(t, func(w http.ResponseWriter, _ *http.Request) {
		ingress.Add(1)
		io.WriteString(w, `{"decision":"allow"}`)
	})
	host, _, err := net.SplitHostPort(service.Listener.Addr().String())
	require.NoError(t, err)
	start, release := make(chan struct{}, 1), make(chan struct{})
	pod := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, answerFrame)
		w.(http.Flusher).Flush()
		select {
		case start <- struct{}{}:
		default:
		}
		select {
		case <-release:
		case <-r.Context().Done():
		}
		// End before the usage frame; charge the interrupted stream estimate.
	}))
	defer pod.Close()
	app := directFront(t, host+"/32")
	require.NoError(t, app.Store.Apply(state.PolicyUpsertEvent("global", state.PolicyChain{
		Ingress: []state.PolicyItem{{ID: "check", URL: service.URL}},
	})))
	vector := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer vector.Close()
	app.Sink = proxy.NewVectorSink(vector.URL, 16)
	defer func() { require.NoError(t, app.Sink.Drain(context.Background())) }()

	k := state.APIKey{ID: "k", SecretHash: state.HashSecret("client"), Workspace: "ws", CanInvoke: true}
	k.Concurrency = 1
	k.TokenQuota = &state.TokenQuota{Limit: 3}
	require.NoError(t, app.Store.Apply(state.APIKeyUpsertEvent(k.ID, k)))
	b := state.QuotaBucket{KeyID: k.ID}
	require.NoError(t, app.Store.ApplyQuota(state.QuotaSnapshotEvent(map[state.QuotaBucket]int64{b: 3})))
	r := state.Route{EndpointType: "external", Upstreams: map[string]state.Upstream{"p": {URL: pod.URL, Name: "p"}}, ModelRoutes: []state.ModelRoute{
		{Model: "m", Targets: []state.ModelTarget{
			{Upstream: "p", UpstreamModel: "m", Weight: 1, MaxInflightRequests: 1},
			{Upstream: "p", UpstreamModel: "m", Weight: 1, Priority: 1, MaxInflightRequests: 2},
		}},
	}}
	require.NoError(t, app.Store.Apply(state.RouteUpsertEvent(eePath, r)))
	invoke := func(token string) *httptest.ResponseRecorder {
		req := post(eePath+chatSuffix, `{"model":"m","stream":true,"messages":[{"role":"user","content":"hi"}]}`)
		req.Header.Set("X-Api-Key", token)
		w := httptest.NewRecorder()
		app.ServeHTTP(w, req)
		return w
	}
	scrape := func() string {
		w := httptest.NewRecorder()
		app.ServeHTTP(w, httptest.NewRequest("GET", "/metrics", nil))
		require.Equal(t, 200, w.Code)
		return w.Body.String()
	}
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		defer close(done)
		done <- invoke("client")
	}()
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
		<-done // Finish publishing the request before draining Vector.
	}()
	select {
	case <-start:
	case <-time.After(3 * time.Second):
		t.Fatal("no upstream request")
	}
	require.Equal(t, 401, invoke("unknown").Code)
	require.Contains(t, invoke("client").Body.String(), "concurrency_exceeded")
	require.EqualValues(t, 1, ingress.Load())
	text := scrape()
	require.Contains(t, text, "neutree_vector_dropped_total ")
	require.Contains(t, text, "neutree_callout_requests_total 1")
	require.Regexp(t, `neutree_route_inflight\{[^\n]*\} 1\n`, text)
	require.Regexp(t, `neutree_route_inflight_limit\{[^\n]*\} 2\n`, text)
	require.Regexp(t, `neutree_route_compiled_targets\{[^\n]*\} 2\n`, text)
	close(release)
	require.Equal(t, 200, (<-done).Code)
	require.EqualValues(t, 0, app.Store.Balances()[b].Load())
	require.Contains(t, invoke("client").Body.String(), "quota_exceeded")
	k.Disabled = true
	require.NoError(t, app.Store.Apply(state.APIKeyUpsertEvent(k.ID, k)))
	require.Equal(t, 403, invoke("client").Code)
	text = scrape()
	for _, status := range []string{"200", "401", "403", "429"} {
		require.Contains(t, text, `status_code="`+status+`"`)
	}
	for _, metric := range strings.Fields("completed_requests_total request_duration_seconds_count inflight_limit compiled_targets") {
		require.Contains(t, text, "neutree_route_"+metric+"{")
	}
	require.Regexp(t, `neutree_route_inflight\{[^\n]*\} 0\n`, text)
}
