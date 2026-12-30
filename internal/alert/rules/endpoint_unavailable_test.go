package rules

import (
	"context"
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	clocktesting "k8s.io/utils/clock/testing"

	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/internal/alert"
	"github.com/neutree-ai/neutree/pkg/storage"
)

func TestProbeTracker(t *testing.T) {
	tr := newProbeTracker(3, time.Now, func(s *probeState) alert.Alert {
		return alert.Alert{Labels: map[string]string{"name": s.name, "err": s.lastErr}}
	})
	a, b := endpointRef{workspace: "w", name: "a"}, endpointRef{workspace: "w", name: "b"}

	fires := func(ref endpointRef, errMsg string) bool {
		got := tr.observe(ref, errMsg)
		return got != nil && !got.Resolved
	}
	resolves := func(ref endpointRef) bool {
		got := tr.observe(ref, "")
		return got != nil && got.Resolved
	}

	assert.True(t, resolves(a))

	assert.Nil(t, tr.observe(a, "e1"))
	assert.Nil(t, tr.observe(a, "e2"))
	assert.True(t, fires(a, "e3"))
	assert.True(t, fires(a, "e4"), "keeps firing so the alert is refreshed")
	assert.Equal(t, []alert.Alert{{Labels: map[string]string{"name": "a", "err": "e4"}}}, tr.refreshFiring(nil))
	assert.Empty(t, tr.refreshFiring(map[string]string{a.key(): ""}), "probed keys are left out")

	assert.True(t, resolves(a))
	assert.Empty(t, tr.refreshFiring(nil))

	// A success in between restarts the count.
	assert.Nil(t, tr.observe(a, "e"))
	assert.Nil(t, tr.observe(a, "e"))
	assert.True(t, resolves(a))
	assert.Nil(t, tr.observe(a, "e"))
	assert.Nil(t, tr.observe(a, "e"))
	assert.True(t, fires(a, "e"))

	// A failing unknown key does not resolve.
	assert.Nil(t, tr.observe(b, "e"))

	tr.retain(maps.Keys(map[string]bool{b.key(): true}))
	assert.Empty(t, tr.refreshFiring(nil))
	assert.NotContains(t, tr.states, a.key())
}

// isResolve reports whether a is a resolve.
func isResolve(a *alert.Alert) bool { return a != nil && a.Resolved }

// Every success resolves: an alert may be open from an earlier leader, or
// because recording the previous resolve failed.
func TestProbeTrackerEverySuccessResolves(t *testing.T) {
	tr := newProbeTracker(3, time.Now, func(s *probeState) alert.Alert { return alert.Alert{Labels: map[string]string{"name": s.name}} })
	a := endpointRef{workspace: "w", name: "a"}

	assert.Nil(t, tr.observe(a, "e1"))
	assert.True(t, isResolve(tr.observe(a, "")), "after a failure below the threshold")
	assert.True(t, isResolve(tr.observe(a, "")), "again, in case the last one was not recorded")
}

// A refusal is logged at once, then at most once an interval while it lasts,
// and at once again after a probe gets through.
func TestProbeTrackerWarnsRefusalAtALowRate(t *testing.T) {
	clock := clocktesting.NewFakeClock(time.Date(2026, 12, 23, 0, 0, 0, 0, time.UTC))
	tr := newProbeTracker(1, clock.Now, func(s *probeState) alert.Alert { return alert.Alert{} })
	a := endpointRef{workspace: "w", name: "a"}

	assert.True(t, tr.warnRefused(a))
	assert.False(t, tr.warnRefused(a))
	clock.Step(refusalLogInterval - time.Second)
	assert.False(t, tr.warnRefused(a))
	clock.Step(time.Second)
	assert.True(t, tr.warnRefused(a), "repeated while the refusal lasts")
	tr.observe(a, "e")
	assert.True(t, tr.warnRefused(a))
	tr.observe(a, "")
	assert.True(t, tr.warnRefused(a))
}

func TestGatewayResolvesOnFirstSuccess(t *testing.T) {
	gw := &fakeGateway{status: map[string]int{}, down: true}
	srv := httptest.NewServer(gw)
	defer srv.Close()

	rule := NewEndpointUnavailable(&fakeProbeStorage{}, srv.URL, "", nil, nil)
	rule.recheckInterval = 0

	alerts, err := evaluate(rule, context.Background())
	require.NoError(t, err)
	assert.Empty(t, alerts)

	gw.setDown(false)

	alerts, err = evaluate(rule, context.Background())
	require.NoError(t, err)
	require.Len(t, alerts, 1)
	assert.Equal(t, AlertGatewayUnreachable, alerts[0].Labels[alert.LabelAlertName])
	assert.True(t, isResolve(&alerts[0]))
}

