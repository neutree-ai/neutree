package gateway

import (
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/kong/go-kong/kong"
	"github.com/pkg/errors"
	"go.openly.dev/pointy"
	"k8s.io/klog/v2"

	v1 "github.com/neutree-ai/neutree/api/v1"
	clusterversion "github.com/neutree-ai/neutree/internal/cluster/version"
	"github.com/neutree-ai/neutree/internal/icp/state"
	"github.com/neutree-ai/neutree/internal/util"
	"github.com/neutree-ai/neutree/internal/utils"
	"github.com/neutree-ai/neutree/pkg/storage"
)

var _ Gateway = &Kong{}

func init() { //nolint:gochecknoinits
	registerGateway("kong", newKong)
	registerGateway("icp", newICP)
}

type closingDeltaWriter interface {
	DeltaWriter
	io.Closer
}

type Kong struct {
	deltas            closingDeltaWriter
	kongClient        *kong.Client
	storage           storage.Storage
	logRemoteWriteUrl string

	proxyUrl string

	quotaAPIURL  string
	serviceToken string
}

func newKong(opts GatewayOptions) (Gateway, error) {
	kongClient, err := kong.NewClient(&opts.AdminUrl, newKongAdminHTTPClient(kongAdminRequestTimeout, kongAdminResponseHeaderTimeout))
	if err != nil {
		return nil, err
	}

	k := &Kong{
		kongClient:        kongClient,
		storage:           opts.Storage,
		logRemoteWriteUrl: opts.LogRemoteWriteUrl,
		proxyUrl:          opts.ProxyUrl,
		quotaAPIURL:       opts.QuotaAPIURL,
		serviceToken:      opts.ServiceToken,
	}

	if opts.PGDSN != "" {
		w, err := NewPGDeltaWriter(opts.PGDSN)
		if err != nil {
			return nil, err
		}

		k.deltas = w
	}

	return k, nil
}

func (k *Kong) Close() error {
	if k.deltas != nil {
		return k.deltas.Close()
	}

	return nil
}

func (k *Kong) Init() error {
	var plugins []*kong.Plugin
	plugins = append(plugins, k.generateKeyAuthenticationPlugin())
	plugins = append(plugins, k.generateRewriteApiKeyHeaderPlugin())
	plugins = append(plugins, k.generateHttpLogPlugin())
	plugins = append(plugins, generateAccessFallbackPlugin())
	plugins = append(plugins, &kong.Plugin{
		Name:         pointy.String("prometheus"),
		InstanceName: pointy.String("neutree-prometheus"),
		Config:       kong.Configuration{"status_code_metrics": false},
	})

	plugins = append(plugins, &kong.Plugin{
		Name:         pointy.String("neutree-metrics"),
		InstanceName: pointy.String("neutree-metrics"),
		Config:       kong.Configuration{},
	})

	for _, plugin := range plugins {
		err := k.syncPlugin(plugin)

		if err != nil {
			return errors.Wrapf(err, "failed to sync plugin %s", *plugin.Name)
		}
	}

	return nil
}

func (k *Kong) SyncAPIKey(apiKey *v1.ApiKey) error {
	if apiKey == nil || apiKey.ID == "" {
		return errors.New("api key id is required")
	}

	if apiKey.Status == nil || apiKey.Status.SkValue == "" {
		return errors.New("api key status.sk_value is required")
	}

	active, err := k.storage.ApiKeyOwnerActive(apiKey.ID)
	if err != nil {
		return errors.Wrapf(err, "failed to check the owner of api key %s", apiKey.ID)
	}

	if !active {
		return k.suspendAPIKey(apiKey)
	}

	// Before any Kong write: without the group rules, the gateway keeps the
	// last config rather than fall back to the key's own (looser) allowlist.
	rules, err := k.effectiveModelRules(apiKey)
	if err != nil {
		return err
	}

	consumer, err := k.kongClient.Consumers.GetByCustomID(context.Background(), &apiKey.ID)
	if err != nil && !isResourceNotFoundError(err) {
		return errors.Wrapf(err, "failed to get consumer by custom id %s", apiKey.ID)
	}

	if isResourceNotFoundError(err) {
		consumer = &kong.Consumer{
			CustomID: &apiKey.ID,
			Tags:     []*string{pointy.String(apiKeyAccessRulesTag)},
		}

		consumer, err = k.kongClient.Consumers.Create(context.Background(), consumer)
		if err != nil {
			return errors.Wrapf(err, "failed to create consumer by custom id %s", apiKey.ID)
		}
	}

	keyAuthList, _, err := k.kongClient.KeyAuths.ListForConsumer(context.Background(), consumer.ID, nil)
	if err != nil {
		return errors.Wrapf(err, "failed to list key auths for consumer %s", *consumer.CustomID)
	}

	for _, keyAuth := range keyAuthList {
		if keyAuth.Key != nil && apiKey.Status != nil && *keyAuth.Key == apiKey.Status.SkValue {
			return k.syncAPIKeyGatewayConfig(consumer.ID, apiKey, rules)
		}
	}

	keyAuth := &kong.KeyAuth{
		Key: &apiKey.Status.SkValue,
	}

	_, err = k.kongClient.KeyAuths.Create(context.Background(), consumer.ID, keyAuth)
	if err != nil {
		return errors.Wrapf(err, "failed to create key auth for consumer %s", *consumer.CustomID)
	}

	return k.syncAPIKeyGatewayConfig(consumer.ID, apiKey, rules)
}

// suspendAPIKey removes the credential and the ACL groups of a key whose owner
// is deactivated. The consumer and its limit plugins stay, so the next sync
// after a reactivation only has to put the credential back.
func (k *Kong) suspendAPIKey(apiKey *v1.ApiKey) error {
	consumer, err := k.kongClient.Consumers.GetByCustomID(context.Background(), &apiKey.ID)
	if err != nil {
		if isResourceNotFoundError(err) {
			return nil
		}

		return errors.Wrapf(err, "failed to get consumer by custom id %s", apiKey.ID)
	}

	keyAuthList, _, err := k.kongClient.KeyAuths.ListForConsumer(context.Background(), consumer.ID, nil)
	if err != nil {
		return errors.Wrapf(err, "failed to list key auths for api key %s", apiKey.ID)
	}

	for _, keyAuth := range keyAuthList {
		if keyAuth.ID == nil {
			continue
		}

		if err := k.kongClient.KeyAuths.Delete(context.Background(), consumer.ID, keyAuth.ID); err != nil {
			return errors.Wrapf(err, "failed to delete key auth of api key %s", apiKey.ID)
		}
	}

	_, toDelete, err := k.diffAPIKeyACLGroups(consumer.ID, apiKey, nil)
	if err != nil {
		return err
	}

	return k.deleteAPIKeyACLGroups(consumer.ID, apiKey, toDelete)
}

func (k *Kong) diffAPIKeyACLGroups(consumerID *string, apiKey *v1.ApiKey, desiredGroups []string) ([]string, []*kong.ACLGroup, error) {
	currentGroups, _, err := k.kongClient.ACLs.ListForConsumer(context.Background(), consumerID, nil)
	if err != nil {
		return nil, nil, errors.Wrapf(err, "failed to list ACL groups for api key %s", apiKey.ID)
	}

	toCreate, toDelete := diffNeutreeACLGroups(currentGroups, desiredGroups)

	return toCreate, toDelete, nil
}

func (k *Kong) addAPIKeyACLGroups(consumerID *string, apiKey *v1.ApiKey, groups []string) error {
	for _, group := range groups {
		_, err := k.kongClient.ACLs.Create(context.Background(), consumerID, &kong.ACLGroup{
			Group: pointy.String(group),
		})
		if err != nil {
			return errors.Wrapf(err, "failed to add ACL group %s to api key %s", group, apiKey.ID)
		}
	}

	return nil
}

