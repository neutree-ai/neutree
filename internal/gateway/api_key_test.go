package gateway

import (
	"errors"
	"testing"

	"github.com/kong/go-kong/kong"
	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/internal/icp/delta"
	"github.com/neutree-ai/neutree/internal/icp/state"
	storagemocks "github.com/neutree-ai/neutree/pkg/storage/mocks"
	"github.com/stretchr/testify/require"
)

func TestGatewayAPIKeyPublication(t *testing.T) {
	for _, kind := range []string{"icp", "kong"} {
		t.Run(kind, func(t *testing.T) {
			s := storagemocks.NewMockStorage(t)
			w := &recordingDeltas{}
			apiKey := groupPolicyKey(nil)
			apiKey.Spec.Limits = &v1.ApiKeyLimits{Concurrency: 3, RPS: 4, RPM: 5, TokenQuota: &v1.ApiKeyTokenQuota{Period: "daily", Limit: 100}}
			var gw Gateway = &icpGateway{store: s, writer: w}
			if kind == "kong" {
				server, _ := syncOrderServer(t, "", "")
				defer server.Close()
				client, err := kong.NewClient(&server.URL, server.Client())
				require.NoError(t, err)
				gw = &Kong{storage: s, deltas: w, kongClient: client}
			}
			var store state.Store
			require.NoError(t, store.Apply(state.ConfigReplaceEvent(state.ConfigSnapshot{})))
			active := func() {
				expectOwnerActive(s, apiKey.ID, true)
				expectModelRules(s, nil, `{"allowed_models":[],"denied_models":["other"],"group_token_pool":true}`, nil)
				expectPermission(s, apiKey.OwnerID(), apiKey.GetWorkspace(), permissionModelInvoke, false)
				require.NoError(t, gw.SyncAPIKey(apiKey))
				r, err := delta.FromEvent(w.events[len(w.events)-1])
				require.NoError(t, err)
				require.NotContains(t, string(r.Payload), apiKey.Status.SkValue)
				e, err := r.Event()
				require.NoError(t, err)
				require.NoError(t, store.Apply(e))
				policy := store.Config().LookupAPIKey(apiKey.Status.SkValue)
				require.NotNil(t, policy)
				require.NotNil(t, policy.AllowedModels)
				require.True(t, policy.GroupTokenPool)
				require.Equal(t, 5, policy.RPM)
				require.Equal(t, int64(100), policy.TokenQuota.Limit)
			}
			active()
			expectOwnerActive(s, apiKey.ID, false)
			require.NoError(t, gw.SyncAPIKey(apiKey))
			require.NoError(t, store.Apply(w.events[1]))
			require.Nil(t, store.Config().LookupAPIKey(apiKey.Status.SkValue))
			active()
			w.err = errors.New("write failed")
			require.ErrorIs(t, gw.DeleteAPIKey(apiKey), w.err)
			w.err = nil
			require.NoError(t, gw.DeleteAPIKey(apiKey))
			require.NoError(t, store.Apply(w.events[len(w.events)-1]))
			require.Nil(t, store.Config().LookupAPIKey(apiKey.Status.SkValue))
		})
	}
}
