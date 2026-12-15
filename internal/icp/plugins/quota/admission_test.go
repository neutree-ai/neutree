package quota

import (
	"context"
	"errors"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/neutree-ai/neutree/internal/icp/protocol"
	"github.com/neutree-ai/neutree/internal/icp/proxy"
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
	plugin := New(&store, nil)
	check := func(k state.APIKey, m, ep string, usage int64, want string) {
		t.Helper()
		cfg := state.ConfigSnapshot{Routes: map[string]state.Route{"route": {EndpointType: "external", EndpointName: ep}}}
		rc := proxy.RequestContext{Config: &cfg, RouteKey: "route", Model: m, Consumer: k.ID, APIKey: &k, Status: 200, Usage: &protocol.Usage{Total: usage}}
		p := plugin.Tokens()(&rc).(*tokens)
		err := p.OnRequest(&rc)
		if want != "" {
			var denied *proxy.HTTPError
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
	key := state.APIKey{ID: "k", RPS: 10, RPM: 1}
	var store state.Store
	p := New(&store, db)
	try := func(want string) {
		t.Helper()
		rc := &proxy.RequestContext{Request: httptest.NewRequest("GET", "/", nil), APIKey: &key}
		err := p.Admission()(rc).(proxy.IngressHook).OnIngress(rc)
		if want == "" {
			require.NoError(t, err)
		} else {
			var denied *proxy.HTTPError
			require.ErrorAs(t, err, &denied)
			require.Equal(t, "rate_limit_exceeded", denied.Code)
			require.NotEmpty(t, denied.Header.Get("Retry-After"))
			require.Equal(t, want, denied.Header.Get("Retry-After"))
		}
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