func (k *Kong) deleteAPIKeyACLGroups(consumerID *string, apiKey *v1.ApiKey, groups []*kong.ACLGroup) error {
	for _, group := range groups {
		if group.Group == nil {
			continue
		}

		if err := k.kongClient.ACLs.Delete(context.Background(), consumerID, group.Group); err != nil {
			return errors.Wrapf(err, "failed to delete ACL group %s from api key %s", *group.Group, apiKey.ID)
		}
	}

	return nil
}

// syncAPIKeyGatewayConfig reconciles everything we push to the gateway for an
// API key: its ACL groups (authorization) and its limit plugins (quota/access).
// Order: revoke ACL groups, write the limit plugins, then grant ACL groups, so
// no step reaches an endpoint before the key's model rules are in place.
func (k *Kong) syncAPIKeyGatewayConfig(consumerID *string, apiKey *v1.ApiKey, rules modelRules) error {
	desiredGroups, err := k.desiredAPIKeyACLGroups(apiKey)
	if err != nil {
		return err
	}

	toCreate, toDelete, err := k.diffAPIKeyACLGroups(consumerID, apiKey, desiredGroups)
	if err != nil {
		return err
	}

	if err := k.deleteAPIKeyACLGroups(consumerID, apiKey, toDelete); err != nil {
		return err
	}

	if err := k.syncAPIKeyLimitPlugins(consumerID, apiKey, rules); err != nil {
		return err
	}

	return k.addAPIKeyACLGroups(consumerID, apiKey, toCreate)
}

// modelRules is what the group policies of the owner add to a key.
type modelRules struct {
	// Allowed is the allowlist; nil = unrestricted, [] = deny-all.
	Allowed []v1.AllowedModel `json:"allowed_models"`
	// Denied names models refused on any endpoint.
	Denied []string `json:"denied_models"`
	// GroupTokenPool is true when a token pool applies to the owner (one of
	// its groups', or one set on the owner itself), so the key needs the quota
	// plugin even without a quota of its own.
	GroupTokenPool bool `json:"group_token_pool"`
}

// effectiveModelRules is the key's own allowlist narrowed by the group
// policies of its owner, plus the group deny rules.
func (k *Kong) effectiveModelRules(apiKey *v1.ApiKey) (modelRules, error) {
	var own []v1.AllowedModel
	if apiKey.Spec != nil && apiKey.Spec.Limits != nil {
		own = apiKey.Spec.Limits.AllowedModels
	}

	if apiKey.OwnerID() == "" || apiKey.Metadata == nil || apiKey.Metadata.Workspace == "" {
		return modelRules{Allowed: own}, nil
	}

	// The RPC client does not check the HTTP status, and an error body is an
	// object too: require every field so it cannot read as "no rules". A
	// present allowed_models may be null (unrestricted).
	var raw struct {
		Allowed        json.RawMessage `json:"allowed_models"`
		Denied         *[]string       `json:"denied_models"`
		GroupTokenPool *bool           `json:"group_token_pool"`
	}

	// A ServiceAccount's groups are its Team.
	err := k.storage.CallDatabaseFunction("get_api_key_model_rules", map[string]interface{}{
		"p_owner_id":       apiKey.OwnerID(),
		"p_workspace":      apiKey.Metadata.Workspace,
		"p_allowed_models": own,
	}, &raw)
	if err != nil {
		return modelRules{}, errors.Wrapf(err, "failed to get the group policy for api key %s", apiKey.ID)
	}

	if len(raw.Allowed) == 0 || raw.Denied == nil || raw.GroupTokenPool == nil {
		return modelRules{}, errors.Errorf("unexpected model rules for api key %s", apiKey.ID)
	}

	rules := modelRules{Denied: *raw.Denied, GroupTokenPool: *raw.GroupTokenPool}
	if err := json.Unmarshal(raw.Allowed, &rules.Allowed); err != nil {
		return modelRules{}, errors.Wrapf(err, "failed to decode the model rules of api key %s", apiKey.ID)
	}

	return rules, nil
}

// isManagedAPIKeyLimitPlugin reports whether a consumer plugin is one this
// controller manages from api_key.spec.limits (so stale ones can be pruned).
func isManagedAPIKeyLimitPlugin(p *kong.Plugin) bool {
	if p == nil || p.InstanceName == nil {
		return false
	}

	return strings.HasPrefix(*p.InstanceName, "neutree-ai-access-") ||
		strings.HasPrefix(*p.InstanceName, "neutree-ai-quota-")
}

// apiKeyAccessRulesTag marks a consumer that always gets its own
// neutree-ai-access instance. The global fallback instance rejects a consumer
// with this tag, because its own instance is not loaded yet. Consumers created
// before the tag existed lack it, so they are not rejected while their own
// instance is first written. Must match RULES_TAG in the plugin handler.
const apiKeyAccessRulesTag = "neutree-access-rules"

// generateAccessFallbackPlugin builds the global neutree-ai-access instance.
// Kong prefers a consumer-scoped instance, so this one only runs for a consumer
// whose own instance Kong has not loaded yet.
func generateAccessFallbackPlugin() *kong.Plugin {
	return &kong.Plugin{
		Name:         pointy.String("neutree-ai-access"),
		InstanceName: pointy.String("neutree-access-fallback"),
		Protocols:    []*string{pointy.String("http"), pointy.String("https")},
		Config:       kong.Configuration{"fallback": true},
	}
}

// generateAPIKeyAccessPlugin builds the per-consumer neutree-ai-access plugin
// from the key's static access limits (disabled / concurrency / RPS+RPM) and
// the effective model rules. A key without any of them still gets the plugin,
// with every limit off, so the global fallback instance never judges it.
func (k *Kong) generateAPIKeyAccessPlugin(consumerID *string, apiKey *v1.ApiKey, rules modelRules) *kong.Plugin {
	l := &v1.ApiKeyLimits{}
	if apiKey.Spec != nil && apiKey.Spec.Limits != nil {
		l = apiKey.Spec.Limits
	}

	// Emit a COMPLETE config with explicit empty values for "off" (not null) so an
	// update always overwrites prior config. syncPlugin reconciles via JSON
	// merge-patch (RFC 7386), under which an omitted key keeps the stale value;
	// using 0 / false avoids depending on null-clearing to turn a limit back off,
	// and the handler treats zero as "unrestricted".
	//
	// allowed_models is the exception: [] now means deny-all (not "off"), so it
	// can't double as the cleared value. Absent (nil) => unrestricted, sent as
	// JSON null (the handler treats null/non-array as unrestricted, and merge-patch
	// null clears any stale list); a non-nil slice — including an explicit empty
	// [] (deny-all) — is an active restriction the gateway must enforce.
	cfg := map[string]interface{}{
		"disabled":       l.Disabled,
		"allowed_models": nil,
		"denied_models":  []string{},
		"concurrency":    0,
		"rate_limits":    []map[string]interface{}{},
	}
	if rules.Allowed != nil {
		cfg["allowed_models"] = accessPluginAllowedModels(rules.Allowed)
	}

	if len(rules.Denied) > 0 {
		cfg["denied_models"] = rules.Denied
	}

	if l.Concurrency > 0 {
		cfg["concurrency"] = l.Concurrency
	}

	rateLimits := make([]map[string]interface{}, 0, 2)
	if l.RPS > 0 {
		rateLimits = append(rateLimits, map[string]interface{}{"limit": l.RPS, "window": "second"})
	}

	if l.RPM > 0 {
		rateLimits = append(rateLimits, map[string]interface{}{"limit": l.RPM, "window": "minute"})
	}

	if len(rateLimits) > 0 {
		cfg["rate_limits"] = rateLimits
	}

	return &kong.Plugin{
		Name:         pointy.String("neutree-ai-access"),
		InstanceName: pointy.String("neutree-ai-access-" + util.HashString(apiKey.ID)),
		Consumer:     &kong.Consumer{ID: consumerID},
		Protocols:    []*string{pointy.String("http"), pointy.String("https")},
		Config:       cfg,
	}
}

