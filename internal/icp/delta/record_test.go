package delta

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/neutree-ai/neutree/internal/icp/event"
	"github.com/neutree-ai/neutree/internal/icp/state"
)

func TestRecordRoundTrip(t *testing.T) {
	for _, e := range []event.Event{
		state.RouteUpsertEvent("ee", state.Route{ModelProtocols: map[string][]string{"model": {"openai.responses", "openai.chat"}}}),
		state.RouteDeleteEvent("ee"),
		state.APIKeyUpsertEvent("k", state.APIKey{ID: "k", SecretHash: state.HashSecret("secret"), AllowedModels: []state.AllowedModel{}}),
		state.APIKeyDeleteEvent("k"),
	} {
		r, err := FromEvent(e)
		require.NoError(t, err)
		r.Rev = 51 // assigned by the database
		got, err := r.Event()
		require.NoError(t, err)
		e.Rev = r.Rev
		require.Equal(t, e, got)
	}
}

func TestInvalidRecord(t *testing.T) {
	for _, e := range []event.Event{
		state.ConfigReplaceEvent(state.ConfigSnapshot{}),
		state.APIKeyUpsertEvent("k", state.APIKey{ID: "k", SecretHash: "unhashed"}),
	} {
		_, err := FromEvent(e)
		require.Error(t, err)
	}
	for _, r := range []Record{
		{Resource: "route", Op: "unknown"},
		{Resource: "route", Op: "upsert", Payload: []byte("null")},
	} {
		_, err := r.Event()
		require.Error(t, err)
	}
}
