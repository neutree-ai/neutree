package dbtest

import (
	"context"
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/neutree-ai/neutree/internal/icp/event"
	"github.com/neutree-ai/neutree/internal/icp/source"
	"github.com/neutree-ai/neutree/internal/icp/state"
)

func TestPostgresConfigSync(t *testing.T) {
	db := GetTestDB(t)
	var writable bool
	require.NoError(t, db.QueryRow(`SELECT has_table_privilege('kong_admin',
 'neutree_gateway.config_entries', 'INSERT,UPDATE,DELETE')`).Scan(&writable))
	require.False(t, writable)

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

	src := source.PGConfigSource{
		DSN: fmt.Sprintf("host=%s port=%s dbname=%s user=kong_admin password=kong_admin_password sslmode=disable",
			getEnvOrDefault("POSTGRES_HOST", "localhost"), getEnvOrDefault("POSTGRES_PORT", "5432"), getEnvOrDefault("POSTGRES_DB", "neutree_test")),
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