// Until the probe consumer is ready only the gateway is checked, so a gateway
// that is down as the leader starts still fires GatewayUnreachable.
func TestEndpointUnavailableChecksTheGatewayBeforeProbesAreReady(t *testing.T) {
	gw := &fakeGateway{status: map[string]int{}, down: true}
	srv := httptest.NewServer(gw)
	defer srv.Close()

	ready := make(chan struct{})
	store := &fakeProbeStorage{endpoints: []v1.Endpoint{endpoint("ep", v1.TextGenerationModelTask, nil)}}
	rule := NewEndpointUnavailable(store, srv.URL, "", ready, nil)
	rule.recheckInterval = 0
	clock := clocktesting.NewFakeClock(time.Date(2026, 12, 23, 0, 0, 0, 0, time.UTC))
	rule.now = clock.Now

	var alerts []alert.Alert

	// One round a minute; the gateway has not answered yet this term.
	for range int(gatewayStartGrace/probeInterval) + 1 {
		var err error
		alerts, err = evaluate(rule, context.Background())
		require.NoError(t, err)
		clock.Step(probeInterval)
	}

	require.Len(t, alerts, 1)
	assert.Equal(t, AlertGatewayUnreachable, alerts[0].Labels[alert.LabelAlertName])
	assert.False(t, alerts[0].Resolved)

	gw.setDown(false)

	alerts, err := evaluate(rule, context.Background())
	require.NoError(t, err)
	assert.Equal(t, []string{AlertGatewayUnreachable + ":"}, keys(byName(alerts)))
	assert.Empty(t, gw.requests, "no endpoint is probed before the probe consumer is ready")

	close(ready)

	_, err = evaluate(rule, context.Background())
	require.NoError(t, err)
	assert.Len(t, gw.requests, 1)
}

// A probe the gateway itself refuses says nothing about the endpoint: it
// neither counts as a failure nor resolves, and a firing alert stays firing.
// The same status proxied from the engine is a failure.
func TestEndpointUnavailableProbeRefusedByTheGateway(t *testing.T) {
	gw := &fakeGateway{status: map[string]int{"ep": http.StatusServiceUnavailable}, fromEngine: map[string]bool{}}
	srv := httptest.NewServer(gw)
	defer srv.Close()

	store := &fakeProbeStorage{endpoints: []v1.Endpoint{endpoint("ep", v1.TextGenerationModelTask, nil)}}
	rule := NewEndpointUnavailable(store, srv.URL, "", nil, nil)
	rule.recheckInterval = 0

	round := func() []alert.Alert {
		t.Helper()

		alerts, err := evaluate(rule, context.Background())
		require.NoError(t, err)

		var named []alert.Alert
		for _, a := range alerts {
			if a.Labels[alert.LabelAlertName] == AlertEndpointUnavailable {
				named = append(named, a)
			}
		}

		return named
	}

	setStatus := func(code int, fromEngine bool) {
		gw.mu.Lock()
		gw.status["ep"], gw.fromEngine["ep"] = code, fromEngine
		gw.mu.Unlock()
	}

	round()
	setStatus(http.StatusForbidden, false)

	for range 2 * probeFailureThreshold {
		assert.Empty(t, round(), "a refused probe is not a failure")
	}

	setStatus(http.StatusServiceUnavailable, false)
	round()

	fired := round()
	require.Len(t, fired, 1, "the refused probes neither counted nor reset the count")
	assert.False(t, fired[0].Resolved)

	for _, code := range []int{http.StatusUnauthorized, http.StatusForbidden} {
		setStatus(code, false)

		got := round()
		require.Len(t, got, 1, "HTTP %d", code)
		assert.False(t, got[0].Resolved, "a firing alert stays refreshed while the probe is refused")
	}

	setStatus(http.StatusOK, false)
	require.Len(t, round(), 1)

	setStatus(http.StatusUnauthorized, true)

	for range probeFailureThreshold - 1 {
		assert.Empty(t, round())
	}

	got := round()
	require.Len(t, got, 1, "the engine's own 401 is a failure")
	assert.False(t, got[0].Resolved)
}

