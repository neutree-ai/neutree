package source

import (
	"context"
	"database/sql"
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
	for _, tc := range []struct {
		name string
		rev  int64
		rows *sqlmock.Rows
	}{
		{"empty", 0, deltaRows()},
		{"folded", 6, deltaRows().
			AddRow(2, "policy", "upsert", "global", []byte(`{"request":[{"id":"iam","url":"https://iam.example"}]}`)).
			AddRow(4, "route", "delete", "old", nil).
			AddRow(6, "route", "upsert", "new", []byte(`{"supported_protocols":["openai.chat"]}`))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, mock := deltaDB(t)
			mock.ExpectBegin()
			mock.ExpectQuery("SELECT COALESCE").WillReturnRows(sqlmock.NewRows([]string{"max"}).AddRow(tc.rev))
			mock.ExpectQuery("SELECT DISTINCT ON").WillReturnRows(tc.rows)
			mock.ExpectCommit()

			base := state.ConfigSnapshot{Kong: "http://base:8000", Routes: map[string]state.Route{"old": {}, "static": {}}}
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
			require.Equal(t, "iam", cfg.Policies["global"].Request[0].ID)
			require.NotContains(t, cfg.Routes, "old")
			require.Equal(t, []string{"openai.chat"}, cfg.Routes["new"].SupportedProtocols)
		})
	}
}

func TestPublishSnapshotSkipsUnknownAndInvalidRoutes(t *testing.T) {
	db, mock := deltaDB(t)
	mock.ExpectBegin()
	mock.ExpectQuery("SELECT COALESCE").WillReturnRows(sqlmock.NewRows([]string{"max"}).AddRow(3))
	mock.ExpectQuery("SELECT DISTINCT ON").WillReturnRows(deltaRows().
		AddRow(1, "route", "upsert", "static", []byte(`{"supported_protocols": [}`)).
		AddRow(2, "policy", "upsert", "static", []byte(`{"ignored": true}`)).
		AddRow(3, "route", "upsert", "healthy", []byte(`{"supported_protocols":["openai.chat"]}`)))
	mock.ExpectCommit()

	base := state.ConfigSnapshot{Kong: "http://base:8000", Routes: map[string]state.Route{"static": {}}}
	src := PGDeltaSource{}
	var snapshot event.Event
	rev, err := src.publishSnapshot(context.Background(), db, base, time.Hour, func(_ context.Context, e event.Event) error {
		snapshot = e
		return nil
	})
	require.NoError(t, err)
	require.Equal(t, int64(3), rev)
	var store state.Store
	require.NoError(t, store.Apply(snapshot))
	require.NotContains(t, store.Config().Routes, "static")
	require.Contains(t, store.Config().Routes, "healthy")
}

func TestPublishSnapshotReturnsEmitErrorWithoutRetry(t *testing.T) {
	db, mock := deltaDB(t)
	mock.ExpectBegin()
	mock.ExpectQuery("SELECT COALESCE").WillReturnRows(sqlmock.NewRows([]string{"max"}).AddRow(0))
	mock.ExpectQuery("SELECT DISTINCT ON").WillReturnRows(deltaRows())
	mock.ExpectCommit()

	want := errors.New("emit failed")
	src := PGDeltaSource{}
	_, err := src.publishSnapshot(context.Background(), db, state.ConfigSnapshot{Kong: "http://base:8000"}, time.Hour, func(context.Context, event.Event) error {
		return want
	})
	require.ErrorIs(t, err, want)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestCatchUpSkipsInvalidAndResumesAfterReadError(t *testing.T) {
	db, mock := deltaDB(t)
	ctx := context.Background()
	var rev int64
	var src PGDeltaSource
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
	require.ErrorIs(t, src.catchUp(ctx, db, &rev, emit), disconnected)
	require.Equal(t, next, rev)

	mock.ExpectQuery("WHERE rev").WithArgs(next, deltaPageSize).WillReturnRows(deltaRows().
		AddRow(next+1, "route", "delete", "team", nil))
	require.NoError(t, src.catchUp(ctx, db, &rev, emit))
	require.Equal(t, next+1, rev)
	require.Equal(t, append(want, next, next+1), delivered)
}

func TestEmitPageCountsInvalidPolicyOnly(t *testing.T) {
	for _, resource := range []string{"policy", "route"} {
		t.Run(resource, func(t *testing.T) {
			db, mock := deltaDB(t)
			// Valid JSONB, but an array cannot decode into a policy chain or route.
			mock.ExpectQuery("WHERE rev").WithArgs(0, deltaPageSize).WillReturnRows(deltaRows().
				AddRow(1, resource, "upsert", "global", []byte("[]")).
				AddRow(2, "policy", "delete", "global", nil))

			var rejected int
			src := PGDeltaSource{OnReject: func() { rejected++ }}
			var rev int64
			var delivered []int64
			err := src.catchUp(context.Background(), db, &rev, func(_ context.Context, e event.Event) error {
				delivered = append(delivered, e.Rev)
				return nil
			})
			require.NoError(t, err)
			require.Equal(t, []int64{2}, delivered)
			require.Equal(t, int64(2), rev)
			if resource == "policy" {
				require.Equal(t, 1, rejected)
			} else {
				require.Zero(t, rejected)
			}
		})
	}
}
