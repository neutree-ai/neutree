package dbtest

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/neutree-ai/neutree/internal/gatewaypolicy"
	"github.com/neutree-ai/neutree/internal/icp/event"
	"github.com/neutree-ai/neutree/internal/icp/source"
	"github.com/neutree-ai/neutree/internal/icp/state"
	"github.com/neutree-ai/neutree/pkg/storage"
)

func TestPostgresConfigSync(t *testing.T) {
	db := GetTestDB(t)
	var allowed bool
	require.NoError(t, db.QueryRow(`SELECT
		has_table_privilege('neutree_gateway_reader','neutree_gateway.config_entries','INSERT,UPDATE,DELETE')
		OR has_schema_privilege('neutree_gateway_reader','api','USAGE')
		OR has_function_privilege('neutree_gateway_reader','api.upsert_gateway_config_entry(text,text,jsonb)','EXECUTE')
		OR has_function_privilege('neutree_gateway_reader','api.delete_gateway_config_entry(text,text)','EXECUTE')
		OR has_table_privilege('neutree_gateway_reader','neutree_gateway.rate_limit_counters','SELECT')
		OR has_table_privilege('kong_admin','neutree_gateway.config_entries','SELECT,INSERT,UPDATE,DELETE')
		OR has_table_privilege('anonymous','neutree_gateway.config_entries','SELECT')
		OR has_table_privilege('api_user','neutree_gateway.config_entries','SELECT')`).Scan(&allowed))
	require.False(t, allowed)
	require.NoError(t, db.QueryRow(`SELECT
		has_table_privilege('anonymous','api.gateway_policies','SELECT,INSERT,UPDATE,DELETE')
		OR has_table_privilege('api_user','api.gateway_policies','SELECT,INSERT,UPDATE,DELETE')
		OR has_table_privilege('neutree_gateway_reader','api.gateway_policies','SELECT,INSERT,UPDATE,DELETE')
		OR has_function_privilege('anonymous','api.upsert_gateway_policy(text,text,text,text,text,jsonb,jsonb)','EXECUTE')
		OR has_function_privilege('anonymous','api.reconcile_gateway_policy(text,text,text,text,text,jsonb,jsonb)','EXECUTE')
		OR has_function_privilege('anonymous','api.delete_gateway_policy(text,text,text,text,text)','EXECUTE')
		OR has_function_privilege('anonymous','api.delete_workspace_gateway_policies(text)','EXECUTE')
		OR has_function_privilege('api_user','api.upsert_gateway_policy(text,text,text,text,text,jsonb,jsonb)','EXECUTE')
		OR has_function_privilege('api_user','api.reconcile_gateway_policy(text,text,text,text,text,jsonb,jsonb)','EXECUTE')
		OR has_function_privilege('api_user','api.delete_gateway_policy(text,text,text,text,text)','EXECUTE')
		OR has_function_privilege('api_user','api.delete_workspace_gateway_policies(text)','EXECUTE')
		OR has_function_privilege('neutree_gateway_reader','api.upsert_gateway_policy(text,text,text,text,text,jsonb,jsonb)','EXECUTE')
		OR has_function_privilege('neutree_gateway_reader','api.reconcile_gateway_policy(text,text,text,text,text,jsonb,jsonb)','EXECUTE')
		OR has_function_privilege('neutree_gateway_reader','api.delete_gateway_policy(text,text,text,text,text)','EXECUTE')
		OR has_function_privilege('neutree_gateway_reader','api.delete_workspace_gateway_policies(text)','EXECUTE')`).Scan(&allowed))
	require.False(t, allowed)
	var readerCanSelect bool
	require.NoError(t, db.QueryRow(`SELECT has_table_privilege('neutree_gateway_reader','neutree_gateway.config_entries','SELECT')`).Scan(&readerCanSelect))
	require.True(t, readerCanSelect)

	writer := NewTestStorage(t)
	const key = "/workspace/ws/endpoint/config-sync"
	upsert := func(payload any) error {
		return writer.CallDatabaseFunction("upsert_gateway_config_entry", map[string]any{
			"p_resource": "route", "p_key": key, "p_payload": payload,
		}, nil)
	}
	remove := func(id string) error {
		return writer.CallDatabaseFunction("delete_gateway_config_entry", map[string]any{
			"p_resource": "route", "p_key": id,
		}, nil)
	}
	t.Cleanup(func() { require.NoError(t, remove(key)) })

	token, err := storage.CreateGatewayReaderToken(TestJWTSecret)
	require.NoError(t, err)
	tokenFile := filepath.Join(t.TempDir(), "reader.jwt")
	require.NoError(t, os.WriteFile(tokenFile, []byte(*token), 0600))
	src := source.PostgRESTConfigSource{
		URL: GetPostgRESTURL(), TokenFile: tokenFile,
		PollInterval: 20 * time.Millisecond,
	}
	var store state.Store
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		done <- src.Run(ctx, func(_ context.Context, e event.Event) error { return store.Apply(e) })
	}()
	t.Cleanup(func() { cancel(); require.ErrorIs(t, <-done, context.Canceled) })

	waitFor := func(want *state.Route) {
		t.Helper()
		require.Eventually(t, func() bool {
			cfg := store.Config()
			if cfg == nil {
				return false
			}
			got, ok := cfg.Routes[key]
			if want == nil {
				return !ok
			}
			return ok && reflect.DeepEqual(got, *want)
		}, 5*time.Second, 10*time.Millisecond)
	}
	waitFor(nil)
	for _, id := range []string{"openai.chat", "anthropic.messages"} {
		route := state.Route{SupportedProtocols: []string{id}}
		require.NoError(t, upsert(route))
		waitFor(&route)
	}
	require.Error(t, upsert(nil))
	require.Error(t, upsert([]string{"invalid"}))
	require.ErrorContains(t, remove(""), "22023")
	var protocol string
	require.NoError(t, db.QueryRow(`SELECT payload #>> '{supported_protocols,0}'
 FROM neutree_gateway.config_entries WHERE resource='route' AND key=$1`, key).Scan(&protocol))
	require.Equal(t, "anthropic.messages", protocol)

	before := store.Config()
	require.Never(t, func() bool { return store.Config() != before }, 5*src.PollInterval, 10*time.Millisecond)
	require.NoError(t, remove(key))
	waitFor(nil)
}

