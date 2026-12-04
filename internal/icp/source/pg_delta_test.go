package source

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"

	"github.com/neutree-ai/neutree/internal/icp/event"
	"github.com/neutree-ai/neutree/internal/icp/state"
)

func deltaDB(t *testing.T) (*sql.DB, sqlmock.Sqlmock) {
	t.Helper()
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, mock.ExpectationsWereMet())
		_ = db.Close()
	})
	return db, mock
}

func deltaRows() *sqlmock.Rows {
	return sqlmock.NewRows([]string{"rev", "lane", "kind", "key", "payload"})
}

func TestPublishSnapshot(t *testing.T) {
	key := state.APIKey{ID: "live", SecretHash: state.HashSecret("rotated"), AllowedModels: []state.AllowedModel{}}
	payload, err := json.Marshal(key)
	require.NoError(t, err)
	for _, tc := range []struct {
		name string
		rev  int64
		rows *sqlmock.Rows
	}{
		{"empty", 0, deltaRows()},
		{"folded", 9, deltaRows().
			AddRow(4, "config", "route.delete", "old", nil).
			AddRow(6, "config", "route.upsert", "new", []byte(`{"routing_logic":"custom"}`)).
			AddRow(7, "quota", "quota.level", "team", []byte("42")).
			AddRow(8, "config", "apikey.upsert", "live", payload).
			AddRow(9, "config", "apikey.delete", "gone", nil)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, mock := deltaDB(t)
			mock.ExpectBegin()
			mock.ExpectQuery("SELECT COALESCE").WillReturnRows(sqlmock.NewRows([]string{"max"}).AddRow(tc.rev))
			mock.ExpectQuery("SELECT DISTINCT ON").WillReturnRows(tc.rows)
			mock.ExpectCommit()

			base := state.ConfigSnapshot{Kong: "http://base:8000", Routes: map[string]state.Route{"old": {}, "static": {}}}
			base.APIKeys = map[string]state.APIKey{"gone": {ID: "gone", SecretHash: state.HashSecret("old")}}
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			ready := make(chan struct{})
			src := PGDeltaSource{Ready: ready}
			var store state.Store
			rev, err := src.publishSnapshot(ctx, db, base, time.Hour, func(_ context.Context, e event.Event) error {
				require.Equal(t, tc.rev, e.Rev)
				require.NoError(t, store.Apply(e))
				if tc.name == "empty" {
					cancel() // Shutdown before Ready must stop the transition to catch-up.
				} else {
					close(ready)
				}
				return nil
			})
			cfg := store.Config()
			require.Equal(t, base.Kong, cfg.Kong)
			require.Contains(t, cfg.Routes, "static")
			if tc.name == "empty" {
				require.Contains(t, cfg.Routes, "old")
				require.ErrorIs(t, err, context.Canceled)
				return
			}
			require.Nil(t, cfg.LookupAPIKey("old"))
			require.NotNil(t, cfg.LookupAPIKey("rotated"))
			require.NotNil(t, cfg.LookupAPIKey("rotated").AllowedModels)
			require.NotContains(t, cfg.Routes, "old")
			require.Equal(t, "custom", cfg.Routes["new"].RoutingLogic)
			require.Equal(t, int64(42), store.Balances()[state.QuotaBucket{KeyID: "team"}].Load())
			require.NoError(t, err)
			require.Equal(t, tc.rev, rev)
		})
	}
}

func TestCatchUpSkipsInvalidAndResumesAfterReadError(t *testing.T) {
	db, mock := deltaDB(t)
	ctx := context.Background()
	var rev int64
	var delivered, want []int64
	emit := func(_ context.Context, e event.Event) error {
		delivered = append(delivered, e.Rev)
		return nil
	}
	page := deltaRows()
	for i := int64(1); i < deltaPageSize; i++ {
		page.AddRow(i, "quota", "quota.level", "team", []byte("1"))
		want = append(want, i)
	}
	page.AddRow(deltaPageSize, "config", "unknown", "bad", nil)
	mock.ExpectQuery("WHERE rev").WithArgs(0, deltaPageSize).WillReturnRows(page)

	const next = int64(deltaPageSize + 1)
	disconnected := errors.New("connection lost reading page")
	mock.ExpectQuery("WHERE rev").WithArgs(deltaPageSize, deltaPageSize).WillReturnRows(deltaRows().
		AddRow(next, "quota", "quota.level", "team", []byte("2")).
		AddRow(next+1, "quota", "quota.level", "team", []byte("3")).RowError(1, disconnected))
	require.ErrorIs(t, catchUp(ctx, db, &rev, emit), disconnected)
	require.Equal(t, next, rev)

	mock.ExpectQuery("WHERE rev").WithArgs(next, deltaPageSize).WillReturnRows(deltaRows().
		AddRow(next+1, "quota", "quota.level", "team", []byte("3")))
	require.NoError(t, catchUp(ctx, db, &rev, emit))
	require.Equal(t, next+1, rev)
	require.Equal(t, append(want, next, next+1), delivered)
}