// generateAPIKeyQuotaPlugin builds the per-consumer neutree-ai-quota plugin when
// the key has a token quota of either granularity -- an overall
// limits.token_quota, or a per-model limit on an allowlist entry -- or a group
// of its owner has a token pool. The plugin
// pulls the dynamic remaining count from neutree-api at request time. Returns nil
// when there is no quota at all, or when the neutree-api URL / service token are
// not configured (degrade to "no quota enforcement" rather than mis-enforce).
func (k *Kong) generateAPIKeyQuotaPlugin(consumerID *string, apiKey *v1.ApiKey, rules modelRules) *kong.Plugin {
	l := &v1.ApiKeyLimits{}
	if apiKey.Spec != nil && apiKey.Spec.Limits != nil {
		l = apiKey.Spec.Limits
	}

	// Either granularity needs the plugin: an overall quota, or at least one
	// allowlist entry with its own limit. When both are present the control plane
	// enforces the per-model one and ignores the overall quota, but that decision
	// lives in api.get_api_key_remaining -- here it only matters that the plugin
	// is attached at all.
	if !rules.GroupTokenPool && !hasPerModelTokenQuota(l) && (l.TokenQuota == nil || l.TokenQuota.Limit <= 0) {
		return nil
	}

	if k.quotaAPIURL == "" || k.serviceToken == "" {
		return nil
	}

	return &kong.Plugin{
		Name:         pointy.String("neutree-ai-quota"),
		InstanceName: pointy.String("neutree-ai-quota-" + util.HashString(apiKey.ID)),
		Consumer:     &kong.Consumer{ID: consumerID},
		Protocols:    []*string{pointy.String("http"), pointy.String("https")},
		Config: map[string]interface{}{
			"api_url":       strings.TrimRight(k.quotaAPIURL, "/"),
			"service_token": k.serviceToken,
			"cache_ttl":     5,
		},
	}
}

// accessPluginAllowedModels projects the allowlist onto the shape the
// neutree-ai-access plugin's schema declares. That schema is a strict Kong record
// ({ model, type?, endpoint_name? }), so the per-entry token_limit added for
// per-model quotas must not be sent here — Kong rejects unknown fields in a
// record, which would fail the whole plugin upsert. The quota dimension is
// enforced by neutree-ai-quota, which reads the limit from the control plane
// rather than from reconciled config, so nothing is lost by dropping it.
func accessPluginAllowedModels(models []v1.AllowedModel) []map[string]interface{} {
	out := make([]map[string]interface{}, 0, len(models))

	for _, m := range models {
		entry := map[string]interface{}{"model": m.Model}
		// Only send pinned dimensions: the handler reads "unset" as "any endpoint",
		// and the schema's one_of on `type` rejects an empty string.
		if m.Type != "" {
			entry["type"] = m.Type
		}

		if m.EndpointName != "" {
			entry["endpoint_name"] = m.EndpointName
		}

		out = append(out, entry)
	}

	return out
}

// hasPerModelTokenQuota reports whether any allowlist entry carries its own token
// limit. That is what switches the key to per-model quota granularity: the
// overall token_quota stops being enforced (see api.get_api_key_remaining), so
// the quota plugin must be attached on this basis too, not only on token_quota.
func hasPerModelTokenQuota(l *v1.ApiKeyLimits) bool {
	for i := range l.AllowedModels {
		if l.AllowedModels[i].TokenLimit != nil {
			return true
		}
	}

	return false
}

// syncAPIKeyLimitPlugins reconciles the key's per-consumer limit plugins: upsert
// the desired ones and prune managed plugins that are no longer desired.
func (k *Kong) syncAPIKeyLimitPlugins(consumerID *string, apiKey *v1.ApiKey, rules modelRules) error {
	desired := make(map[string]*kong.Plugin)
	access := k.generateAPIKeyAccessPlugin(consumerID, apiKey, rules)
	desired[*access.InstanceName] = access

	if p := k.generateAPIKeyQuotaPlugin(consumerID, apiKey, rules); p != nil {
		desired[*p.InstanceName] = p
	}

	for _, p := range desired {
		if err := k.syncPlugin(p); err != nil {
			return err
		}
	}

	curPlugins, err := k.kongClient.Plugins.ListAllForConsumer(context.Background(), consumerID)
	if err != nil {
		return errors.Wrapf(err, "failed to list plugins for api key %s", apiKey.ID)
	}

	for _, cur := range curPlugins {
		if !isManagedAPIKeyLimitPlugin(cur) {
			continue
		}

		if _, ok := desired[*cur.InstanceName]; !ok {
			if err = k.kongClient.Plugins.Delete(context.Background(), cur.ID); err != nil {
				return errors.Wrapf(err, "failed to delete plugin %s for api key %s", *cur.InstanceName, apiKey.ID)
			}
		}
	}

	return nil
}

func (k *Kong) DeleteAPIKey(apiKey *v1.ApiKey) error {
	consumer, err := k.kongClient.Consumers.GetByCustomID(context.Background(), &apiKey.ID)
	if err != nil && !isResourceNotFoundError(err) {
		return errors.Wrapf(err, "failed to get consumer by custom id %s", apiKey.ID)
	}

	if isResourceNotFoundError(err) {
		return nil
	}

	err = k.kongClient.Consumers.Delete(context.Background(), consumer.ID)
	if err != nil {
		return errors.Wrapf(err, "failed to delete consumer by custom id %s", apiKey.ID)
	}

	return nil
}

func (k *Kong) SyncCluster(cluster *v1.Cluster) error {
	// not implemented
	return nil
}

func (k *Kong) DeleteCluster(cluster *v1.Cluster) error {
	// not implemented
	return nil
}

func (k *Kong) SyncEndpoint(ep *v1.Endpoint) error {
	// A paused endpoint retains its Kong service but has no direct routing target.
	if ep.Spec != nil && ep.Spec.Replicas.Num != nil && *ep.Spec.Replicas.Num == 0 {
		events, err := k.translate(EndpointRouteTranslator{}, ResourceChange{Object: &endpointTarget{endpoint: ep}})
		if err != nil {
			return err
		}

		return k.appendDeltas(events)
	}

	target, err := resolveEndpointTarget(k.storage, ep)
	if err != nil {
		return err
	}

	events, err := k.translate(EndpointRouteTranslator{}, ResourceChange{Object: target})
	if err != nil {
		return err
	}

	gwService, err := k.syncEndpointService(ep, target.address)
	if err != nil {
		return errors.Wrapf(err, "failed to get gateway service by endpoint %s", ep.Metadata.Name)
	}

	route, err := k.syncEndpointRoute(ep, gwService)
	if err != nil {
		return errors.Wrapf(err, "failed to sync endpoint route %s", ep.Metadata.Name)
	}

	// sync route plugins
	needPluginMap := make(map[string]*kong.Plugin)

	aiGatewayPlugin := k.generateAIGatewayPlugin(ep, route)
	needPluginMap[*aiGatewayPlugin.InstanceName] = aiGatewayPlugin

	aclPlugin := k.generateEndpointACLPlugin(ep, route)
	needPluginMap[*aclPlugin.InstanceName] = aclPlugin

	for _, plugin := range needPluginMap {
		err = k.syncPlugin(plugin)
		if err != nil {
			return errors.Wrapf(err, "failed to sync plugin %s", *plugin.Name)
		}
	}

	curPlugins, err := k.kongClient.Plugins.ListAllForRoute(context.Background(), route.ID)
	if err != nil {
		return errors.Wrapf(err, "failed to list plugins for route %s", *route.Name)
	}

	var needDeletePlugins []*kong.Plugin

	for _, curPlugin := range curPlugins {
		if !isManagedAIRoutePlugin(curPlugin) {
			continue
		}

		if _, ok := needPluginMap[*curPlugin.InstanceName]; !ok {
			needDeletePlugins = append(needDeletePlugins, curPlugin)
		}
	}

	for _, needDeletePlugin := range needDeletePlugins {
		err = k.kongClient.Plugins.Delete(context.Background(), needDeletePlugin.ID)
		if err != nil {
			return errors.Wrapf(err, "failed to delete plugin %s", *needDeletePlugin.Name)
		}
	}

	return k.appendDeltas(events)
}