// PostgreSQL rejects NUL in jsonb, so a gateway's answer must not carry it
// into last_error, or the whole batch of alerts fails to record.
func TestEndpointUnavailableLastErrorIsSafeText(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte("up\x00stream\xfe"))
		}
	}))
	defer srv.Close()

	store := &fakeProbeStorage{endpoints: []v1.Endpoint{endpoint("ep", v1.TextGenerationModelTask, nil)}}
	rule := NewEndpointUnavailable(store, srv.URL, "", nil, nil)
	rule.recheckInterval = 0

	var alerts []alert.Alert

	for range probeFailureThreshold {
		var err error
		alerts, err = evaluate(rule, context.Background())
		require.NoError(t, err)
	}

	alerts = firingOf(alerts)
	require.Len(t, alerts, 1)
	assert.Equal(t, "HTTP 502: up stream\uFFFD", alerts[0].Annotations[AnnotationLastError])
}

func intPtr(i int) *int { return &i }

// evaluate runs one round and returns everything it reported.
func evaluate(rule *EndpointUnavailable, ctx context.Context) ([]alert.Alert, error) { //nolint:revive
	var (
		mu     sync.Mutex
		alerts []alert.Alert
	)

	err := rule.Evaluate(ctx, func(a []alert.Alert) {
		mu.Lock()
		alerts = append(alerts, a...)
		mu.Unlock()
	})

	return alerts, err
}

func endpoint(name, task string, mutate func(*v1.Endpoint)) v1.Endpoint {
	ep := v1.Endpoint{
		Metadata: &v1.Metadata{Name: name, Workspace: "default"},
		Spec: &v1.EndpointSpec{
			Model:    &v1.ModelSpec{Name: "spec-model", Task: task},
			Replicas: v1.ReplicaSpec{Num: intPtr(1)},
		},
		Status: &v1.EndpointStatus{
			Phase:        v1.EndpointPhaseRUNNING,
			ServiceURL:   "http://gw/workspace/default/endpoint/" + name,
			ServedModels: []string{"served-model"},
		},
	}

	if mutate != nil {
		mutate(&ep)
	}

	return ep
}

func TestTargetOf(t *testing.T) {
	chat := endpoint("chat", v1.TextGenerationModelTask, nil)
	target := targetOf(&chat)
	require.NotNil(t, target)
	assert.Equal(t, "/workspace/default/endpoint/chat"+v1.RouteTypeChatCompletions, target.path)
	assert.JSONEq(t,
		`{"model":"served-model","messages":[{"role":"user","content":"ping"}],"max_tokens":1,"stream":false}`,
		string(target.body))

	emb := endpoint("emb", v1.TextEmbeddingModelTask, func(ep *v1.Endpoint) { ep.Status.ServedModels = nil })
	target = targetOf(&emb)
	require.NotNil(t, target)
	assert.Equal(t, "/workspace/default/endpoint/emb"+v1.RouteTypeEmbeddings, target.path)
	assert.JSONEq(t, `{"model":"spec-model","input":"ping"}`, string(target.body))

	rerank := endpoint("rr", v1.TextRerankModelTask, nil)
	target = targetOf(&rerank)
	require.NotNil(t, target)
	assert.Equal(t, "/workspace/default/endpoint/rr"+v1.RouteTypeRerank, target.path)
	assert.JSONEq(t, `{"model":"served-model","query":"ping","documents":["pong"]}`, string(target.body))

	// Once Running, an endpoint is probed in every phase but paused or deleted:
	// the controller may report Failed when it cannot reach the cluster, and a
	// rollout or a crash loop shows as Deploying while users still get errors.
	for _, phase := range []v1.EndpointPhase{
		v1.EndpointPhaseFAILED, v1.EndpointPhaseDEPLOYING, v1.EndpointPhasePENDING, v1.EndpointPhaseMODELDOWNLOADING, "",
	} {
		ep := endpoint("p", v1.TextGenerationModelTask, func(ep *v1.Endpoint) { ep.Status.Phase = phase })
		assert.NotNil(t, targetOf(&ep), "phase %q", phase)
	}

	skipped := map[string]v1.Endpoint{
		"deleted": endpoint("x", v1.TextGenerationModelTask, func(ep *v1.Endpoint) { ep.Metadata.DeletionTimestamp = "now" }),
		"zero replicas": endpoint("x", v1.TextGenerationModelTask, func(ep *v1.Endpoint) {
			ep.Spec.Replicas.Num = intPtr(0)
		}),
		"never running, failed": endpoint("x", v1.TextGenerationModelTask, func(ep *v1.Endpoint) {
			ep.Status.ServiceURL = ""
			ep.Status.Phase = v1.EndpointPhaseFAILED
		}),
		"first deployment": endpoint("x", v1.TextGenerationModelTask, func(ep *v1.Endpoint) {
			ep.Status.ServiceURL = ""
			ep.Status.Phase = v1.EndpointPhaseDEPLOYING
		}),
		"paused":     endpoint("x", v1.TextGenerationModelTask, func(ep *v1.Endpoint) { ep.Status.Phase = v1.EndpointPhasePAUSED }),
		"deleting":   endpoint("x", v1.TextGenerationModelTask, func(ep *v1.Endpoint) { ep.Status.Phase = v1.EndpointPhaseDELETING }),
		"phase gone": endpoint("x", v1.TextGenerationModelTask, func(ep *v1.Endpoint) { ep.Status.Phase = v1.EndpointPhaseDELETED }),
		"no model":   endpoint("x", v1.TextGenerationModelTask, func(ep *v1.Endpoint) { ep.Spec.Model = nil }),
		"no status":  endpoint("x", v1.TextGenerationModelTask, func(ep *v1.Endpoint) { ep.Status = nil }),
		"other task": endpoint("x", "text-to-speech", nil),
		"no model name": endpoint("x", v1.TextGenerationModelTask, func(ep *v1.Endpoint) {
			ep.Spec.Model.Name = ""
			ep.Status.ServedModels = nil
		}),
	}

	for name, ep := range skipped {
		assert.Nil(t, targetOf(&ep), name)
	}
}

