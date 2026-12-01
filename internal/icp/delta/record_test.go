package delta

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/neutree-ai/neutree/internal/icp/event"
	"github.com/neutree-ai/neutree/internal/icp/state"
)

func TestRecordRoundTrip(t *testing.T) {
	for _, e := range []event.Event{
		state.RouteUpsertEvent("ee", state.Route{ModelProtocols: map[string]string{"model": "openai.responses"}}),
		state.RouteDeleteEvent("ee"),
		state.APIKeyUpsertEvent("k", state.APIKey{ID: "k", SecretHash: state.HashSecret("secret"), AllowedModels: []state.AllowedModel{}}),
		state.APIKeyDeleteEvent("k"),
		state.QuotaLevelEvent("team", 1<<54+1),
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
		{Lane: event.LaneConfig, Kind: state.QuotaLevel, Value: int64(1)},
		{Lane: event.LaneQuota, Kind: state.QuotaLevel, Value: "1"},
	} {
		_, err := FromEvent(e)
		require.Error(t, err)
	}
	for _, r := range []Record{
		{Lane: "config", Kind: state.QuotaLevel},
		{Lane: "config", Kind: state.RouteUpsert, Payload: []byte("null")},
		{Lane: "quota", Kind: state.QuotaLevel, Payload: []byte(`"many"`)},
	} {
		_, err := r.Event()
		require.Error(t, err)
	}
}