func (k *Kong) GetEndpointServeUrl(ep *v1.Endpoint) (string, error) {
	return k.proxyUrl + getEndpointRoutePath(ep), nil
}

func (k *Kong) DeleteEndpoint(ep *v1.Endpoint) error {
	err := k.deleteEndpointRoute(ep)
	if err != nil {
		return errors.Wrapf(err, "failed to delete endpoint route %s", ep.Metadata.Name)
	}

	err = k.deleteEndpointService(ep)
	if err != nil {
		return errors.Wrapf(err, "failed to delete endpoint service %s", ep.Metadata.Name)
	}

	events, err := k.translate(EndpointRouteTranslator{}, ResourceChange{Key: getEndpointRoutePath(ep)})
	if err != nil {
		return err
	}

	return k.appendDeltas(events)
}

func (k *Kong) generateKeyAuthenticationPlugin() *kong.Plugin {
	return &kong.Plugin{
		Name:         pointy.String("key-auth"),
		InstanceName: pointy.String("neutree-key-auth"),
		Config: map[string]interface{}{
			"key_names":        []string{"kong_apikey"},
			"key_in_header":    pointy.Bool(true),
			"hide_credentials": pointy.Bool(true),
			"key_in_query":     pointy.Bool(true),
			"run_on_preflight": pointy.Bool(true),
		},
	}
}

//go:embed internal_access.lua
var internalAccess string

//go:embed internal_response.lua
var internalResponse string

func (k *Kong) generateRewriteApiKeyHeaderPlugin() *kong.Plugin {
	return &kong.Plugin{
		Name:         pointy.String("pre-function"),
		InstanceName: pointy.String("neutree-rewrite-api-key-header"),
		Config: map[string]interface{}{
			"header_filter": []string{internalResponse},
			"access": []string{
				internalAccess,
				`local auth_header = kong.request.get_header("Authorization")
if auth_header then
  local _, _, token = string.find(auth_header, "Bearer%s+(.+)")
  if token then
    kong.service.request.set_header("kong_apikey", token)
    kong.service.request.clear_header("Authorization")
  end
end
local x_api_key = kong.request.get_header("x-api-key")
if x_api_key then
  kong.service.request.set_header("kong_apikey", x_api_key)
  kong.service.request.clear_header("x-api-key")
end`,
			},
		},
	}
}

// Endpoint-type tokens for the IE/EE dimension of the API key model allowlist.
// The gateway plugin stamps one of these into every endpoint route's config and
// stashes it for neutree-ai-access to match against AllowedModel.Type.
//
// This is a distinct vocabulary from the ACL resource strings ("endpoint" /
// "external-endpoint") and from the DB `source` labels that get_workspace_models
// returns to populate the UI dropdown ("endpoint" /
// "external_endpoint"). The UI maps that source to this type when it writes an
// AllowedModel: source "endpoint" -> internal, "external_endpoint" -> external.
const (
	endpointTypeInternal = "internal"
	endpointTypeExternal = "external"
)

func (k *Kong) generateAIGatewayPlugin(ep *v1.Endpoint, curRoute *kong.Route) *kong.Plugin {
	return &kong.Plugin{
		Name:         pointy.String("neutree-ai-gateway"),
		InstanceName: pointy.String("neutree-ai-gateway-" + util.HashString(ep.Key())),
		Route:        curRoute,
		Protocols:    []*string{pointy.String("http"), pointy.String("https")},
		Config: map[string]interface{}{
			"route_type": getEndpointRouteType(ep),
			// route_prefix lets the plugin strip the endpoint route path from the
			// request URI so it can detect the Anthropic-compatible suffix
			// (/anthropic/v1/messages) on internal endpoints, matching the external
			// endpoint behavior. Without it the suffix never matches and the raw
			// Anthropic request is forwarded to the engine, which 404s.
			"route_prefix": getEndpointRoutePath(ep),
			// endpoint_type/endpoint_name identify the IE/EE this route serves so
			// the consumer-scoped neutree-ai-access plugin can enforce endpoint-level
			// model allowlists. The gateway plugin stashes these into kong.ctx.shared
			// for the access plugin (which is not bound to a route) to read.
			"endpoint_type": endpointTypeInternal,
			"endpoint_name": ep.Metadata.Name,
		},
	}
}

func (k *Kong) generateEndpointACLPlugin(ep *v1.Endpoint, curRoute *kong.Route) *kong.Plugin {
	group := BuildNeutreeACLGroup(ep.Metadata.Workspace, ACLResourceEndpoint, ep.Metadata.Name)
	return k.generateACLPlugin("neutree-acl-"+util.HashString(ep.Key()), curRoute, group)
}

func (k *Kong) generateExternalEndpointACLPlugin(ee *v1.ExternalEndpoint, curRoute *kong.Route) *kong.Plugin {
	group := BuildNeutreeACLGroup(ee.Metadata.Workspace, ACLResourceExternalEndpoint, ee.Metadata.Name)
	return k.generateACLPlugin("neutree-acl-"+util.HashString(ee.Key()), curRoute, group)
}

func (k *Kong) generateACLPlugin(instanceName string, curRoute *kong.Route, group string) *kong.Plugin {
	return &kong.Plugin{
		Name:         pointy.String("acl"),
		InstanceName: pointy.String(instanceName),
		Route:        curRoute,
		Protocols:    []*string{pointy.String("http"), pointy.String("https")},
		Config: map[string]interface{}{
			"allow":              []string{group},
			"hide_groups_header": true,
		},
	}
}

func (k *Kong) generateHttpLogPlugin() *kong.Plugin {
	return &kong.Plugin{
		Name:         pointy.String("http-log"),
		InstanceName: pointy.String("neutree-http-log"),
		Config: map[string]interface{}{
			"method":        "POST",
			"http_endpoint": k.logRemoteWriteUrl,
			"content_type":  "application/json",
			"timeout":       10000,
			"keepalive":     60000,
			"queue": map[string]interface{}{
				"initial_retry_delay":  0.1,
				"max_entries":          10000,
				"max_coalescing_delay": 1,
				"max_batch_size":       1,
				"max_retry_time":       60,
				"concurrency_limit":    -1,
				"max_retry_delay":      60,
			},
		},
	}
}