type fakeProbeStorage struct {
	endpoints  []v1.Endpoint
	engines    []v1.Engine
	enginesErr error
	openAlerts []storage.Alert
	queries    [][]storage.Filter
}

func (f *fakeProbeStorage) ListEndpoint(storage.ListOption) ([]v1.Endpoint, error) {
	return f.endpoints, nil
}

func (f *fakeProbeStorage) ListEngine(storage.ListOption) ([]v1.Engine, error) {
	return f.engines, f.enginesErr
}

func (f *fakeProbeStorage) GenericQuery(table, _ string, filters []storage.Filter, result interface{}) error {
	f.queries = append(f.queries, filters)

	if table != storage.ALERT_TABLE {
		return nil
	}

	raw, err := json.Marshal(f.openAlerts)
	if err != nil {
		return err
	}

	return json.Unmarshal(raw, result)
}

// fakeGateway answers probes per endpoint name; an unset name succeeds.
type fakeGateway struct {
	mu     sync.Mutex
	down   bool
	status map[string]int
	// fromEngine marks the answers of these endpoints as proxied from the
	// engine, the way Kong does.
	fromEngine map[string]bool
	requests   []*http.Request
	bodies     []string
}

func (g *fakeGateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)

	g.mu.Lock()
	defer g.mu.Unlock()

	if g.down {
		w.WriteHeader(http.StatusBadGateway)
		return
	}

	if r.URL.Path == "/" {
		w.WriteHeader(http.StatusNotFound)
		return
	}

	g.requests = append(g.requests, r)
	g.bodies = append(g.bodies, string(body))

	parts := strings.Split(r.URL.Path, "/")
	if code, ok := g.status[parts[4]]; ok {
		if g.fromEngine[parts[4]] {
			w.Header().Set("X-Kong-Upstream-Latency", "1")
		}

		w.WriteHeader(code)
		_, _ = w.Write([]byte("no healthy replica"))

		return
	}

	_, _ = w.Write([]byte(`{}`))
}

func (g *fakeGateway) setDown(down bool) {
	g.mu.Lock()
	g.down = down
	g.mu.Unlock()
}

// firingOf leaves out the resolves, which every success reports.
func firingOf(alerts []alert.Alert) []alert.Alert {
	return slices.DeleteFunc(slices.Clone(alerts), func(a alert.Alert) bool { return a.Resolved })
}

