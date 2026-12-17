package gateway

import (
	"context"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"

	"github.com/neutree-ai/neutree/internal/icp/event"
	"github.com/neutree-ai/neutree/internal/icp/state"
)

func TestDeltaWriterSerializesThroughCommit(t *testing.T) {
	for _, tc := range []struct {
		name  string
		batch int
		fail  bool
	}{
		{"single", 1, false}, {"batch", 2, false}, {"lock failure", 1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, m, err := sqlmock.New()
			require.NoError(t, err)
			defer db.Close()
			m.ExpectBegin()
			lock := m.ExpectExec(`pg_advisory_xact_lock\(hashtext\(\$1\)\)`).WithArgs("neutree_icp_delta")
			events := []event.Event{state.RouteDeleteEvent("a"), state.RouteDeleteEvent("b")}
			if tc.fail {
				lock.WillReturnError(context.Canceled)
				m.ExpectRollback()
			} else {
				lock.WillReturnResult(sqlmock.NewResult(0, 1))
				for i := 0; i < tc.batch; i++ {
					m.ExpectQuery("INSERT INTO neutree_gateway.config_deltas").
						WillReturnRows(sqlmock.NewRows([]string{"rev", "notify"}).AddRow(i+1, nil))
				}
				m.ExpectCommit()
			}

			rev, err := (&PGDeltaWriter{db}).Append(context.Background(), events[:tc.batch])
			if tc.fail {
				require.ErrorIs(t, err, context.Canceled)
			} else {
				require.NoError(t, err)
				require.EqualValues(t, tc.batch, rev)
			}
			require.NoError(t, m.ExpectationsWereMet())
		})
	}
}
