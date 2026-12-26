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
	set := func(payload any) {
		t.Helper()
		require.NoError(t, writer.CallDatabaseFunction("set_gateway_config_entry", map[string]any{
			"p_resource": "route", "p_key": key, "p_payload": payload,
		}, nil))
	}
	t.Cleanup(func() { set(nil) })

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
		set(route)
		waitFor(&route)
	}
	before := store.Config()
	require.Never(t, func() bool { return store.Config() != before }, 5*src.PollInterval, 10*time.Millisecond)
	set(nil)
	waitFor(nil)
}