func TestGatewayPolicyProjection(t *testing.T) {
	db := GetTestDB(t)
	writer := NewTestStorage(t)
	scope := gatewaypolicy.Scope{ScopeType: gatewaypolicy.Workspace, Workspace: "projection-test"}
	t.Cleanup(func() { require.NoError(t, scope.Delete(writer)) })
	chain := func(id string) state.PolicyChain {
		return state.PolicyChain{Request: []state.PolicyItem{{ID: id, URL: "https://policy.example"}}}
	}
	params := scope.Params()
	params["p_chain"] = chain("intent")
	params["p_compiled_chain"] = chain("compiled")
	require.NoError(t, writer.CallDatabaseFunction("upsert_gateway_policy", params, nil))

	read := func() string {
		t.Helper()
		var id string
		require.NoError(t, db.QueryRow(`SELECT payload #>> '{request,0,id}' FROM neutree_gateway.config_entries
 WHERE resource='policy' AND key=$1`, scope.Key()).Scan(&id))
		return id
	}
	require.Equal(t, "compiled", read())
	// A failed projection must roll back the new intent as well.
	params["p_chain"] = chain("replacement")
	params["p_compiled_chain"] = nil
	require.Error(t, writer.CallDatabaseFunction("upsert_gateway_policy", params, nil))
	require.Equal(t, "compiled", read())

	reconcile := func(expected string) bool {
		t.Helper()
		params := scope.Params()
		params["p_expected_chain"] = chain(expected)
		params["p_compiled_chain"] = chain("recompiled")
		var applied bool
		require.NoError(t, writer.CallDatabaseFunction("reconcile_gateway_policy", params, &applied))
		return applied
	}
	require.False(t, reconcile("stale"))
	require.Equal(t, "compiled", read())
	require.True(t, reconcile("intent"))
	require.Equal(t, "recompiled", read())
	require.NoError(t, scope.Delete(writer))
	require.NoError(t, scope.Delete(writer))
	require.False(t, reconcile("intent"))
	var exists bool
	require.NoError(t, db.QueryRow(`SELECT EXISTS(SELECT FROM neutree_gateway.config_entries WHERE resource='policy' AND key=$1)`, scope.Key()).Scan(&exists))
	require.False(t, exists)
}

func TestGatewayPolicyWorkspacePurge(t *testing.T) {
	db := GetTestDB(t)
	writer := NewTestStorage(t)
	chain := func(id string) state.PolicyChain {
		return state.PolicyChain{Request: []state.PolicyItem{{ID: id, URL: "https://policy.example"}}}
	}
	workspace := "purge-policy-test"
	other := gatewaypolicy.Scope{ScopeType: gatewaypolicy.Workspace, Workspace: "purge-policy-other"}
	cleanupOther := func() { require.NoError(t, other.Delete(writer)) }
	t.Cleanup(cleanupOther)

	for _, scope := range []gatewaypolicy.Scope{
		{ScopeType: gatewaypolicy.Workspace, Workspace: workspace},
		{ScopeType: gatewaypolicy.Route, Workspace: workspace, TargetKind: gatewaypolicy.ExternalEndpoint, TargetName: "chat"},
		other,
	} {
		params := scope.Params()
		params["p_chain"] = chain(scope.Key())
		params["p_compiled_chain"] = chain(scope.Key())
		require.NoError(t, writer.CallDatabaseFunction("upsert_gateway_policy", params, nil))
	}

	require.NoError(t, writer.CallDatabaseFunction("delete_workspace_gateway_policies", map[string]any{"p_workspace": workspace}, nil))
	var remaining int
	require.NoError(t, db.QueryRow(`SELECT count(*) FROM api.gateway_policies WHERE workspace=$1`, workspace).Scan(&remaining))
	require.Zero(t, remaining)
	require.NoError(t, db.QueryRow(`SELECT count(*) FROM neutree_gateway.config_entries WHERE resource='policy' AND (key='workspace:'||$1 OR starts_with(key, 'route:/workspace/'||$1||'/'))`, workspace).Scan(&remaining))
	require.Zero(t, remaining)
	var otherRemaining int
	require.NoError(t, db.QueryRow(`SELECT count(*) FROM api.gateway_policies WHERE workspace=$1`, other.Workspace).Scan(&otherRemaining))
	require.Equal(t, 1, otherRemaining)
}
