package source

import (
	"errors"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"

	"github.com/neutree-ai/neutree/internal/icp/state"
)

func TestConfigSnapshot(t *testing.T) {
	const good = `{"supported_protocols":["anthropic.messages"]}`
	const invalid = `{"model_defaults":{"m":{"stream":true}}}`
	const policy = `{"request":[{"id":"guard","url":"https://guard.example"}]}`
	const bad = `{"request":[{"id":"guard","url":"invalid","credential":"private"}]}`
	live := configKey{"route", "live"}
	guard := configKey{"policy", "global"}
	rejected := 0
	src := PGConfigSource{OnReject: func() { rejected++ }}
	raw := map[configKey]string{live: good, guard: bad, {"route", "removed"}: good}
	first := src.snapshot("", raw, nil, state.ConfigSnapshot{})
	require.Empty(t, first.Policies)
	require.Equal(t, 1, rejected)

	changed := map[configKey]string{live: invalid, guard: bad, {"route", "new"}: good}
	next := src.snapshot("", changed, raw, first)
	require.Equal(t, 1, rejected)
	require.NotContains(t, next.Routes, "removed")
	for _, key := range []string{"live", "new"} {
		require.Equal(t, []string{"anthropic.messages"}, next.Routes[key].SupportedProtocols)
	}

	fixed := map[configKey]string{guard: policy}
	restored := src.snapshot("", fixed, changed, next)
	require.Len(t, restored.Policies["global"].Request, 1)
	kept := src.snapshot("", raw, fixed, restored)
	require.Equal(t, 2, rejected)
	require.Equal(t, restored.Policies, kept.Policies)
	require.Empty(t, src.snapshot("", nil, raw, kept).Policies)
}

func TestIncompleteRouteRead(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer db.Close()
	interrupted := errors.New("interrupted")
	rows := sqlmock.NewRows([]string{"resource", "key", "payload"}).AddRow("route", "a", "{}").AddRow("route", "b", "{}").RowError(1, interrupted)
	mock.ExpectQuery("SELECT").WillReturnRows(rows)
	_, err = readEntries(t.Context(), db)
	require.ErrorIs(t, err, interrupted)
}

func TestPGConfigRejectsStaticEntries(t *testing.T) {
	for _, cfg := range []state.ConfigSnapshot{
		{Routes: map[string]state.Route{"static": {}}},
		{Policies: map[string]state.PolicyChain{"global": {}}},
	} {
		src := PGConfigSource{Base: StaticConfigSource{Config: cfg}}
		require.ErrorContains(t, src.Run(t.Context(), nil), "cannot be combined")
	}
}
