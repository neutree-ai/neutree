package proxies

import (
	"errors"
	"fmt"
	"maps"
	"net/http"
	"reflect"
	"slices"

	"github.com/gin-gonic/gin"
	"k8s.io/apimachinery/pkg/util/sets"

	v1 "github.com/neutree-ai/neutree/api/v1"
)

const clusterPatchTarget = "cluster-patch-target"

func PrepareClusterNodeLabels(storageURL string) gin.HandlerFunc {
	guard := newSensitiveQueryGuard(extractStructTagConfig(reflect.TypeOf(v1.Cluster{})).excludeFields)

	return func(ctx *gin.Context) {
		if ctx.Request.Method != http.MethodPatch {
			return
		}

		if err := guard.check(ctx.Request.URL.RawQuery); err != nil {
			rejectValidation(ctx, err)
			return
		}

		input, invalid := readClusterValidationInput(ctx)
		if invalid != nil {
			rejectValidation(ctx, invalid)
			return
		}

		if input.Operation == clusterValidationSoftDelete || input.Patch.Spec == nil {
			return
		}

		if err := prepareClusterValidationInput(ctx, storageURL, input); err != nil {
			rejectValidation(ctx, err)
			return
		}

		ctx.Set(clusterPatchTarget, input.Current)

		if !hasNodeLabels(input.Patch.Spec.Nodes) && !hasNodeLabels(input.Current.Spec.Nodes) {
			return
		}

		if err := prepareNodeLabels(ctx, input); err != nil {
			rejectValidation(ctx, clusterConfigurationUpdateError(err))
		}
	}
}

func hasNodeLabels(nodes []v1.ClusterNodeSpec) bool {
	return slices.ContainsFunc(nodes, func(node v1.ClusterNodeSpec) bool {
		return node.Labels != nil || node.UID != ""
	})
}

func prepareNodeLabels(ctx *gin.Context, input *ValidationInput[v1.Cluster]) error {
	current := input.Current
	if current.Spec.Type != v1.KubernetesClusterType || input.New.Spec.Type != v1.KubernetesClusterType {
		return errors.New("node labels require a Kubernetes cluster")
	}

	next, changed, err := mergeNodeLabels(current, input.Patch.Spec.Nodes)
	if err != nil {
		return err
	}

	if changed && (current.Metadata == nil || current.Metadata.UpdateTimestamp == "" || current.Metadata.DeletionTimestamp != "" ||
		input.QueryParams.Get("metadata->>update_timestamp") != "eq."+current.Metadata.UpdateTimestamp) {
		return errors.New("refresh the cluster and include its current metadata->>update_timestamp equality filter to change node labels")
	}

	if !input.QueryParams.Has("metadata->>update_timestamp") {
		input.QueryParams.Set("metadata->>update_timestamp", "eq."+current.GetUpdateTimestamp())
		ctx.Request.URL.RawQuery = input.QueryParams.Encode()
	}

	_, err = replaceSpecField(ctx.Request, input.RawPayload, "nodes", next)

	return err
}

func mergeNodeLabels(current *v1.Cluster, requested []v1.ClusterNodeSpec) ([]v1.ClusterNodeSpec, bool, error) {
	previous := make(map[string]v1.ClusterNodeSpec)
	policies := make(map[string]v1.ClusterNodeSpec)

	for _, policy := range current.Spec.Nodes {
		previous[policy.Name] = policy

		if len(policy.Labels) > 0 {
			policies[policy.Name] = v1.ClusterNodeSpec{Name: policy.Name, UID: policy.UID, Labels: policy.Labels}
		}
	}

	seen := make(map[string]bool)
	changed := false

	for _, policy := range requested {
		name := policy.Name
		if name == "" || seen[name] {
			return nil, false, errors.New("each node requires a unique name")
		}

		seen[name] = true

		old := previous[name]
		if policy.Labels == nil || maps.Equal(old.Labels, policy.Labels) {
			policy.UID, policy.Labels = old.UID, old.Labels
			policies[name] = policy

			continue
		}

		changed = true

		if len(policy.Labels) == 0 {
			policy.UID, policy.Labels = "", nil
			policies[name] = policy

			continue
		}

		var node *v1.NodeResourceStatus
		if current.Status != nil && current.Status.ResourceInfo != nil {
			node = current.Status.ResourceInfo.NodeResources[name]
		}

		if node == nil || node.UID == "" || (old.UID != "" && old.UID != node.UID) || (policy.UID != "" && policy.UID != node.UID) {
			return nil, false, fmt.Errorf("node %q is missing or has been replaced, refresh its labels", name)
		}

		for key, value := range policy.Labels {
			if !v1.ValidManagedNodeLabel(key, value) {
				return nil, false, fmt.Errorf("invalid or reserved node label %q, use a custom neutree.ai/ key and a valid Kubernetes value", key)
			}

			_, managed := old.Labels[key]
			if _, exists := node.Labels[key]; exists && !managed {
				return nil, false, fmt.Errorf("node %q label %q already exists outside this policy", name, key)
			}
		}

		policy.UID = node.UID
		policies[name] = policy
	}

	if changed {
		for name, old := range previous {
			policy := policies[name]
			if (old.Disable && !policy.Disable) || !sets.New(policy.CordonDevices...).IsSuperset(sets.New(old.CordonDevices...)) {
				return nil, false, fmt.Errorf("preserve scheduling restrictions on %q when editing labels, restore scheduling separately", name)
			}
		}
	}

	next := make([]v1.ClusterNodeSpec, 0, len(policies))

	for _, name := range slices.Sorted(maps.Keys(policies)) {
		policy := policies[name]
		if policy.Disable || len(policy.CordonDevices) > 0 || len(policy.Labels) > 0 {
			next = append(next, policy)
		}
	}

	return next, changed, nil
}
