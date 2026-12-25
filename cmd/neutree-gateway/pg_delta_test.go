package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/lib/pq"
	"github.com/stretchr/testify/require"

	"github.com/neutree-ai/neutree/internal/icp/delta"
	"github.com/neutree-ai/neutree/internal/icp/event"
	"github.com/neutree-ai/neutree/internal/icp/proxy"
	"github.com/neutree-ai/neutree/internal/icp/source"
	"github.com/neutree-ai/neutree/internal/icp/state"
)

// ICP_TEST_PG_URL points to a test cluster with CREATEDB and the service_role
// role used by the migrations. Each invocation owns a fresh database.
func deltaDatabase(t *testing.T) (string, string, *sql.DB) {
	t.Helper()
	migrations, err := filepath.Glob("../../db/migrations/*_gateway_config_deltas.up.sql")
	require.NoError(t, err)
	require.Len(t, migrations, 1)
	raw := os.Getenv("ICP_TEST_PG_URL")
	if raw == "" {
		t.Skip("set ICP_TEST_PG_URL to run PostgreSQL integration tests")
	}
	u, err := url.Parse(raw)
	require.NoError(t, err)
	admin, err := sql.Open("postgres", raw)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, admin.Close()) })
	name := "icp_test_" + uuid.NewString()
	_, err = admin.Exec("CREATE DATABASE " + pq.QuoteIdentifier(name))
	require.NoError(t, err)
	t.Cleanup(func() { _, err := admin.Exec("DROP DATABASE " + pq.QuoteIdentifier(name)); require.NoError(t, err) })
	u.Path = "/" + name
	kongURL := *u
	kongURL.User = url.UserPassword("kong_admin", "kong_admin_password")
	db, err := sql.Open("postgres", u.String())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	_, err = db.Exec("CREATE SCHEMA IF NOT EXISTS api")
	require.NoError(t, err)
	kongMigration, err := os.ReadFile("../../db/migrations/005_kong.up.sql")
	require.NoError(t, err)
	_, err = db.Exec(string(kongMigration))
	require.NoError(t, err)
	migration, err := os.ReadFile(migrations[0])
	require.NoError(t, err)
	_, err = db.Exec(string(migration))
	require.NoError(t, err)
	return u.String(), kongURL.String(), db
}

func startDeltaSource(t *testing.T, s source.PGDeltaSource) (<-chan event.Event, func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	events := make(chan event.Event, 1)
	go func() {
		defer close(done)
		err := s.Run(ctx, func(ctx context.Context, e event.Event) error {
			select {
			case events <- e:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		})
		if ctx.Err() == nil {
			t.Errorf("source stopped: %v", err)
		}
	}()
	stop := func() {
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("source did not stop")
		}
	}
	t.Cleanup(stop)
	return events, stop
}

func receiveDelta(t *testing.T, events <-chan event.Event) event.Event {
	t.Helper()
	select {
	case e := <-events:
		return e
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for a configuration event")
	}
	return event.Event{}
}

