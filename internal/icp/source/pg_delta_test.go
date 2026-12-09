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
	return sqlmock.NewRows([]string{"rev", "resource", "op", "key", "payload"})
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
			AddRow(4, "route", "delete", "old", nil).
			AddRow(6, "route", "upsert", "new", []byte(`{"routing_logic":"custom"}`)).
			AddRow(8, "apikey", "upsert", "live", payload).
			AddRow(9, "apikey", "delete", "gone", nil)},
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
			src := PGDeltaSource{}
			var store state.Store
			rev, err := src.publishSnapshot(ctx, db, base, time.Hour, func(_ context.Context, e event.Event) error {
				require.Equal(t, tc.rev, e.Rev)
				return store.Apply(e)
			})
			require.NoError(t, err)
			require.Equal(t, tc.rev, rev)
			cfg := store.Config()
			require.Equal(t, base.Kong, cfg.Kong)
			require.Contains(t, cfg.Routes, "static")
			if tc.name == "empty" {
				require.Contains(t, cfg.Routes, "old")
				return
			}
			require.Nil(t, cfg.LookupAPIKey("old"))
			require.NotNil(t, cfg.LookupAPIKey("rotated"))
			require.NotNil(t, cfg.LookupAPIKey("rotated").AllowedModels)
			require.NotContains(t, cfg.Routes, "old")
			require.Equal(t, "custom", cfg.Routes["new"].RoutingLogic)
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
		page.AddRow(i, "route", "delete", "team", nil)
		want = append(want, i)
	}
	page.AddRow(deltaPageSize, "route", "unknown", "bad", nil)
	mock.ExpectQuery("WHERE rev").WithArgs(0, deltaPageSize).WillReturnRows(page)

	const next = int64(deltaPageSize + 1)
	disconnected := errors.New("connection lost reading page")
	mock.ExpectQuery("WHERE rev").WithArgs(deltaPageSize, deltaPageSize).WillReturnRows(deltaRows().
		AddRow(next, "route", "delete", "team", nil).
		AddRow(next+1, "route", "delete", "team", nil).RowError(1, disconnected))
	require.ErrorIs(t, catchUp(ctx, db, &rev, emit), disconnected)
	require.Equal(t, next, rev)

	mock.ExpectQuery("WHERE rev").WithArgs(next, deltaPageSize).WillReturnRows(deltaRows().
		AddRow(next+1, "route", "delete", "team", nil))
	require.NoError(t, catchUp(ctx, db, &rev, emit))
	require.Equal(t, next+1, rev)
	require.Equal(t, append(want, next, next+1), delivered)
}