func byName(alerts []alert.Alert) map[string]alert.Alert {
	out := map[string]alert.Alert{}
	for _, a := range alerts {
		key := a.Labels[alert.LabelAlertName] + ":" + a.Labels[alert.LabelEndpoint]
		out[key] = a
	}

	return out
}

func TestEndpointUnavailableEvaluate(t *testing.T) {
	gw := &fakeGateway{status: map[string]int{}}
	srv := httptest.NewServer(gw)
	defer srv.Close()

	store := &fakeProbeStorage{endpoints: []v1.Endpoint{
		endpoint("good", v1.TextGenerationModelTask, nil),
		endpoint("bad", v1.TextEmbeddingModelTask, nil),
		endpoint("paused", v1.TextGenerationModelTask, func(ep *v1.Endpoint) { ep.Status.Phase = v1.EndpointPhasePAUSED }),
	}}

	now := time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)
	rule := NewEndpointUnavailable(store, srv.URL+"/", "probe-key", nil, nil)
	rule.recheckInterval = 0
	rule.now = func() time.Time { return now }

	ctx := context.Background()
	gw.status["bad"] = http.StatusServiceUnavailable

	// Round 1: successes resolve anything left open.
	alerts, err := evaluate(rule, ctx)
	require.NoError(t, err)
	got := byName(alerts)
	assert.Len(t, got, 2)
	assert.True(t, got[AlertGatewayUnreachable+":"].Resolved)
	assert.True(t, got[AlertEndpointUnavailable+":good"].Resolved)

	require.Len(t, gw.requests, 2, "the paused endpoint is not probed")

	for i, r := range gw.requests {
		assert.Equal(t, http.MethodPost, r.Method)
		assert.Equal(t, "Bearer probe-key", r.Header.Get("Authorization"))

		if strings.Contains(r.URL.Path, "/bad/") {
			assert.Equal(t, "/workspace/default/endpoint/bad/v1/embeddings", r.URL.Path)
			assert.JSONEq(t, `{"model":"served-model","input":"ping"}`, gw.bodies[i])
		}
	}

	// Rounds 2 and 3: the third consecutive failure fires.
	alerts, err = evaluate(rule, ctx)
	require.NoError(t, err)
	assert.Empty(t, firingOf(alerts))

	alerts, err = evaluate(rule, ctx)
	require.NoError(t, err)

	firing := firingOf(alerts)
	require.Len(t, firing, 1)

	fired := firing[0]
	assert.False(t, fired.Resolved)
	assert.Equal(t, map[string]string{
		"alertname": AlertEndpointUnavailable, "workspace": "default", "endpoint": "bad", "severity": "critical",
	}, fired.Labels)
	assert.Equal(t, map[string]string{
		"reason": "probe_failed", "failures": "3", "last_error": "HTTP 503: no healthy replica",
	}, fired.Annotations, "structured fields only, no display text")

	// The gateway goes away: endpoint counts stop, the firing alert stays
	// refreshed, and GatewayUnreachable fires after three rounds.
	gw.setDown(true)

	for i := 0; i < 2; i++ {
		alerts, err = evaluate(rule, ctx)
		require.NoError(t, err)
		assert.Equal(t, []string{AlertEndpointUnavailable + ":bad"}, keys(byName(alerts)))
	}

	alerts, err = evaluate(rule, ctx)
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{AlertEndpointUnavailable + ":bad", AlertGatewayUnreachable + ":"}, keys(byName(alerts)))
	assert.NotContains(t, byName(alerts)[AlertGatewayUnreachable+":"].Labels, alert.LabelWorkspace, "a global alert")
	gwAnnotations := byName(alerts)[AlertGatewayUnreachable+":"].Annotations
	assert.Equal(t, "gateway_unreachable", gwAnnotations["reason"])
	assert.Equal(t, "3", gwAnnotations["failures"])
	assert.NotEmpty(t, gwAnnotations["last_error"])

	// Back: the gateway alert and the recovered endpoint resolve.
	gw.setDown(false)
	gw.mu.Lock()
	delete(gw.status, "bad")
	gw.mu.Unlock()

	alerts, err = evaluate(rule, ctx)
	require.NoError(t, err)
	got = byName(alerts)
	assert.Empty(t, firingOf(alerts))
	assert.True(t, got[AlertGatewayUnreachable+":"].Resolved)
	assert.True(t, got[AlertEndpointUnavailable+":bad"].Resolved)
	assert.Equal(t, fired.Labels, got[AlertEndpointUnavailable+":bad"].Labels, "same labels, same fingerprint")
	assert.Equal(t, map[string]string{"reason": "probe_failed"}, got[AlertEndpointUnavailable+":bad"].Annotations)
	assert.Equal(t, map[string]string{"reason": "gateway_unreachable"}, got[AlertGatewayUnreachable+":"].Annotations)
}

