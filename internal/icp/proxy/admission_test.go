package proxy

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/neutree-ai/neutree/internal/icp/protocol"
	"github.com/neutree-ai/neutree/internal/icp/state"
	"github.com/stretchr/testify/require"
)

func TestQuotaDimensions(t *testing.T) {
	const model = "text"
	limit := int64(5)
	key := state.APIKey{ID: "a", OwnerID: "owner", GroupTokenPool: true, TokenQuota: &state.TokenQuota{Limit: 5}, AllowedModels: []state.AllowedModel{
		{Model: model, Type: "external", EndpointName: "ep", TokenLimit: &limit}, {Model: "free"},
	}}
	own := state.QuotaBucket{KeyID: key.ID}
	pool := state.QuotaBucket{OwnerID: key.OwnerID}
	scoped := state.QuotaBucket{KeyID: key.ID, Model: model, Type: "external", Endpoint: "ep"}
	levels := map[state.QuotaBucket]int64{own: 0, pool: 4, scoped: 0}
	var store state.Store
	require.NoError(t, store.ApplyQuota(state.QuotaSnapshotEvent(levels)))
	var a admission
	check := func(k state.APIKey, m, ep string, usage int64, want string) {
		t.Helper()
		p := quotaPlugin{admission: &a, store: &store, route: state.Route{EndpointType: "external", EndpointName: ep}}
		rc := RequestContext{Model: m, Consumer: k.ID, APIKey: &k, Status: 200, Usage: &protocol.Usage{Total: usage}}
		err := p.OnRequest(&rc)
		if want != "" {
			var denied *HTTPError
			require.ErrorAs(t, err, &denied)
			require.Equal(t, want, denied.Code)
			return
		}
		require.NoError(t, err)
		p.OnComplete(&rc)
	}
	check(key, model, "ep", 0, "quota_exceeded")
	check(key, model, "other", 0, "")
	check(key, "", "ep", 0, "")
	check(key, "free", "ep", 4, "")
	key.ID = "b"
	check(key, "free", "ep", 0, "quota_exceeded")
	key.ID = "a"
	key.GroupTokenPool = false
	key.AllowedModels = nil
	check(key, "", "ep", 0, "quota_exceeded")
	require.NoError(t, store.ApplyQuota(state.QuotaSnapshotEvent(nil)))
	check(key, model, "ep", 0, "")
}

func TestOrderedRateWindows(t *testing.T) {
	var a admission
	k := state.APIKey{ID: "k", RPS: 1, RPM: 2}
	for _, step := range []struct {
		at    int64
		retry int
	}{{60, 0}, {60, 1}, {61, 0}, {62, 58}, {119, 1}, {120, 0}} {
		require.Equal(t, step.retry, a.localRate(&k, step.at))
	}
	k.ID = "other"
	a.localRate(&k, 240)
	require.NotContains(t, a.rates, "k")
}

func TestSharedRateFallback(t *testing.T) {
	db, m, err := sqlmock.New()
	require.NoError(t, err)
	defer db.Close()
	key := state.APIKey{ID: "k", RPS: 10, RPM: 1, Concurrency: 1}
	var store state.Store
	p := quotaPlugin{admission: &admission{global: &pgRateCounter{db: db}}, store: &store}
	try := func(want string) {
		t.Helper()
		x := exchange{RequestContext: RequestContext{Request: httptest.NewRequest("GET", "/", nil), APIKey: &key}}
		err := p.OnRequest(&x.RequestContext)
		if want == "" {
			require.NoError(t, err)
		} else {
			var denied *HTTPError
			require.ErrorAs(t, err, &denied)
			require.Equal(t, "rate_limit_exceeded", denied.Code)
			require.NotEmpty(t, denied.Header.Get("Retry-After"))
			require.Equal(t, want, denied.Header.Get("Retry-After"))
		}
		x.complete(nil)
		require.Empty(t, p.admission.inflight)
	}
	m.ExpectQuery("WITH sec").WithArgs(key.ID, 10, 1).WillReturnRows(sqlmock.NewRows([]string{"retry"}).AddRow(29))
	try("29")
	m.ExpectQuery("WITH sec").WillReturnError(errors.New("database unavailable"))
	try("")
	require.Equal(t, 1, p.admission.rates[key.ID].minute.hits)
	require.True(t, p.admission.global.until.Load() > time.Now().UnixNano())
	_, available := p.admission.global.hit(context.Background(), &key)
	require.False(t, available)
	p.admission.global.until.Store(0)
	m.ExpectQuery("WITH sec").WillReturnRows(sqlmock.NewRows([]string{"retry"}).AddRow(0))
	try("")
	require.NoError(t, m.ExpectationsWereMet())
}

func TestDirectStreamAdmissionAndMetrics(t *testing.T) {
	start, release := make(chan struct{}), make(chan struct{})
	pod := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, answerFrame)
		w.(http.Flusher).Flush()
		close(start)
		select {
		case <-release:
		case <-r.Context().Done():
		}
		// End before the usage frame; charge the interrupted stream estimate.
	}))
	defer pod.Close()
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()
	app := appFor(t, Front, "")
	directTestKey(t, app)
	k := *app.Store.Config().LookupAPIKey("client")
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
	go func() { done <- invoke("client") }()
	select {
	case <-start:
	case <-time.After(3 * time.Second):
		t.Fatal("no upstream request")
	}
	require.Equal(t, 401, invoke("unknown").Code)
	require.Contains(t, invoke("client").Body.String(), "concurrency_exceeded")
	text := scrape()
	require.Regexp(t, `neutree_route_inflight\{[^\n]*\} 1\n`, text)
	require.Regexp(t, `neutree_route_inflight_limit\{[^\n]*\} 2\n`, text)
	require.Regexp(t, `neutree_route_compiled_targets\{[^\n]*\} 2\n`, text)
	close(release)
	require.Equal(t, 200, (<-done).Code)
	require.EqualValues(t, 0, app.Store.Balances()[b].Load())
	for range 2 {
		require.Contains(t, invoke("client").Body.String(), "quota_exceeded")
	}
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