func (k *Kong) syncPlugin(plugin *kong.Plugin) error {
	curPlugin, err := k.kongClient.Plugins.Get(context.Background(), plugin.InstanceName)
	if err != nil && !isResourceNotFoundError(err) {
		return errors.Wrapf(err, "failed to get plugin by name %s", *plugin.InstanceName)
	}

	if isResourceNotFoundError(err) {
		_, err = k.kongClient.Plugins.Create(context.Background(), plugin)
		if err != nil {
			return errors.Wrapf(err, "failed to create plugin by name %s", *plugin.InstanceName)
		}

		return nil
	}

	// Merge desired config into current to preserve Kong's internal fields,
	// then normalize both sides to handle Kong's storage quirks
	// (explicit nulls for unset fields, nil maps stored as empty objects {}).
	if curPlugin.Config == nil {
		curPlugin.Config = kong.Configuration{}
	}

	if plugin.Config == nil {
		plugin.Config = kong.Configuration{}
	}

	err = util.JsonMerge(curPlugin.Config, plugin.Config, &plugin.Config)
	if err != nil {
		return errors.Wrapf(err, "failed to merge plugin config")
	}

	normalizedCur, err := util.NormalizeJSON(curPlugin.Config)
	if err != nil {
		return errors.Wrapf(err, "failed to normalize current plugin config")
	}

	normalizedMerged, err := util.NormalizeJSON(plugin.Config)
	if err != nil {
		return errors.Wrapf(err, "failed to normalize merged plugin config")
	}

	result, _, err := util.JsonEqual(normalizedCur, normalizedMerged)
	if err != nil {
		return errors.Wrapf(err, "failed to compare plugin config")
	}

	if !result {
		klog.Infof("plugin config changed, updating plugin: %s", *plugin.InstanceName)

		curPlugin.Config = plugin.Config

		_, err = k.kongClient.Plugins.Update(context.Background(), curPlugin)
		if err != nil {
			return errors.Wrapf(err, "failed to update plugin by name %s", *plugin.InstanceName)
		}
	}

	return nil
}

func isManagedAIRoutePlugin(plugin *kong.Plugin) bool {
	if plugin == nil || plugin.Name == nil {
		return false
	}

	switch *plugin.Name {
	case "neutree-ai-gateway", "neutree-ai-statistics":
		return plugin.InstanceName != nil
	case "acl":
		return plugin.InstanceName != nil && strings.HasPrefix(*plugin.InstanceName, "neutree-acl-")
	default:
		return false
	}
}

func (k *Kong) syncEndpointRoute(ep *v1.Endpoint, gwService *kong.Service) (*kong.Route, error) {
	return k.syncInferenceRoute("neutree-endpoint-"+util.HashString(ep.Key()), getEndpointRoutePath(ep), gwService)
}

func (k *Kong) syncInferenceRoute(name, path string, gwService *kong.Service) (*kong.Route, error) {
	route := &kong.Route{
		Name:              pointy.String(name),
		Paths:             []*string{pointy.String(path)},
		Service:           gwService,
		RequestBuffering:  pointy.Bool(false),
		ResponseBuffering: pointy.Bool(false),
		Protocols:         []*string{pointy.String("http"), pointy.String("https")},
	}

	curRoute, err := k.kongClient.Routes.Get(context.Background(), route.Name)
	if err != nil && !isResourceNotFoundError(err) {
		return nil, errors.Wrapf(err, "failed to get route by name %s", *route.Name)
	}

	if isResourceNotFoundError(err) {
		curRoute, err = k.kongClient.Routes.Create(context.Background(), route)
		if err != nil {
			return nil, errors.Wrapf(err, "failed to create route by name %s", *route.Name)
		}
	}

	if *curRoute.Paths[0] != *route.Paths[0] || *curRoute.Service.ID != *route.Service.ID ||
		curRoute.RequestBuffering == nil || *curRoute.RequestBuffering || curRoute.ResponseBuffering == nil || *curRoute.ResponseBuffering {
		curRoute.RequestBuffering = route.RequestBuffering
		curRoute.ResponseBuffering = route.ResponseBuffering
		curRoute.Paths = route.Paths
		curRoute.Service = route.Service

		_, err = k.kongClient.Routes.Update(context.Background(), curRoute)
		if err != nil {
			return nil, errors.Wrapf(err, "failed to update route by name %s", *route.Name)
		}
	}

	return curRoute, nil
}

func (k *Kong) deleteEndpointRoute(ep *v1.Endpoint) error {
	routeName := "neutree-endpoint-" + util.HashString(ep.Key())
	route, err := k.kongClient.Routes.Get(context.Background(), pointy.String(routeName))

	if err != nil && !isResourceNotFoundError(err) {
		return errors.Wrapf(err, "failed to get route by name %s", routeName)
	}

	if isResourceNotFoundError(err) {
		return nil
	}

	err = k.kongClient.Routes.Delete(context.Background(), route.ID)
	if err != nil {
		return errors.Wrapf(err, "failed to delete route by name %s", routeName)
	}

	return nil
}

func resolveEndpointTarget(store storage.Storage, ep *v1.Endpoint) (*endpointTarget, error) {
	clusters, err := store.ListCluster(storage.ListOption{
		Filters: []storage.Filter{
			{
				Column:   "metadata->name",
				Operator: "eq",
				Value:    strconv.Quote(ep.Spec.Cluster),
			},
			{
				Column:   "metadata->workspace",
				Operator: "eq",
				Value:    strconv.Quote(ep.Metadata.Workspace),
			},
		},
	})
	if err != nil {
		return nil, errors.Wrapf(err, "failed to list cluster by name %s", ep.Spec.Cluster)
	}

	if len(clusters) == 0 {
		return nil, errors.New("cluster not found")
	}

	if clusters[0].Status == nil {
		return nil, errors.New("cluster is never initialized")
	}

	return buildEndpointTarget(store, ep, &clusters[0])
}

func (k *Kong) syncEndpointService(ep *v1.Endpoint, address *util.URLComponents) (*kong.Service, error) {
	gwServiceName := "neutree-endpoint-" + util.HashString(ep.Key())
	gwService := &kong.Service{
		Name:        &gwServiceName,
		Host:        &address.Host,
		Port:        &address.Port,
		Protocol:    &address.Scheme,
		Path:        &address.Path,
		ReadTimeout: pointy.Int(60000 * 60),
	}

	curGwService, err := k.kongClient.Services.Get(context.Background(), &gwServiceName)
	if err != nil && !isResourceNotFoundError(err) {
		return nil, errors.Wrapf(err, "failed to get service by name %s", gwServiceName)
	}

	if isResourceNotFoundError(err) {
		curGwService, err = k.kongClient.Services.Create(context.Background(), gwService)
		if err != nil {
			return nil, errors.Wrapf(err, "failed to create service by name %s", gwServiceName)
		}
	}

	if *curGwService.Host != *gwService.Host || *curGwService.Port != *gwService.Port ||
		*curGwService.Protocol != *gwService.Protocol || *curGwService.Path != *gwService.Path ||
		*curGwService.ReadTimeout != *gwService.ReadTimeout {
		curGwService.Host = gwService.Host
		curGwService.Port = gwService.Port
		curGwService.Protocol = gwService.Protocol
		curGwService.Path = gwService.Path
		curGwService.ReadTimeout = gwService.ReadTimeout

		_, err = k.kongClient.Services.Update(context.Background(), curGwService)
		if err != nil {
			return nil, errors.Wrapf(err, "failed to update service by name %s", gwServiceName)
		}
	}

	return curGwService, nil
}

func (k *Kong) deleteEndpointService(ep *v1.Endpoint) error {
	gwName := "neutree-endpoint-" + util.HashString(ep.Key())
	gw, err := k.kongClient.Services.Get(context.Background(), &gwName)

	if err != nil && !isResourceNotFoundError(err) {
		return errors.Wrapf(err, "failed to get service by name %s", gwName)
	}

	if isResourceNotFoundError(err) {
		return nil
	}

	err = k.kongClient.Services.Delete(context.Background(), gw.ID)
	if err != nil {
		return errors.Wrapf(err, "failed to delete service by name %s", gwName)
	}

	return nil
}