func keys(m map[string]alert.Alert) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}

	return out
}

func TestEndpointUnavailableResolvesOrphans(t *testing.T) {
	srv := httptest.NewServer(&fakeGateway{status: map[string]int{}})
	defer srv.Close()

	orphanLabels := map[string]string{
		"alertname": AlertEndpointUnavailable, "workspace": "default", "endpoint": "deleted", "severity": "critical",
	}
	liveLabels := map[string]string{
		"alertname": AlertEndpointUnavailable, "workspace": "default", "endpoint": "live", "severity": "critical",
	}

	store := &fakeProbeStorage{
		endpoints:  []v1.Endpoint{endpoint("live", v1.TextGenerationModelTask, nil)},
		openAlerts: []storage.Alert{{Labels: orphanLabels}, {Labels: liveLabels}},
	}

	rule := NewEndpointUnavailable(store, srv.URL, "", nil, nil)
	rule.recheckInterval = 0
	now := time.Now()
	rule.now = func() time.Time { return now }

	alerts, err := evaluate(rule, context.Background())
	require.NoError(t, err)

	got := byName(alerts)
	require.Contains(t, got, AlertEndpointUnavailable+":deleted")
	assert.Equal(t, orphanLabels, got[AlertEndpointUnavailable+":deleted"].Labels)
	assert.True(t, got[AlertEndpointUnavailable+":deleted"].Resolved)
	assert.Equal(t, map[string]string{"reason": "probe_failed"}, got[AlertEndpointUnavailable+":deleted"].Annotations)

	require.Len(t, store.queries, 1)
	assert.Contains(t, store.queries[0], storage.Filter{Column: "source", Operator: "eq", Value: "core:endpoint-unavailable"})
	assert.Contains(t, store.queries[0], storage.Filter{Column: "state", Operator: "in", Value: "(firing,stale)"})
}

// A firing endpoint that goes Deploying while it still fails, as in a rollout
// after a fault, stays firing; only a successful probe resolves it.
func TestEndpointUnavailableKeepsFiringWhileDeploying(t *testing.T) {
	gw := &fakeGateway{status: map[string]int{"bad": http.StatusServiceUnavailable}}
	srv := httptest.NewServer(gw)
	defer srv.Close()

	store := &fakeProbeStorage{endpoints: []v1.Endpoint{endpoint("bad", v1.TextGenerationModelTask, nil)}}
	rule := NewEndpointUnavailable(store, srv.URL, "", nil, nil)
	rule.recheckInterval = 0
	ctx := context.Background()

	var alerts []alert.Alert

	for i := 0; i < probeFailureThreshold; i++ {
		var err error
		alerts, err = evaluate(rule, ctx)
		require.NoError(t, err)
	}

	alerts = firingOf(alerts)
	require.Len(t, alerts, 1)

	firing := []storage.Alert{{Labels: alerts[0].Labels}}
	store.openAlerts = firing
	store.endpoints[0].Status.Phase = v1.EndpointPhaseDEPLOYING

	alerts, err := evaluate(rule, ctx)
	require.NoError(t, err)
	alerts = firingOf(alerts)
	assert.Len(t, firingOf(alerts), 1, "still firing, not resolved as an orphan")

	gw.mu.Lock()
	delete(gw.status, "bad")
	gw.mu.Unlock()

	alerts, err = evaluate(rule, ctx)
	require.NoError(t, err)
	assert.True(t, byName(alerts)[AlertEndpointUnavailable+":bad"].Resolved, "resolved by the successful probe")

	// Pausing is intentional: the open alert closes as an orphan.
	store.endpoints[0].Spec.Replicas.Num = intPtr(0)

	alerts, err = evaluate(rule, ctx)
	require.NoError(t, err)
	assert.True(t, byName(alerts)[AlertEndpointUnavailable+":bad"].Resolved)
}

