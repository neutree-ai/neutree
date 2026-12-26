package cluster

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/internal/util"
)

func TestManagedNodeLabels(t *testing.T) {
	const key = "neutree.ai/team"
	cluster := &v1.Cluster{ID: 15, Spec: &v1.ClusterSpec{}}
	manager := util.ClusterNamespace(cluster) + "-labels-uid"
	owned := metav1.ManagedFieldsEntry{
		Manager: manager, FieldsType: "FieldsV1", APIVersion: "v1", Operation: metav1.ManagedFieldsOperationUpdate,
		FieldsV1: &metav1.FieldsV1{Raw: []byte(`{"f:metadata":{"f:labels":{"f:neutree.ai/team":{}}}}`)},
	}
	external := owned
	external.Manager = "external"

	for _, test := range []struct {
		name     string
		owners   []metav1.ManagedFieldsEntry
		policy   v1.ClusterNodeSpec
		want     string
		conflict bool
		stale    bool
	}{
		{name: "remove owned only", owners: []metav1.ManagedFieldsEntry{owned}},
		{name: "shared ownership", owners: []metav1.ManagedFieldsEntry{external, owned}, want: "before"},
		{name: "externally changed", owners: []metav1.ManagedFieldsEntry{external},
			policy: v1.ClusterNodeSpec{UID: "uid", Labels: map[string]string{key: "new"}}, want: "before", conflict: true},
		{name: "same name replacement", policy: v1.ClusterNodeSpec{UID: "old", Labels: map[string]string{key: "new"}}, want: "before", conflict: true},
		{name: "update owned", owners: []metav1.ManagedFieldsEntry{owned},
			policy: v1.ClusterNodeSpec{UID: "uid", Labels: map[string]string{key: "new"}}, want: "new"},
		{name: "concurrent node update preserves observed labels", owners: []metav1.ManagedFieldsEntry{owned},
			policy: v1.ClusterNodeSpec{UID: "uid", Labels: map[string]string{key: "new"}}, want: "before", stale: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{
				Name: "worker", UID: "uid", ManagedFields: test.owners,
				Labels: map[string]string{key: "before", "neutree.ai/external": "original", corev1.LabelHostname: "host"},
			}}
			writer := fake.NewClientBuilder().WithObjects(node).Build()
			ctx := context.Background()
			require.NoError(t, writer.Get(ctx, client.ObjectKeyFromObject(node), node))
			if test.stale {
				latest := node.DeepCopy()
				latest.Spec.Unschedulable = true
				require.NoError(t, writer.Update(ctx, latest))
			}
			err := reconcileNodeLabels(ctx, writer, cluster, node, test.policy)
			if test.stale {
				require.True(t, apierrors.IsConflict(err), "%v", err)
			} else if test.conflict {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}

			var result corev1.Node
			require.NoError(t, writer.Get(ctx, client.ObjectKeyFromObject(node), &result))
			want := map[string]string{"neutree.ai/external": "original", corev1.LabelHostname: "host"}
			if test.want != "" {
				want[key] = test.want
			}
			require.Equal(t, want, result.Labels)
			require.Equal(t, result.Labels, node.Labels)
			require.Equal(t, test.stale, result.Spec.Unschedulable)
		})
	}
}