func isResourceNotFoundError(err error) bool {
	if err == nil {
		return false
	}

	if strings.Contains(err.Error(), "Not found") {
		return true
	}

	return false
}

func getEndpointRouteType(ep *v1.Endpoint) string {
	// An engine that ships its own model (e.g. Flex) may leave Spec.Model nil;
	// there is no task to branch on, so fall through to the default route type.
	if ep.Spec.Model == nil {
		return v1.RouteTypeChatCompletions
	}

	switch ep.Spec.Model.Task {
	case v1.TextGenerationModelTask:
		return v1.RouteTypeChatCompletions
	case v1.TextEmbeddingModelTask:
		return v1.RouteTypeEmbeddings
	case v1.TextRerankModelTask:
		return v1.RouteTypeRerank
	}

	// default return text generation route type.
	return v1.RouteTypeChatCompletions
}

func getEndpointRoutePath(ep *v1.Endpoint) string {
	return "/workspace/" + ep.Metadata.Workspace + "/endpoint/" + ep.Metadata.Name
}

// SyncExternalEndpoint synchronizes an external endpoint configuration to Kong.
//
// Upstream entries are resolved independently. An unavailable entry is
// reported as Failed and excluded from routing. Even when
// all entries are unavailable, push the model routes so requests receive 503
// instead of continuing to use stale gateway targets.
func (k *Kong) SyncExternalEndpoint(ee *v1.ExternalEndpoint) ([]v1.ExternalEndpointUpstreamStatus, error) {
	plan, statuses, err := compileExternal(k.storage, ee, true)
	if err != nil {
		return statuses, err
	}

	events, err := k.translate(ExternalEndpointRouteTranslator{}, ResourceChange{Object: plan})
	if err != nil {
		return statuses, err
	}

	ready := slices.DeleteFunc(plan.providers, func(r resolvedUpstream) bool { return r.err != nil })

	// Kong requires a service address even when no target is available. The
	// plugin rejects inference requests before proxying in that state.
	serviceTarget := resolvedUpstream{scheme: "http", host: "127.0.0.1", port: 1, path: "/"}
	if len(ready) > 0 {
		serviceTarget = ready[0]
	}

	gwService, err := k.syncExternalEndpointService(ee, serviceTarget)
	if err != nil {
		return statuses, errors.Wrapf(err, "failed to sync external endpoint service %s", ee.Metadata.Name)
	}

	route, err := k.syncExternalEndpointRoute(ee, gwService)
	if err != nil {
		return statuses, errors.Wrapf(err, "failed to sync external endpoint route %s", ee.Metadata.Name)
	}

	// sync route plugins
	needPluginMap := make(map[string]*kong.Plugin)

	aiGatewayPlugin := k.generateExternalEndpointAIGatewayPlugin(ee, route, ready, plan.models)
	needPluginMap[*aiGatewayPlugin.InstanceName] = aiGatewayPlugin

	aclPlugin := k.generateExternalEndpointACLPlugin(ee, route)
	needPluginMap[*aclPlugin.InstanceName] = aclPlugin

	for _, plugin := range needPluginMap {
		err = k.syncPlugin(plugin)
		if err != nil {
			return statuses, errors.Wrapf(err, "failed to sync plugin %s", *plugin.Name)
		}
	}

	curPlugins, err := k.kongClient.Plugins.ListAllForRoute(context.Background(), route.ID)
	if err != nil {
		return statuses, errors.Wrapf(err, "failed to list plugins for route %s", *route.Name)
	}

	var needDeletePlugins []*kong.Plugin

	for _, curPlugin := range curPlugins {
		if !isManagedAIRoutePlugin(curPlugin) {
			continue
		}

		if _, ok := needPluginMap[*curPlugin.InstanceName]; !ok {
			needDeletePlugins = append(needDeletePlugins, curPlugin)
		}
	}

	for _, needDeletePlugin := range needDeletePlugins {
		err = k.kongClient.Plugins.Delete(context.Background(), needDeletePlugin.ID)
		if err != nil {
			return statuses, errors.Wrapf(err, "failed to delete plugin %s", *needDeletePlugin.Name)
		}
	}

	return statuses, k.appendDeltas(events)
}

// DeleteExternalEndpoint removes an external endpoint configuration from Kong
func (k *Kong) DeleteExternalEndpoint(ee *v1.ExternalEndpoint) error {
	err := k.deleteExternalEndpointRoute(ee)
	if err != nil {
		return errors.Wrapf(err, "failed to delete external endpoint route %s", ee.Metadata.Name)
	}

	err = k.deleteExternalEndpointService(ee)
	if err != nil {
		return errors.Wrapf(err, "failed to delete external endpoint service %s", ee.Metadata.Name)
	}

	events, err := k.translate(ExternalEndpointRouteTranslator{}, ResourceChange{Key: getExternalEndpointRoutePath(ee)})
	if err != nil {
		return err
	}

	return k.appendDeltas(events)
}

// GetExternalEndpointServeUrl returns the external endpoint serving url
func (k *Kong) GetExternalEndpointServeUrl(ee *v1.ExternalEndpoint) (string, error) {
	return k.proxyUrl + getExternalEndpointRoutePath(ee), nil
}

// resolveEndpointRef resolves an endpoint ref (internal endpoint name) to its cluster serve address.
func resolveEndpointRef(store storage.Storage, workspace, endpointName string) (*endpointTarget, error) {
	endpoints, err := store.ListEndpoint(storage.ListOption{
		Filters: []storage.Filter{
			{
				Column:   "metadata->name",
				Operator: "eq",
				Value:    strconv.Quote(endpointName),
			},
			{
				Column:   "metadata->workspace",
				Operator: "eq",
				Value:    strconv.Quote(workspace),
			},
		},
	})
	if err != nil {
		return nil, errors.Wrapf(err, "failed to list endpoint by name %s", endpointName)
	}

	if len(endpoints) == 0 {
		return nil, fmt.Errorf("internal endpoint %s not found in workspace %s", endpointName, workspace)
	}

	ep := &endpoints[0]
	if !isEndpointRoutable(ep) {
		switch {
		case ep.GetDeletionTimestamp() != "":
			return nil, fmt.Errorf("internal endpoint %s is deleting", endpointName)
		case ep.Spec != nil && ep.Spec.Replicas.Num != nil && *ep.Spec.Replicas.Num <= 0:
			return nil, fmt.Errorf("internal endpoint %s is paused", endpointName)
		case ep.Status == nil:
			return nil, fmt.Errorf("internal endpoint %s has no observed status", endpointName)
		case ep.Status.Phase == v1.EndpointPhaseDEPLOYING,
			ep.Status.Phase == v1.EndpointPhaseMODELDOWNLOADING:
			return nil, fmt.Errorf("internal endpoint %s has no ready replicas (phase: %s)", endpointName, ep.Status.Phase)
		default:
			return nil, fmt.Errorf("internal endpoint %s is not Running (phase: %s)", endpointName, ep.Status.Phase)
		}
	}

	clusters, err := store.ListCluster(storage.ListOption{
		Filters: []storage.Filter{
			{
				Column:   "metadata->name",
				Operator: "eq",
				Value:    strconv.Quote(ep.Spec.Cluster),
			},
			{
				Column:   "metadata->workspace",
				Operator: "eq",
				Value:    strconv.Quote(workspace),
			},
		},
	})
	if err != nil {
		return nil, errors.Wrapf(err, "failed to list cluster by name %s", ep.Spec.Cluster)
	}

	if len(clusters) == 0 {
		return nil, fmt.Errorf("cluster %s not found for endpoint %s", ep.Spec.Cluster, endpointName)
	}

	cluster := &clusters[0]
	if cluster.GetDeletionTimestamp() != "" {
		return nil, fmt.Errorf("cluster %s is deleting", ep.Spec.Cluster)
	}

	if cluster.Status != nil {
		switch cluster.Status.Phase {
		case v1.ClusterPhaseDeleting:
			return nil, fmt.Errorf("cluster %s is deleting", ep.Spec.Cluster)
		case v1.ClusterPhaseDeleted:
			return nil, fmt.Errorf("cluster %s is deleted", ep.Spec.Cluster)
		}
	}

	if cluster.Status == nil {
		return nil, fmt.Errorf("cluster %s is never initialized", ep.Spec.Cluster)
	}

	return buildEndpointTarget(store, ep, cluster)
}

