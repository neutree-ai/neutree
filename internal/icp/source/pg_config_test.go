package source

import (
	"errors"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"

	"github.com/neutree-ai/neutree/internal/icp/state"
)

func TestRouteSnapshot(t *testing.T) {
	const good = `{"supported_protocols":["anthropic.messages"]}`
	const invalid = `{"model_defaults":{"m":{"stream":true}}}`
	raw := map[string]string{"new": invalid, "live": good, "removed": good}
	first := routeSnapshot("", raw, nil, state.ConfigSnapshot{})
	require.NotContains(t, first.Routes, "new")
	changed := map[string]string{"live": invalid, "new": good}
	next := routeSnapshot("", changed, raw, first)
	require.NotContains(t, next.Routes, "removed")
	for _, key := range []string{"live", "new"} {
		require.Equal(t, []string{"anthropic.messages"}, next.Routes[key].SupportedProtocols)
	}
}

func TestIncompleteRouteRead(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer db.Close()
	interrupted := errors.New("interrupted")
	rows := sqlmock.NewRows([]string{"key", "payload"}).AddRow("a", "{}").AddRow("b", "{}").RowError(1, interrupted)
	mock.ExpectQuery("SELECT").WillReturnRows(rows)
	_, err = readRoutes(t.Context(), db)
	require.ErrorIs(t, err, interrupted)
}

func TestPGConfigRejectsStaticRoutes(t *testing.T) {
	src := PGConfigSource{Base: StaticConfigSource{Config: state.ConfigSnapshot{Routes: map[string]state.Route{"static": {}}}}}
	require.ErrorContains(t, src.Run(t.Context(), nil), "static routes")
}