// slowGateway answers every probe after delay.
type slowGateway struct {
	delay time.Duration
	mu    sync.Mutex
	paths []string
}

func (g *slowGateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/" {
		w.WriteHeader(http.StatusNotFound)
		return
	}

	g.mu.Lock()
	g.paths = append(g.paths, r.URL.Path)
	g.mu.Unlock()

	select {
	case <-time.After(g.delay):
		w.WriteHeader(http.StatusServiceUnavailable)
	case <-r.Context().Done():
	}
}

func (g *slowGateway) count() int {
	g.mu.Lock()
	defer g.mu.Unlock()

	return len(g.paths)
}

// A probe that cannot get its full timeout before the round ends is not
// started, and does not count as a failure.
func TestEndpointUnavailableProbeBudget(t *testing.T) {
	gw := &slowGateway{delay: 200 * time.Millisecond}
	srv := httptest.NewServer(gw)
	defer srv.Close()

	store := &fakeProbeStorage{endpoints: []v1.Endpoint{
		endpoint("a", v1.TextGenerationModelTask, nil),
		endpoint("b", v1.TextGenerationModelTask, nil),
		endpoint("c", v1.TextGenerationModelTask, nil),
	}}
	rule := NewEndpointUnavailable(store, srv.URL, "", nil, nil)
	rule.recheckInterval = 0
	rule.concurrency = 1
	rule.probeTimeout = 400 * time.Millisecond

	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()

	_, err := evaluate(rule, ctx)
	require.NoError(t, err)
	assert.Equal(t, 1, gw.count(), "only the first probe had its full timeout left")

	failures := 0
	for _, s := range rule.tracker.states {
		failures += s.failures
	}

	assert.Equal(t, 1, failures, "unprobed endpoints keep their count")
}

// An endpoint left unprobed by a short round keeps its firing alert refreshed.
func TestEndpointUnavailableRefreshesUnprobedFiring(t *testing.T) {
	gw := &fakeGateway{status: map[string]int{"bad": http.StatusServiceUnavailable}}
	srv := httptest.NewServer(gw)
	defer srv.Close()

	store := &fakeProbeStorage{endpoints: []v1.Endpoint{endpoint("bad", v1.TextGenerationModelTask, nil)}}
	rule := NewEndpointUnavailable(store, srv.URL, "", nil, nil)
	rule.recheckInterval = 0

	for i := 0; i < probeFailureThreshold; i++ {
		_, err := evaluate(rule, context.Background())
		require.NoError(t, err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), rule.probeTimeout/2)
	defer cancel()

	gw.mu.Lock()
	before := len(gw.requests)
	gw.mu.Unlock()

	alerts, err := evaluate(rule, ctx)
	require.NoError(t, err)

	alerts = firingOf(alerts)
	require.Len(t, alerts, 1)
	assert.Equal(t, AlertEndpointUnavailable, alerts[0].Labels[alert.LabelAlertName])

	gw.mu.Lock()
	assert.Equal(t, before, len(gw.requests), "no probe was started")
	gw.mu.Unlock()
}

// A firing alert whose probe the gateway keeps refusing stays refreshed for
// a few rounds only, then is left to go stale. Only a 401, the gateway not
// knowing the credential, sets the probe consumer up again, once a round.
func TestEndpointUnavailableLongRefusal(t *testing.T) {
	gw := &fakeGateway{status: map[string]int{"ep": http.StatusServiceUnavailable, "ep2": http.StatusServiceUnavailable},
		fromEngine: map[string]bool{}}
	srv := httptest.NewServer(gw)
	defer srv.Close()

	var syncs int

	store := &fakeProbeStorage{endpoints: []v1.Endpoint{
		endpoint("ep", v1.TextGenerationModelTask, nil), endpoint("ep2", v1.TextGenerationModelTask, nil)}}
	rule := NewEndpointUnavailable(store, srv.URL, "", nil, func() error {
		syncs++
		return nil
	})
	rule.recheckInterval = 0

	firing := func() int {
		t.Helper()

		alerts, err := evaluate(rule, context.Background())
		require.NoError(t, err)

		return len(firingOf(alerts))
	}

	for range probeFailureThreshold {
		firing()
	}

	setStatus := func(code int) {
		gw.mu.Lock()
		gw.status["ep"], gw.status["ep2"] = code, code
		gw.mu.Unlock()
	}

	setStatus(http.StatusForbidden)

	for i := range probeFailureThreshold {
		assert.Equal(t, 2, firing(), "refused round %d refreshes", i+1)
	}

	assert.Zero(t, firing(), "after the threshold of refused rounds the alerts are left to go stale")
	assert.Zero(t, syncs, "a 403 is not about the credential")

	setStatus(http.StatusUnauthorized)
	firing()
	assert.Equal(t, 1, syncs, "two 401s in a round set the consumer up once")
	firing()
	assert.Equal(t, 2, syncs)

	setStatus(http.StatusServiceUnavailable)
	assert.Equal(t, 2, firing(), "a probe that gets through counts again")
}