type endpointTarget struct {
	endpoint  *v1.Endpoint
	address   *util.URLComponents
	protocols []string
}

// Both direct IE routes and EE endpoint_refs use the deployed engine version
// in the endpoint's workspace, and the runtime selected by its cluster.
func buildEndpointTarget(store storage.Storage, ep *v1.Endpoint, cluster *v1.Cluster) (*endpointTarget, error) {
	address, err := utils.GetEndpointServeAddress(cluster, ep)
	if err != nil {
		return nil, errors.Wrap(err, "failed to get endpoint serve address")
	}

	task := ""
	if ep.Spec.Model != nil {
		task = ep.Spec.Model.Task
	}

	target := &endpointTarget{endpoint: ep, address: address}
	if task != "" && task != v1.TextGenerationModelTask {
		return target, nil
	}

	engine, err := endpointEngineVersion(store, ep)
	if err != nil {
		return nil, err
	}

	target.protocols = engine.ResolveSupportedProtocols(cluster.Spec.Type, task)
	if cluster.Spec.Type != v1.KubernetesClusterType {
		return target, nil
	}

	desired := cluster.Spec.Version
	if config := cluster.Spec.Config; config != nil {
		desired = config.KubernetesConfig.RouterVersion(desired)
	}

	var observed string
	if status := cluster.Status.ComponentStatus[v1.ComponentStatusRouterKey]; status != nil {
		observed = status.Version
	}

	// Wait for an upgrade to finish and narrow as soon as an older image is requested.
	// Unknown versions safely take the chat-only path.
	observedNative, _ := clusterversion.SupportsRouterMultiProtocol(observed)
	desiredNative, _ := clusterversion.SupportsRouterMultiProtocol(desired)

	if !observedNative || !desiredNative {
		if !slices.Contains(target.protocols, v1.ProtocolOpenAIChat) {
			return nil, fmt.Errorf("%w: engine %s@%s supports %v, router observed %q, desired %q",
				ErrIncompatibleProtocols, ep.Spec.Engine.Engine, engine.Version, target.protocols, observed, desired)
		}

		target.protocols = []string{v1.ProtocolOpenAIChat}
	}

	return target, nil
}

func endpointEngineVersion(store storage.Storage, ep *v1.Endpoint) (*v1.EngineVersion, error) {
	ref := ep.Spec.Engine
	if ref == nil || ref.Engine == "" || store == nil {
		return nil, nil
	}

	engines, err := store.ListEngine(storage.ListOption{Filters: []storage.Filter{
		{Column: "metadata->name", Operator: "eq", Value: strconv.Quote(ref.Engine)},
		{Column: "metadata->workspace", Operator: "eq", Value: strconv.Quote(ep.GetWorkspace())},
	}})
	if err != nil {
		return nil, errors.Wrapf(err, "failed to resolve engine %q", ref.Engine)
	}

	if len(engines) > 0 && engines[0].Spec != nil {
		for _, version := range engines[0].Spec.Versions {
			if version != nil && version.Version == ref.Version {
				return version, nil
			}
		}
	}

	return nil, nil
}

// isEndpointRoutable evaluates the endpoint availability state machine:
//
//	Routable = desiredActive && actualServing
//
// where desiredActive reads Spec/Metadata (not deleting and target replicas > 0)
// and actualServing reads Status (Phase == Running, or a transitional phase
// with ReadyReplicas > 0).
func isEndpointRoutable(ep *v1.Endpoint) bool {
	if ep == nil || ep.Status == nil {
		return false
	}

	actualServing := ep.Status.Phase == v1.EndpointPhaseRUNNING ||
		(ep.Status.Phase == v1.EndpointPhaseDEPLOYING && endpointReadyReplicas(ep) > 0) ||
		(ep.Status.Phase == v1.EndpointPhaseMODELDOWNLOADING && endpointReadyReplicas(ep) > 0)

	return endpointDesiredActive(ep) && actualServing
}

func endpointDesiredActive(ep *v1.Endpoint) bool {
	return ep.GetDeletionTimestamp() == "" && (ep.Spec == nil || ep.Spec.Replicas.Num == nil || *ep.Spec.Replicas.Num > 0)
}

func endpointReadyReplicas(ep *v1.Endpoint) int {
	if ep == nil || ep.Status == nil || ep.Status.Resources == nil {
		return 0
	}

	return ep.Status.Resources.ReadyReplicas
}

// resolvedUpstream is the outcome of resolving one spec upstream entry into a
// concrete gateway target. err is non-nil when the entry could not be resolved,
// in which case the address fields are meaningless and the entry must be left
// out of the Kong configuration.
type resolvedUpstream struct {
	entry v1.ExternalEndpointUpstreamEntry

	protocols []string
	scheme    string
	host      string
	port      int
	path      string
	// internal marks a target inside a neutree cluster, which the ai-gateway
	// plugin treats differently from a third-party API.
	internal bool

	err error
}

// resolveExternalEndpointUpstreams resolves every upstream entry independently.
// It never returns an error: a failure is recorded on the individual entry so
// the caller can push the entries that did resolve.
func resolveExternalEndpointUpstreams(store storage.Storage, ee *v1.ExternalEndpoint) []resolvedUpstream {
	resolved := make([]resolvedUpstream, 0, len(ee.Spec.Upstreams))

	for i, entry := range ee.Spec.Upstreams {
		// model_mapping has no provider identifiers; assign local names when
		// compiling that input into the same gateway model-route format.
		if len(ee.Spec.ModelRoutes) == 0 {
			entry.Name = fmt.Sprintf("provider-%d", i+1)
		}

		r := resolvedUpstream{entry: entry}

		switch {
		case entry.EndpointRef != nil:
			target, err := resolveEndpointRef(store, ee.Metadata.Workspace, *entry.EndpointRef)
			if err != nil {
				r.err = errors.Wrapf(err, "failed to resolve endpoint ref %s", *entry.EndpointRef)
				break
			}

			a := target.address
			r.scheme, r.host, r.port, r.path = a.Scheme, a.Host, a.Port, a.Path
			r.protocols = target.protocols
			r.internal = true
		case entry.Upstream != nil:
			uc, err := util.ParseURLComponents(entry.Upstream.URL)
			if err != nil {
				r.err = fmt.Errorf("invalid upstream URL %s", v1.SanitizeUpstreamURL(entry.Upstream.URL))
				break
			}

			r.scheme, r.host, r.port, r.path = uc.Scheme, uc.Host, uc.Port, uc.Path
			r.protocols = entry.Upstream.ResolveSupportedProtocols()
		default:
			r.err = errors.Errorf("upstream entry for model_mapping %v has neither endpoint_ref nor upstream configured", entry.ModelMapping)
		}

		resolved = append(resolved, r)
	}

	return resolved
}

