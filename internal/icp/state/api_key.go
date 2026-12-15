package state

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"slices"
	"strings"

	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/internal/icp/event"
)

const (
	APIKeyUpsert event.Kind = "apikey.upsert" //nolint:gosec // event kind
	APIKeyDelete event.Kind = "apikey.delete"
)

type AllowedModel = v1.AllowedModel
type TokenQuota = v1.ApiKeyTokenQuota

// APIKey is the data-plane projection. AllowedModels deliberately has no
// omitempty: null grants unrestricted model access, while [] grants none.
type APIKey struct {
	ID             string         `json:"id"`
	SecretHash     string         `json:"secret_hash"`
	OwnerID        string         `json:"owner_id"`
	Workspace      string         `json:"workspace"`
	CanInvoke      bool           `json:"can_invoke"`
	Disabled       bool           `json:"disabled,omitempty"`
	AllowedModels  []AllowedModel `json:"allowed_models"`
	DeniedModels   []string       `json:"denied_models,omitempty"`
	Concurrency    int            `json:"concurrency,omitempty"`
	RPS            int            `json:"rps,omitempty"`
	RPM            int            `json:"rpm,omitempty"`
	TokenQuota     *TokenQuota    `json:"token_quota,omitempty"`
	GroupTokenPool bool           `json:"group_token_pool,omitempty"`
}

// PermitsModel applies deny rules before the endpoint-scoped allowlist.
func (key *APIKey) PermitsModel(route Route, model string) bool {
	if model != "" && slices.Contains(key.DeniedModels, model) {
		return false
	}

	return key.AllowedModels == nil || model != "" && slices.ContainsFunc(key.AllowedModels, func(rule AllowedModel) bool {
		return rule.Model == model && (rule.Type == "" || rule.Type == route.EndpointType) && (rule.EndpointName == "" || rule.EndpointName == route.EndpointName)
	})
}

func HashSecret(secret string) string {
	h := sha256.Sum256([]byte(secret))
	return hex.EncodeToString(h[:])
}

func (k APIKey) ValidFor(id string) bool {
	if id == "" || k.ID != id || len(k.SecretHash) != sha256.Size*2 || strings.ToLower(k.SecretHash) != k.SecretHash {
		return false
	}

	_, err := hex.DecodeString(k.SecretHash)

	return err == nil
}

func APIKeyUpsertEvent(id string, k APIKey) event.Event {
	return event.Event{Kind: APIKeyUpsert, Key: id, Value: k}
}
func APIKeyDeleteEvent(id string) event.Event {
	return event.Event{Kind: APIKeyDelete, Key: id}
}

func (c *ConfigSnapshot) indexKeys() error {
	c.byHash = make(map[string]*APIKey, len(c.APIKeys))
	for id, k := range c.APIKeys {
		if !k.ValidFor(id) || c.byHash[k.SecretHash] != nil {
			return errors.New("invalid or duplicate API key credential")
		}

		k.AllowedModels = slices.Clone(k.AllowedModels)
		k.DeniedModels = slices.Clone(k.DeniedModels)
		c.APIKeys[id] = k
		c.byHash[k.SecretHash] = &k
	}

	return nil
}

// LookupAPIKey returns the immutable policy from this request's snapshot.
func (c *ConfigSnapshot) LookupAPIKey(secret string) *APIKey {
	if secret == "" {
		return nil
	}

	return c.byHash[HashSecret(secret)]
}
