package cluster

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/internal/util"
)

func ownedNodeLabels(node *corev1.Node, manager string) (map[string]bool, error) {
	owners := make(map[string]bool)

	for _, entry := range node.ManagedFields {
		if entry.Subresource != "" || entry.FieldsV1 == nil {
			continue
		}

		var fields struct {
			Metadata struct {
				Labels map[string]json.RawMessage `json:"f:labels"`
			} `json:"f:metadata"`
		}

		if err := json.Unmarshal(entry.FieldsV1.Raw, &fields); err != nil {
			return nil, fmt.Errorf("read node label ownership: %w", err)
		}

		for field := range fields.Metadata.Labels {
			key, ok := strings.CutPrefix(field, "f:")
			if !ok || !v1.ValidManagedNodeLabel(key, "") {
				continue
			}

			if _, found := owners[key]; !found || entry.Manager != manager {
				owners[key] = entry.Manager == manager
			}
		}
	}

	return owners, nil
}

func reconcileNodeLabels(ctx context.Context, writer client.Client, cluster *v1.Cluster, node *corev1.Node, policy v1.ClusterNodeSpec) error {
	if len(policy.Labels) > 0 && (node.UID == "" || policy.UID != string(node.UID)) {
		return errors.New("node identity changed, clear the label policy and select the node again")
	}

	manager := util.ClusterNamespace(cluster) + "-labels-" + string(node.UID)

	owners, err := ownedNodeLabels(node, manager)
	if err != nil {
		return err
	}

	updated := node.DeepCopy()
	var failures []error

	for key, managed := range owners {
		if _, wanted := policy.Labels[key]; managed && !wanted {
			delete(updated.Labels, key)
		}
	}

	for key, value := range policy.Labels {
		actual, exists := node.Labels[key]
		if !v1.ValidManagedNodeLabel(key, value) || (exists && !owners[key]) {
			failures = append(failures, fmt.Errorf("label %q is reserved or managed elsewhere", key))
			continue
		}

		if exists && actual == value {
			continue
		}

		if updated.Labels == nil {
			updated.Labels = make(map[string]string)
		}

		updated.Labels[key] = value
	}

	if !maps.Equal(node.Labels, updated.Labels) {
		patch := client.MergeFromWithOptions(node, client.MergeFromWithOptimisticLock{})
		if err := writer.Patch(ctx, updated, patch, client.FieldOwner(manager)); err != nil {
			failures = append(failures, fmt.Errorf("patch node labels: %w", err))
		} else {
			*node = *updated
		}
	}

	return errors.Join(failures...)
}

func syncNodeLabels(ctx context.Context, rc *ReconcileContext, nodes []corev1.Node, policies []v1.ClusterNodeSpec) (map[string]string, error) {
	desired := make(map[string]v1.ClusterNodeSpec)

	for _, policy := range policies {
		if len(policy.Labels) > 0 {
			desired[policy.Name] = policy
		}
	}

	var errs []error
	failures := make(map[string]string)

	for index := range nodes {
		node := &nodes[index]
		policy := desired[node.Name]
		delete(desired, node.Name)

		if err := reconcileNodeLabels(ctx, rc.ctrClient, rc.Cluster, node, policy); err != nil {
			failures[node.Name] = err.Error()
			errs = append(errs, fmt.Errorf("sync labels on node %s: %w", node.Name, err))
		}
	}

	for name := range desired {
		failures[name] = "node not found"

		errs = append(errs, fmt.Errorf("sync labels: node %s not found", name))
	}

	return failures, errors.Join(errs...)
}