// An engine version that declares no Playground does not promise the inference
// API, so its endpoints are not probed and an alert already open is resolved.
// Every other version, undeclared or unknown included, is probed.
func TestEndpointUnavailableSkipsEnginesWithoutInference(t *testing.T) {
	gw := &fakeGateway{status: map[string]int{}}
	srv := httptest.NewServer(gw)
	defer srv.Close()

	on := func(workspace, engine, version string) func(*v1.Endpoint) {
		return func(ep *v1.Endpoint) {
			ep.Metadata.Workspace = workspace
			ep.Spec.Engine = &v1.EndpointEngineSpec{Engine: engine, Version: version}
		}
	}
	playground := func(version string, enabled bool) *v1.EngineVersion {
		return &v1.EngineVersion{Version: version, Capabilities: &v1.EngineCapabilities{
			Playground: &v1.PlaygroundCapability{Enabled: enabled},
		}}
	}

	const task = v1.TextGenerationModelTask

	store := &fakeProbeStorage{
		endpoints: []v1.Endpoint{
			endpoint("opted-out", task, on("default", "custom", "v3")),
			endpoint("opted-in", task, on("default", "custom", "v2")),
			endpoint("undeclared", task, on("default", "custom", "v1")),
			endpoint("unknown-version", task, on("default", "custom", "v9")),
			endpoint("other-workspace", task, on("ws2", "custom", "v3")),
			endpoint("no-engine", task, nil),
		},
		engines: []v1.Engine{{
			Metadata: &v1.Metadata{Workspace: "default", Name: "custom"},
			Spec: &v1.EngineSpec{Versions: []*v1.EngineVersion{
				{Version: "v1"}, playground("v2", true), playground("v3", false),
			}},
		}},
		openAlerts: []storage.Alert{{Labels: map[string]string{
			alert.LabelAlertName: AlertEndpointUnavailable, alert.LabelWorkspace: "default", alert.LabelEndpoint: "opted-out",
		}}},
	}
	rule := NewEndpointUnavailable(store, srv.URL, "", nil, nil)
	rule.recheckInterval = 0

	alerts, err := evaluate(rule, context.Background())
	require.NoError(t, err)

	var probed []string
	for _, req := range gw.requests {
		probed = append(probed, strings.Split(req.URL.Path, "/")[4])
	}

	assert.ElementsMatch(t, []string{"opted-in", "undeclared", "unknown-version", "other-workspace", "no-engine"}, probed)

	resolved, ok := byName(alerts)[AlertEndpointUnavailable+":opted-out"]
	require.True(t, ok)
	assert.True(t, resolved.Resolved)
}

// Without the engines the rule cannot tell which endpoints to probe, so the
// round neither probes nor resolves anything.
func TestEndpointUnavailableEngineListFailure(t *testing.T) {
	gw := &fakeGateway{status: map[string]int{}}
	srv := httptest.NewServer(gw)
	defer srv.Close()

	store := &fakeProbeStorage{
		endpoints:  []v1.Endpoint{endpoint("ep", v1.TextGenerationModelTask, nil)},
		enginesErr: assert.AnError,
		openAlerts: []storage.Alert{{Labels: map[string]string{
			alert.LabelAlertName: AlertEndpointUnavailable, alert.LabelWorkspace: "default", alert.LabelEndpoint: "gone",
		}}},
	}
	rule := NewEndpointUnavailable(store, srv.URL, "", nil, nil)
	rule.recheckInterval = 0

	alerts, err := evaluate(rule, context.Background())
	require.ErrorIs(t, err, assert.AnError)
	assert.Empty(t, gw.requests)
	assert.NotContains(t, byName(alerts), AlertEndpointUnavailable+":gone")
}