func TestPostgresDeltaSync(t *testing.T) {
	_, kongDSN, db := deltaDatabase(t)
	var err error
	src := source.PGDeltaSource{DSN: kongDSN, Base: source.StaticConfigSource{Config: state.ConfigSnapshot{Kong: "http://fallback:8000"}}}
	var canInsert, canDelete bool
	require.NoError(t, db.QueryRow("SELECT has_table_privilege('kong_admin', 'neutree_gateway.config_deltas', 'INSERT'), has_table_privilege('kong_admin', 'neutree_gateway.config_deltas', 'DELETE')").Scan(&canInsert, &canDelete))
	require.False(t, canInsert)
	require.False(t, canDelete)
	src.PollInterval = time.Hour // reconnect must wake the reader without a poll
	events, stop := startDeltaSource(t, src)
	snapshot := receiveDelta(t, events)
	var store state.Store
	require.Equal(t, int64(0), snapshot.Rev)
	require.NoError(t, store.Apply(snapshot))
	require.Equal(t, "http://fallback:8000", store.Config().Kong)
	require.Empty(t, store.Config().Routes)

	appendEvents := func(es ...event.Event) int64 {
		records := make([]map[string]any, 0, len(es))
		for _, e := range es {
			r, err := delta.FromEvent(e)
			require.NoError(t, err)
			item := map[string]any{"resource": r.Resource, "key": r.Key, "op": r.Op}
			if r.Payload != nil {
				item["payload"] = json.RawMessage(r.Payload)
			}
			records = append(records, item)
		}
		payload, marshalErr := json.Marshal(records)
		require.NoError(t, marshalErr)
		var rev int64
		err = db.QueryRow("SELECT api.append_gateway_config_deltas($1::jsonb)", payload).Scan(&rev)
		require.NoError(t, err)
		return rev
	}
	require.Zero(t, appendEvents())
	route := state.Route{SupportedProtocols: []string{"openai.responses", "openai.chat"}}
	batch := []event.Event{state.RouteUpsertEvent("changed", route), state.RouteDeleteEvent("removed")}
	for i := 0; i < 140; i++ {
		batch = append(batch, state.RouteDeleteEvent(strconv.Itoa(i)))
	}
	last := appendEvents(batch...)
	require.Positive(t, last)
	require.Zero(t, appendEvents(batch[0], batch[1], batch[len(batch)-1]))
	var cursor int64
	for _, want := range batch {
		got := receiveDelta(t, events)
		require.Greater(t, got.Rev, cursor)
		cursor = got.Rev
		want.Rev = got.Rev
		require.Equal(t, want, got)
	}
	require.Equal(t, last, cursor)

	// Disconnect just the LISTEN session and commit a change without a notify.
	// Only the reconnected listener can wake the hour-long poll loop.
	var listenerPID int
	require.Eventually(t, func() bool {
		return db.QueryRow(`SELECT pid FROM pg_stat_activity WHERE datname=current_database() AND query ILIKE 'LISTEN %' AND state='idle'`).Scan(&listenerPID) == nil
	}, 5*time.Second, 10*time.Millisecond)
	// Commit a single change and wait for notification-driven delivery.
	rev := appendEvents(state.RouteUpsertEvent("key", route))
	require.Equal(t, rev, receiveDelta(t, events).Rev)
	_, err = db.Exec("SELECT pg_terminate_backend($1)", listenerPID)
	require.NoError(t, err)
	var recovered int64
	err = db.QueryRow(`INSERT INTO neutree_gateway.config_deltas(resource,op,key,payload) VALUES ('route','delete','key',NULL) RETURNING rev`).Scan(&recovered)
	require.NoError(t, err)
	got := receiveDelta(t, events)
	require.Equal(t, recovered, got.Rev)
	require.Equal(t, state.RouteDelete, got.Kind)
	stop()

	// A restart folds the entire latest route over static config, including
	// tombstones. Reapplying the old static defaults would resurrect both.
	cfg := filepath.Join(t.TempDir(), "config.json")
	require.NoError(t, os.WriteFile(cfg, []byte(`{"routes":{"changed":{"routing_logic":"old"},"removed":{},"static":{}}}`), 0600))
	src.PollInterval = 20 * time.Millisecond
	src.Base.File = cfg
	events, _ = startDeltaSource(t, src)
	snap := receiveDelta(t, events)
	require.Equal(t, recovered, snap.Rev)
	require.NoError(t, store.Apply(snap))
	require.NotContains(t, store.Config().Routes, "removed")
	require.Contains(t, store.Config().Routes, "static")
	require.Equal(t, []string{"openai.responses", "openai.chat"}, store.Config().Routes["changed"].SupportedProtocols)
	require.NotContains(t, store.Config().Routes, "key")
	// Direct inserts deliberately omit NOTIFY to exercise periodic reconciliation.
	_, err = db.Exec(`INSERT INTO neutree_gateway.config_deltas(resource,op,key,payload) VALUES ('route','upsert','key','{}')`)
	require.NoError(t, err)
	require.Equal(t, state.RouteUpsert, receiveDelta(t, events).Kind)
}

func TestStaticConfigWithoutPostgres(t *testing.T) {
	opts, err := proxy.ParseOptions([]string{"--kong-url", "http://static:8000"})
	require.NoError(t, err)
	var store state.Store
	err = configSource(opts).Run(context.Background(), func(_ context.Context, e event.Event) error { return store.Apply(e) })
	require.NoError(t, err)
	require.Equal(t, "http://static:8000", store.Config().Kong)
}