// externalEndpointUpstreamStatuses projects resolution outcomes into the
// user-visible per-upstream status list, in spec order.
func externalEndpointUpstreamStatuses(ee *v1.ExternalEndpoint, resolved []resolvedUpstream) []v1.ExternalEndpointUpstreamStatus {
	statuses := make([]v1.ExternalEndpointUpstreamStatus, 0, len(resolved))

	for i := range resolved {
		entry := resolved[i].entry
		models := entry.ExposedModels()

		if ee.Spec != nil && len(ee.Spec.ModelRoutes) > 0 {
			models = modelRouteModelsForUpstream(ee.Spec.ModelRoutes, entry.Name)
		}

		status := v1.ExternalEndpointUpstreamStatus{
			Kind:   entry.Kind(),
			Ref:    entry.Ref(),
			Models: models,
			Phase:  v1.ExternalEndpointUpstreamPhaseReady,
		}

		if resolved[i].err != nil {
			status.Phase = v1.ExternalEndpointUpstreamPhaseFailed
			status.ErrorMessage = resolved[i].err.Error()
		}

		statuses = append(statuses, status)
	}

	return statuses
}

func modelRouteModelsForUpstream(routes []v1.ExternalEndpointModelRoute, upstream string) []string {
	seen := make(map[string]struct{})
	models := make([]string, 0)

	for _, route := range routes {
		for _, target := range route.Targets {
			if target.Upstream == upstream {
				if _, exists := seen[route.Model]; !exists {
					seen[route.Model] = struct{}{}

					models = append(models, route.Model)
				}

				break
			}
		}
	}

	sort.Strings(models)

	return models
}

// externalEndpointReadTimeout falls back to the default for a non-positive
// timeout too, since rows stored before the API refused them may carry one.
func externalEndpointReadTimeout(ee *v1.ExternalEndpoint) int {
	if ee.Spec != nil && ee.Spec.Timeout != nil && *ee.Spec.Timeout > 0 {
		return *ee.Spec.Timeout
	}

	return v1.DefaultExternalEndpointTimeoutMs
}

func (k *Kong) syncExternalEndpointService(ee *v1.ExternalEndpoint, target resolvedUpstream) (*kong.Service, error) {
	// The plugin selects the actual upstream per request. An empty target set
	// uses a non-serving address and is rejected by the plugin with 503.
	serviceScheme := target.scheme
	serviceHost := target.host
	servicePort := target.port
	servicePath := target.path

	timeout := externalEndpointReadTimeout(ee)

	gwServiceName := "neutree-external-endpoint-" + util.HashString(ee.Key())
	gwService := &kong.Service{
		Name:        &gwServiceName,
		Host:        &serviceHost,
		Port:        &servicePort,
		Protocol:    &serviceScheme,
		Path:        &servicePath,
		ReadTimeout: &timeout,
	}

	curGwService, err := k.kongClient.Services.Get(context.Background(), &gwServiceName)
	if err != nil && !isResourceNotFoundError(err) {
		return nil, errors.Wrapf(err, "failed to get service by name %s", gwServiceName)
	}

	if isResourceNotFoundError(err) {
		curGwService, err = k.kongClient.Services.Create(context.Background(), gwService)
		if err != nil {
			return nil, errors.Wrapf(err, "failed to create service by name %s", gwServiceName)
		}
	}

	if *curGwService.Host != *gwService.Host || *curGwService.Port != *gwService.Port ||
		*curGwService.Protocol != *gwService.Protocol || *curGwService.Path != *gwService.Path ||
		*curGwService.ReadTimeout != *gwService.ReadTimeout {
		curGwService.Host = gwService.Host
		curGwService.Port = gwService.Port
		curGwService.Protocol = gwService.Protocol
		curGwService.Path = gwService.Path
		curGwService.ReadTimeout = gwService.ReadTimeout

		_, err = k.kongClient.Services.Update(context.Background(), curGwService)
		if err != nil {
			return nil, errors.Wrapf(err, "failed to update service by name %s", gwServiceName)
		}
	}

	return curGwService, nil
}

func (k *Kong) deleteExternalEndpointService(ee *v1.ExternalEndpoint) error {
	gwName := "neutree-external-endpoint-" + util.HashString(ee.Key())
	gw, err := k.kongClient.Services.Get(context.Background(), &gwName)

	if err != nil && !isResourceNotFoundError(err) {
		return errors.Wrapf(err, "failed to get service by name %s", gwName)
	}

	if isResourceNotFoundError(err) {
		return nil
	}

	err = k.kongClient.Services.Delete(context.Background(), gw.ID)
	if err != nil {
		return errors.Wrapf(err, "failed to delete service by name %s", gwName)
	}

	return nil
}

func (k *Kong) syncExternalEndpointRoute(ee *v1.ExternalEndpoint, gwService *kong.Service) (*kong.Route, error) {
	return k.syncInferenceRoute("neutree-external-endpoint-"+util.HashString(ee.Key()), getExternalEndpointRoutePath(ee), gwService)
}

func (k *Kong) deleteExternalEndpointRoute(ee *v1.ExternalEndpoint) error {
	routeName := "neutree-external-endpoint-" + util.HashString(ee.Key())
	route, err := k.kongClient.Routes.Get(context.Background(), pointy.String(routeName))

	if err != nil && !isResourceNotFoundError(err) {
		return errors.Wrapf(err, "failed to get route by name %s", routeName)
	}

	if isResourceNotFoundError(err) {
		return nil
	}

	err = k.kongClient.Routes.Delete(context.Background(), route.ID)
	if err != nil {
		return errors.Wrapf(err, "failed to delete route by name %s", routeName)
	}

	return nil
}

// generateExternalEndpointAIGatewayPlugin builds the plugin config from the
// already-resolved upstreams. Callers pass only the entries that resolved, so a
// broken entry simply stops being routable while the rest keep serving.
func (k *Kong) generateExternalEndpointAIGatewayPlugin(ee *v1.ExternalEndpoint, curRoute *kong.Route,
	ready []resolvedUpstream, modelRoutes []state.ModelRoute) *kong.Plugin {
	instanceName := "neutree-ai-gateway-external-endpoint-" + util.HashString(ee.Key())

	upstreams := make([]map[string]interface{}, 0, len(ready))

	for _, r := range ready {
		upstreamEntry := map[string]interface{}{
			"model_mapping": r.entry.ModelMapping,
			"scheme":        r.scheme,
			"host":          r.host,
			"port":          r.port,
			"path":          r.path,
			"auth_header":   nil,
			// Must explicitly set "internal" to match Kong schema default (false),
			// otherwise the merge-patch array replacement drops it and causes a perpetual sync loop.
			"internal": r.internal,
		}
		if r.entry.Name != "" {
			upstreamEntry["name"] = r.entry.Name
		}

		if !r.internal && r.entry.Auth != nil {
			upstreamEntry["auth_header"] = r.entry.Auth.AuthHeaderValue()
		}

		upstreams = append(upstreams, upstreamEntry)
	}

	config := map[string]interface{}{
		"route_prefix":  getExternalEndpointRoutePath(ee),
		"upstreams":     upstreams,
		"model_routes":  modelRoutes,
		"endpoint_type": endpointTypeExternal,
		"endpoint_name": ee.Metadata.Name,
	}

	return &kong.Plugin{
		Name:         pointy.String("neutree-ai-gateway"),
		InstanceName: &instanceName,
		Route:        curRoute,
		Protocols:    []*string{pointy.String("http"), pointy.String("https")},
		Config:       config,
	}
}

func getExternalEndpointRoutePath(ee *v1.ExternalEndpoint) string {
	return "/workspace/" + ee.Metadata.Workspace + "/external-endpoint/" + ee.Metadata.Name
}
