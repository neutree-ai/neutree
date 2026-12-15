package gateway

import (
	"fmt"

	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/internal/icp/event"
	"github.com/neutree-ai/neutree/internal/icp/state"
	"github.com/neutree-ai/neutree/pkg/storage"
)

// An inactive owner publishes a tombstone. A lookup error leaves the last policy intact.
func compileAPIKey(store storage.Storage, apiKey *v1.ApiKey) (*state.APIKey, error) {
	if apiKey == nil || apiKey.ID == "" {
		return nil, fmt.Errorf("api key id is required")
	}

	active, err := store.ApiKeyOwnerActive(apiKey.ID)
	if err != nil {
		return nil, fmt.Errorf("check owner of api key %s: %w", apiKey.ID, err)
	}

	if !active {
		return nil, nil
	}

	if apiKey.Status == nil || apiKey.Status.SkValue == "" {
		return nil, fmt.Errorf("api key status.sk_value is required")
	}

	rules, err := effectiveModelRules(store, apiKey)
	if err != nil {
		return nil, err
	}

	policy := &state.APIKey{ID: apiKey.ID, Workspace: apiKey.GetWorkspace(), OwnerID: apiKey.OwnerID(), SecretHash: state.HashSecret(apiKey.Status.SkValue),
		AllowedModels: rules.Allowed, DeniedModels: rules.Denied, GroupTokenPool: rules.GroupTokenPool}
	if policy.Workspace != "" && policy.OwnerID != "" {
		policy.CanInvoke, err = hasGatewayPermission(store, policy.OwnerID, policy.Workspace, permissionModelInvoke)
		if err != nil {
			return nil, err
		}
	}

	if apiKey.Spec != nil && apiKey.Spec.Limits != nil {
		l := apiKey.Spec.Limits
		policy.Disabled, policy.Concurrency, policy.RPS, policy.RPM, policy.TokenQuota = l.Disabled, l.Concurrency, l.RPS, l.RPM, l.TokenQuota
	}

	return policy, nil
}

func publishAPIKey(writer DeltaWriter, id string, policy *state.APIKey) error {
	if writer == nil {
		return nil
	}

	e := state.APIKeyDeleteEvent(id)
	if policy != nil {
		e = state.APIKeyUpsertEvent(id, *policy)
	}

	return appendDeltas(writer, []event.Event{e})
}
