package cluster

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	corev1 "k8s.io/api/core/v1"
	nodev1 "k8s.io/api/node/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	internalaccelerator "github.com/neutree-ai/neutree/internal/accelerator"
	acceleratormocks "github.com/neutree-ai/neutree/internal/accelerator/mocks"
	plugin "github.com/neutree-ai/neutree/internal/accelerator/plugin"
	"github.com/neutree-ai/neutree/internal/accelerator/resourceparser"
	"github.com/neutree-ai/neutree/internal/deploy"
	"github.com/neutree-ai/neutree/internal/util"
	"github.com/neutree-ai/neutree/pkg/accelerator"
	storagemocks "github.com/neutree-ai/neutree/pkg/storage/mocks"
	appsv1 "k8s.io/api/apps/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

func newNode(name string, schedulable bool, resources map[corev1.ResourceName]resource.Quantity, labels map[string]string) *corev1.Node {
	return newNodeWithAnnotations(name, schedulable, resources, labels, nil)
}

func newNodeWithAnnotations(
	name string,
	schedulable bool,
	resources map[corev1.ResourceName]resource.Quantity,
	labels map[string]string,
	annotations map[string]string,
) *corev1.Node {
	return &corev1.Node{
		TypeMeta: metav1.TypeMeta{
			Kind:       "Node",
			APIVersion: "v1",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:        name,
			Labels:      labels,
			Annotations: annotations,
		},
		Spec: corev1.NodeSpec{
			Unschedulable: !schedulable,
		},
		Status: corev1.NodeStatus{
			Allocatable: resources,
		},
	}
}

func newPod(name, nodeName string, resources map[corev1.ResourceName]resource.Quantity, phase corev1.PodPhase) *corev1.Pod {
	return newPodWithAnnotations(name, nodeName, resources, nil, phase)
}

func newPodWithAnnotations(
	name,
	nodeName string,
	resources map[corev1.ResourceName]resource.Quantity,
	annotations map[string]string,
	phase corev1.PodPhase,
) *corev1.Pod {
	return &corev1.Pod{
		TypeMeta: metav1.TypeMeta{
			Kind:       "Pod",
			APIVersion: "v1",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:        name,
			Annotations: annotations,
		},
		Spec: corev1.PodSpec{
			NodeName: nodeName,
			Containers: []corev1.Container{
				{
					Resources: corev1.ResourceRequirements{
						Requests: resources,
					},
				},
			},
		},
		Status: corev1.PodStatus{
			Phase: phase,
		},
	}
}

func TestNativeKubernetesCluster_SyncNodeResourcesRefreshesReady(t *testing.T) {
	cluster := cordonTestCluster()
	cluster.Status.ResourceInfo = &v1.ClusterResources{
		NodeResources: map[string]*v1.NodeResourceStatus{
			"worker-1": {Ready: ptr.To(true)},
		},
	}
	worker := newNode("worker-1", true, corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("2")}, nil)
	worker.Status.Conditions = []corev1.NodeCondition{{
		Type:   corev1.NodeReady,
		Status: corev1.ConditionFalse,
	}}
	writer := fake.NewClientBuilder().WithObjects(worker).Build()
	state := &ReconcileContext{Ctx: t.Context(), Cluster: cluster, ctrClient: writer}
	reconciler := NewNativeKubernetesClusterReconciler(nil, internalaccelerator.NewManager(), "")

	require.NoError(t, reconciler.syncNodeResources(state))
	require.NotNil(t, cluster.Status.ResourceInfo.NodeResources[worker.Name])
	require.False(t, *cluster.Status.ResourceInfo.NodeResources[worker.Name].Ready)
}

func TestNodeCordonOwnership(t *testing.T) {
	cases := []struct {
		name                           string
		cordoned, managed              bool
		deviceOnly                     bool
		disable                        bool
		wantCordoned, wantAfterCleanup bool
	}{
		{name: "cordon an available node", disable: true, wantCordoned: true},
		{name: "take over an existing cordon on explicit request", cordoned: true, disable: true, wantCordoned: true},
		{name: "leave external maintenance in place", cordoned: true, wantCordoned: true, wantAfterCleanup: true},
		{name: "restore a managed node when the policy is removed", cordoned: true, managed: true},
		{name: "device policy preserves external maintenance", cordoned: true, deviceOnly: true, wantCordoned: true, wantAfterCleanup: true},
		{name: "device policy releases a managed node", cordoned: true, managed: true, deviceOnly: true},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			cluster := cordonTestCluster()
			cluster.Spec.AcceleratorVirtualization.Enabled = false
			node := newNode("worker", !test.cordoned, corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("4")}, map[string]string{corev1.LabelHostname: "worker"})
			if test.deviceOnly {
				cluster.Spec.AcceleratorVirtualization.Enabled = true
				node = cordonWorker("worker")
				node.Labels[plugin.NvidiaGPUVirtualizationLabelKey] = "false"
				node.Spec.Unschedulable = test.cordoned
				cluster.Spec.Nodes = []v1.ClusterNodeSpec{{Name: node.Name, CordonDevices: []string{"GPU-a"}}}
			}
			metav1.SetMetaDataAnnotation(&node.ObjectMeta, "example.com/owner", "operator")
			if test.managed {
				node.Annotations[nodeSchedulerManagedAnnotation] = "true"
			}
			if test.disable {
				cluster.Spec.Nodes = []v1.ClusterNodeSpec{{Name: node.Name, Disable: true}}
			}
			writer := fake.NewClientBuilder().WithObjects(node).Build()
			state := &ReconcileContext{Ctx: t.Context(), Cluster: cluster, ctrClient: writer}
			reconciler := NewNativeKubernetesClusterReconciler(nil, internalaccelerator.NewManager(), "")

			require.NoError(t, reconciler.syncNodeResources(state))
			require.NoError(t, writer.Get(state.Ctx, client.ObjectKeyFromObject(node), node))
			require.Equal(t, test.wantCordoned, node.Spec.Unschedulable)
			if test.disable {
				require.Equal(t, "true", node.Annotations["neutree.ai/node-scheduler-managed"])
			} else {
				require.NotContains(t, node.Annotations, nodeSchedulerManagedAnnotation)
			}
			require.Equal(t, ptr.To(test.wantCordoned), cluster.Status.ResourceInfo.NodeResources[node.Name].Unschedulable)
			if test.deviceOnly {
				require.Equal(t, "GPU-a", node.Annotations["hami.io/device-cordon"])
			}

			require.NoError(t, reconciler.reconcileManagerCleanup(state))
			require.NoError(t, writer.Get(state.Ctx, client.ObjectKeyFromObject(node), node))
			require.Equal(t, test.wantAfterCleanup, node.Spec.Unschedulable)
			require.NotContains(t, node.Annotations, "hami.io/device-cordon")
			require.NotContains(t, node.Annotations, nodeSchedulerManagedAnnotation)
			require.Equal(t, "operator", node.Annotations["example.com/owner"])
		})
	}
}

func TestNodeLabelsPreserveExternalCordon(t *testing.T) {
	cluster := cordonTestCluster()
	cluster.Status.Version = "v1.3.0"
	cluster.Spec.Version = cluster.Status.Version
	cluster.Spec.AcceleratorVirtualization.Enabled = false
	worker := newNode("worker", false, corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("4")}, map[string]string{
		corev1.LabelHostname: "worker", plugin.NvidiaGPUVirtualizationLabelKey: "false",
		"neutree.ai/team": "external", "team": "native",
		"node.neutree.ai/team": "old", "node.neutree.ai/removed": "old",
	})
	cluster.Spec.Nodes = []v1.ClusterNodeSpec{{Name: worker.Name, Labels: map[string]string{"team": "blue", "empty": ""}}}
	writer := fake.NewClientBuilder().WithObjects(worker).Build()
	state := &ReconcileContext{Ctx: t.Context(), Cluster: cluster, ctrClient: writer}
	reconciler := NewNativeKubernetesClusterReconciler(nil, internalaccelerator.NewManager(), "")

	require.NoError(t, reconciler.syncNodeResources(state))
	require.NoError(t, writer.Get(state.Ctx, client.ObjectKeyFromObject(worker), worker))
	require.True(t, worker.Spec.Unschedulable)
	require.NotContains(t, worker.Annotations, nodeSchedulerManagedAnnotation)
	require.Equal(t, map[string]string{
		corev1.LabelHostname: "worker", plugin.NvidiaGPUVirtualizationLabelKey: "false",
		"neutree.ai/team": "external", "team": "native",
		"node.neutree.ai/team": "blue", "node.neutree.ai/empty": "",
	}, worker.Labels)
	require.Equal(t, cluster.Spec.Nodes[0].Labels, cluster.Status.ResourceInfo.NodeResources[worker.Name].Labels)
	version := worker.ResourceVersion
	require.NoError(t, reconciler.syncNodeResources(state))
	require.NoError(t, writer.Get(state.Ctx, client.ObjectKeyFromObject(worker), worker))
	require.Equal(t, version, worker.ResourceVersion)

	require.NoError(t, reconciler.reconcileManagerCleanup(state))
	require.NoError(t, writer.Get(state.Ctx, client.ObjectKeyFromObject(worker), worker))
	require.True(t, worker.Spec.Unschedulable)
	require.Equal(t, map[string]string{
		corev1.LabelHostname: "worker", plugin.NvidiaGPUVirtualizationLabelKey: "false",
		"neutree.ai/team": "external", "team": "native",
	}, worker.Labels)
}

func TestNodeAndDeviceSchedulingAreIndependent(t *testing.T) {
	nodeErr := errors.New("node update conflict")
	readErr := errors.New("cannot read device cordons")
	writeErr := errors.New("device update denied")
	cases := []struct {
		name                       string
		nodeErr, readErr, writeErr error
		wantNodeBlocked            bool
		wantGPU                    string
	}{
		{name: "apply both policies", wantNodeBlocked: true, wantGPU: "GPU-b"},
		{name: "apply GPU policy despite node conflict", nodeErr: nodeErr, wantGPU: "GPU-b"},
		{name: "report live GPU cordon after read failure", readErr: readErr, wantNodeBlocked: true, wantGPU: "GPU-a"},
		{name: "keep node cordon after GPU write failure", writeErr: writeErr, wantNodeBlocked: true, wantGPU: "GPU-a"},
		{name: "report both write failures", nodeErr: nodeErr, writeErr: writeErr, wantGPU: "GPU-a"},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			cluster := cordonTestCluster()
			node := cordonWorker("worker")
			node.Annotations["hami.io/device-cordon"] = "GPU-a"
			cluster.Spec.Nodes = []v1.ClusterNodeSpec{{Name: node.Name, Disable: true, CordonDevices: []string{"GPU-b"}, Labels: map[string]string{"team": "blue"}}}
			writer := fake.NewClientBuilder().WithObjects(node).WithInterceptorFuncs(interceptor.Funcs{
				Get: func(ctx context.Context, reader client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if test.readErr != nil {
						return test.readErr
					}
					return reader.Get(ctx, key, obj, opts...)
				},
				Patch: func(ctx context.Context, writer client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
					updated := obj.(*corev1.Node)
					if updated.Annotations["hami.io/device-cordon"] != "GPU-a" && test.writeErr != nil {
						return test.writeErr
					}
					if updated.Spec.Unschedulable != node.Spec.Unschedulable && test.nodeErr != nil {
						return test.nodeErr
					}
					return writer.Patch(ctx, obj, patch, opts...)
				},
			}).Build()
			state := &ReconcileContext{Ctx: t.Context(), Cluster: cluster, ctrClient: writer}
			reconciler := NewNativeKubernetesClusterReconciler(nil, internalaccelerator.NewManager(), "")

			err := reconciler.syncNodeResources(state)
			if test.nodeErr == nil && test.readErr == nil && test.writeErr == nil {
				require.NoError(t, err)
			}
			require.Equal(t, test.nodeErr != nil, errors.Is(err, nodeErr))
			require.Equal(t, test.readErr != nil, errors.Is(err, readErr))
			require.Equal(t, test.writeErr != nil, errors.Is(err, writeErr))
			nodes := &corev1.NodeList{}
			require.NoError(t, writer.List(state.Ctx, nodes))
			require.Len(t, nodes.Items, 1)
			require.Equal(t, test.wantNodeBlocked, nodes.Items[0].Spec.Unschedulable)
			require.Equal(t, test.wantGPU, nodes.Items[0].Annotations["hami.io/device-cordon"])
			status := cluster.Status.ResourceInfo.NodeResources[node.Name]
			if test.nodeErr != nil {
				require.Equal(t, map[string]string{}, status.Labels)
			} else {
				require.Equal(t, map[string]string{"team": "blue"}, status.Labels)
			}
			require.Equal(t, ptr.To(test.wantNodeBlocked), status.Unschedulable)
			requireDeviceCordons(t, status, test.wantGPU)
		})
	}
}

func cordonWorker(name string) *corev1.Node {
	return newNodeWithAnnotations(name, true, corev1.ResourceList{
		plugin.NvidiaGPUKubernetesResource: resource.MustParse("2"),
	}, map[string]string{
		plugin.NvidiaGPUKubernetesNodeSelectorKey: "Tesla-T4",
		plugin.NvidiaGPUDiscoveryLabelKey:         plugin.NvidiaGPUDiscoveryLabelValue,
		plugin.NvidiaGPUVirtualizationLabelKey:    "true",
	}, map[string]string{
		resourceparser.NeutreeAcceleratorDevicesAnnotation: `[{"uuid":"GPU-a"},{"uuid":"GPU-b"}]`,
	})
}

func requireDeviceCordons(t *testing.T, node *v1.NodeResourceStatus, expected ...string) {
	t.Helper()
	require.NotEmpty(t, node.Devices)
	var actual []string
	for _, device := range node.Devices {
		require.NotNil(t, device.Unschedulable)
		if *device.Unschedulable {
			actual = append(actual, device.UUID)
		}
	}
	require.ElementsMatch(t, expected, actual)
}

func TestDeviceCordonsAfterRediscovery(t *testing.T) {
	cases := []struct {
		name      string
		requested []string
		want      string
	}{
		{name: "replace the cordon and skip removed GPUs", requested: []string{"GPU-b", "GPU-missing"}, want: "GPU-b"},
		{name: "release the last cordon when the policy is removed"},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			cluster := cordonTestCluster()
			node := cordonWorker("worker")
			node.Annotations["hami.io/device-cordon"] = "GPU-a"
			delete(node.Labels, plugin.NvidiaGPUDiscoveryLabelKey)
			if len(test.requested) > 0 {
				cluster.Spec.Nodes = []v1.ClusterNodeSpec{{Name: node.Name, CordonDevices: test.requested}}
			}
			writer := fake.NewClientBuilder().WithObjects(node).Build()
			state := &ReconcileContext{Ctx: t.Context(), Cluster: cluster, ctrClient: writer}
			reconciler := NewNativeKubernetesClusterReconciler(nil, internalaccelerator.NewManager(), "")

			require.NoError(t, reconciler.syncNodeResources(state))
			require.NoError(t, writer.Get(state.Ctx, client.ObjectKeyFromObject(node), node))
			require.Equal(t, "GPU-a", node.Annotations["hami.io/device-cordon"])
			requireDeviceCordons(t, cluster.Status.ResourceInfo.NodeResources[node.Name], "GPU-a")

			node.Labels[plugin.NvidiaGPUDiscoveryLabelKey] = plugin.NvidiaGPUDiscoveryLabelValue
			require.NoError(t, writer.Update(state.Ctx, node))
			require.NoError(t, reconciler.syncNodeResources(state))
			require.NoError(t, writer.Get(state.Ctx, client.ObjectKeyFromObject(node), node))
			status := cluster.Status.ResourceInfo.NodeResources[node.Name]
			require.Len(t, status.Devices, 2)
			if test.want == "" {
				require.NotContains(t, node.Annotations, "hami.io/device-cordon")
				requireDeviceCordons(t, status)
			} else {
				require.Equal(t, test.want, node.Annotations["hami.io/device-cordon"])
				requireDeviceCordons(t, status, test.want)
			}

			version := node.ResourceVersion
			require.NoError(t, reconciler.syncNodeResources(state))
			require.NoError(t, writer.Get(state.Ctx, client.ObjectKeyFromObject(node), node))
			require.Equal(t, version, node.ResourceVersion)
		})
	}
}

func TestSchedulingAndResourceRefreshFailures(t *testing.T) {
	listErr := errors.New("cannot list nodes")
	cases := []struct {
		name        string
		nodeListErr error
		wantApplied bool
	}{
		{name: "cannot read nodes for scheduling", nodeListErr: listErr},
		{name: "pod collection fails after scheduling", wantApplied: true},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			cluster := cordonTestCluster()
			cluster.Status.ResourceInfo = &v1.ClusterResources{NodeResources: map[string]*v1.NodeResourceStatus{
				"worker": {Unschedulable: ptr.To(false), Devices: []*v1.DeviceResource{{UUID: "GPU-a", Unschedulable: ptr.To(false)}}},
			}}
			cluster.Spec.Nodes = []v1.ClusterNodeSpec{{Name: "worker", Disable: true, CordonDevices: []string{"GPU-a"}}}
			worker := cordonWorker("worker")
			writer := fake.NewClientBuilder().WithObjects(worker).WithInterceptorFuncs(interceptor.Funcs{
				List: func(ctx context.Context, reader client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
					switch list.(type) {
					case *corev1.NodeList:
						if test.nodeListErr != nil {
							return test.nodeListErr
						}
					case *corev1.PodList:
						return errors.New("cannot list pods")
					}
					return reader.List(ctx, list, opts...)
				},
			}).Build()
			state := &ReconcileContext{Ctx: t.Context(), Cluster: cluster, ctrClient: writer}
			reconciler := NewNativeKubernetesClusterReconciler(nil, internalaccelerator.NewManager(), "")
			require.ErrorIs(t, reconciler.syncNodeResources(state), test.nodeListErr)
			require.NoError(t, writer.Get(state.Ctx, client.ObjectKeyFromObject(worker), worker))
			require.Equal(t, test.wantApplied, worker.Spec.Unschedulable)
			require.Equal(t, test.wantApplied, worker.Annotations["hami.io/device-cordon"] == "GPU-a")
			previous := cluster.Status.ResourceInfo.NodeResources[worker.Name]
			require.Equal(t, ptr.To(false), previous.Unschedulable)
			require.Len(t, previous.Devices, 1)
			requireDeviceCordons(t, previous)
		})
	}
}

func TestDeviceInventoryReconciliation(t *testing.T) {
	cases := []struct {
		name      string
		inventory string
		policy    *v1.ClusterNodeSpec
		wantError string
	}{
		{name: "new GPU node without a policy"},
		{name: "malformed inventory without a policy", inventory: "{"},
		{name: "node cordon does not need GPU inventory", policy: &v1.ClusterNodeSpec{Name: "waiting", Disable: true}},
		{name: "GPU policy waits for inventory", policy: &v1.ClusterNodeSpec{Name: "waiting", Disable: true, CordonDevices: []string{"GPU-d"}}, wantError: "waiting for Node Agent"},
		{name: "GPU policy rejects malformed inventory", inventory: "{", policy: &v1.ClusterNodeSpec{Name: "waiting", CordonDevices: []string{"GPU-d"}}, wantError: "read device inventory"},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			cluster := cordonTestCluster()
			waiting := cordonWorker("waiting")
			ready := cordonWorker("ready")
			ready.Annotations[resourceparser.NeutreeAcceleratorDevicesAnnotation] = `[{"uuid":"GPU-a"},{"uuid":"GPU-c","memory_mib":15360,"healthy":true}]`
			ready.Annotations["hami.io/device-cordon"] = "GPU-b"
			waiting.Annotations[resourceparser.NeutreeAcceleratorDevicesAnnotation] = test.inventory
			cluster.Status.ResourceInfo = &v1.ClusterResources{NodeResources: map[string]*v1.NodeResourceStatus{
				"gone":    {},
				"ready":   {Devices: []*v1.DeviceResource{{UUID: "GPU-b", Unschedulable: ptr.To(true)}}},
				"waiting": {Devices: []*v1.DeviceResource{{UUID: "GPU-d"}}},
			}}
			if test.policy != nil {
				cluster.Spec.Nodes = []v1.ClusterNodeSpec{*test.policy}
			}
			if test.policy != nil && len(test.policy.CordonDevices) > 0 {
				waiting.Annotations["hami.io/device-cordon"] = "GPU-e"
				cluster.Spec.Nodes = append(cluster.Spec.Nodes, v1.ClusterNodeSpec{Name: "ready", CordonDevices: []string{"GPU-a", "GPU-c"}})
			}
			writer := fake.NewClientBuilder().WithObjects(waiting, ready).Build()
			state := &ReconcileContext{Ctx: t.Context(), Cluster: cluster, ctrClient: writer}
			reconciler := NewNativeKubernetesClusterReconciler(nil, internalaccelerator.NewManager(), "")
			err := reconciler.syncNodeResources(state)
			if test.wantError == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, test.wantError)
			}
			current := cluster.Status.ResourceInfo.NodeResources
			require.NotContains(t, current, "gone")
			require.Empty(t, current["waiting"].Devices)
			require.Equal(t, float64(2), current["waiting"].Allocatable.AcceleratorGroups[v1.AcceleratorTypeNVIDIAGPU].Quantity)
			require.Equal(t, ptr.To(test.policy != nil && test.policy.Disable), current["waiting"].Unschedulable)
			require.Len(t, current["ready"].Devices, 2)
			require.Equal(t, "GPU-c", current["ready"].Devices[1].UUID)
			require.True(t, current["ready"].Devices[1].Health)
			require.Equal(t, int64(15360), current["ready"].Devices[1].Allocatable.MemoryMiB)
			if test.wantError == "" {
				requireDeviceCordons(t, current["ready"])
				return
			}
			requireDeviceCordons(t, current["ready"], "GPU-a", "GPU-c")
			require.NoError(t, writer.Get(state.Ctx, client.ObjectKeyFromObject(waiting), waiting))
			require.Equal(t, "GPU-e", waiting.Annotations["hami.io/device-cordon"])

			waiting.Annotations[resourceparser.NeutreeAcceleratorDevicesAnnotation] = `[{"uuid":"GPU-d"},{"uuid":"GPU-e"}]`
			require.NoError(t, writer.Update(state.Ctx, waiting))
			require.NoError(t, reconciler.syncNodeResources(state))
			requireDeviceCordons(t, cluster.Status.ResourceInfo.NodeResources["waiting"], "GPU-d")
			require.Equal(t, float64(4), cluster.Status.ResourceInfo.Allocatable.AcceleratorGroups[v1.AcceleratorTypeNVIDIAGPU].Quantity)
		})
	}
}

func TestNodeSyncDuringComponentFailure(t *testing.T) {
	cases := []struct {
		name    string
		cordons []string
	}{
		{name: "apply node policy and refresh resources"},
		{name: "report both component and GPU policy errors", cordons: []string{"GPU-a"}},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			cluster := cordonTestCluster()
			cluster.Metadata = &v1.Metadata{Name: "cluster"}
			cluster.Spec.Nodes = []v1.ClusterNodeSpec{{Name: "worker", Disable: true, CordonDevices: test.cordons}}
			worker := cordonWorker("worker")
			worker.Annotations[resourceparser.NeutreeAcceleratorDevicesAnnotation] = "{"
			state := &ReconcileContext{Ctx: t.Context(), Cluster: cluster, ctrClient: fake.NewClientBuilder().WithObjects(worker).Build()}
			store := storagemocks.NewMockStorage(t)
			registryErr := errors.New("registry unavailable")
			store.On("ListImageRegistry", mock.Anything).Return(nil, registryErr)
			reconciler := NewNativeKubernetesClusterReconciler(store, internalaccelerator.NewManager(), "")
			err := reconciler.reconcile(state)
			require.ErrorIs(t, err, registryErr)
			if len(test.cordons) > 0 {
				require.ErrorContains(t, err, "read device inventory on node worker")
			} else {
				require.NotContains(t, err.Error(), "device inventory")
			}
			status := cluster.Status.ResourceInfo.NodeResources["worker"]
			require.Equal(t, ptr.To(true), status.Unschedulable)
			require.Empty(t, status.Devices)
		})
	}
}

func TestSchedulingCleanup(t *testing.T) {
	readErr := errors.New("device read denied")
	patchErr := errors.New("device update denied")
	cases := []struct {
		name      string
		deleting  bool
		deviceErr error
	}{
		{name: "disabling virtualization preserves node policy"},
		{name: "retry a failed release after disabling virtualization", deviceErr: patchErr},
		{name: "deleting the cluster releases both policies", deleting: true},
		{name: "restore node scheduling despite a device read error", deleting: true, deviceErr: readErr},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			cluster := cordonTestCluster()
			cluster.Spec.AcceleratorVirtualization.Enabled = false
			cluster.Spec.Nodes = []v1.ClusterNodeSpec{{Name: "worker", Disable: true, CordonDevices: []string{"GPU-a"}}}
			worker := cordonWorker("worker")
			worker.Spec.Unschedulable = true
			worker.Annotations = map[string]string{"hami.io/device-cordon": "GPU-a", nodeSchedulerManagedAnnotation: "true", "other": "unchanged"}
			delete(worker.Labels, plugin.NvidiaGPUVirtualizationLabelKey)
			removed := cordonWorker("removed")
			removed.Annotations["hami.io/device-cordon"] = "GPU-b"
			delete(removed.Labels, plugin.NvidiaGPUVirtualizationLabelKey)
			unmatched := cordonWorker("unmatched")
			unmatched.Annotations["hami.io/device-cordon"] = "GPU-b"
			delete(unmatched.Labels, plugin.NvidiaGPUDiscoveryLabelKey)
			failure := test.deviceErr
			writer := fake.NewClientBuilder().WithObjects(worker, removed, unmatched).WithInterceptorFuncs(interceptor.Funcs{
				Get: func(ctx context.Context, reader client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if key.Name == worker.Name && failure == readErr {
						return failure
					}
					return reader.Get(ctx, key, obj, opts...)
				},
				Patch: func(ctx context.Context, writer client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
					if obj.GetName() == worker.Name && failure == patchErr {
						return failure
					}
					return writer.Patch(ctx, obj, patch, opts...)
				},
			}).Build()
			state := &ReconcileContext{Ctx: t.Context(), Cluster: cluster, ctrClient: writer}
			reconciler := NewNativeKubernetesClusterReconciler(nil, internalaccelerator.NewManager(), "")
			reconcile := reconciler.syncNodeResources
			if test.deleting {
				reconcile = reconciler.reconcileManagerCleanup
			}
			require.ErrorIs(t, reconcile(state), test.deviceErr)
			failure = nil
			require.NoError(t, writer.Get(state.Ctx, client.ObjectKeyFromObject(removed), removed))
			require.NotContains(t, removed.Annotations, "hami.io/device-cordon")
			require.NoError(t, writer.Get(state.Ctx, client.ObjectKeyFromObject(unmatched), unmatched))
			require.Equal(t, "GPU-b", unmatched.Annotations["hami.io/device-cordon"])
			require.NoError(t, writer.Get(state.Ctx, client.ObjectKeyFromObject(worker), worker))
			require.Equal(t, !test.deleting, worker.Spec.Unschedulable)
			require.Equal(t, !test.deleting, worker.Annotations[nodeSchedulerManagedAnnotation] == "true")
			if test.deviceErr != nil {
				require.Equal(t, "GPU-a", worker.Annotations["hami.io/device-cordon"])
				require.NoError(t, reconcile(state))
				require.NoError(t, writer.Get(state.Ctx, client.ObjectKeyFromObject(worker), worker))
			}
			require.NotContains(t, worker.Annotations, "hami.io/device-cordon")
			require.Equal(t, "unchanged", worker.Annotations["other"])
		})
	}
}

func TestNativeKubernetesCluster_CalculateResource(t *testing.T) {
	cordonedCapacity := &v1.ResourceInfo{
		AcceleratorGroups: map[v1.AcceleratorType]*v1.AcceleratorGroup{
			v1.AcceleratorTypeNVIDIAGPU: {Quantity: 2, ProductGroups: map[v1.AcceleratorProduct]float64{"NVIDIA_A100": 2}},
		},
		CPU:    16,
		Memory: 64,
	}

	tests := []struct {
		name                             string
		acceleratorVirtualizationEnabled bool
		nodes                            []client.Object
		pods                             []client.Object
		expectedResources                v1.ClusterResources
	}{
		{
			name: "Single node with NVIDIA GPU",
			nodes: []client.Object{
				newNode("node-1", true, map[corev1.ResourceName]resource.Quantity{
					plugin.NvidiaGPUKubernetesResource: resource.MustParse("2"),
					corev1.ResourceCPU:                 resource.MustParse("16"),
					corev1.ResourceMemory:              resource.MustParse("64Gi"),
				}, map[string]string{
					plugin.NvidiaGPUKubernetesNodeSelectorKey: "NVIDIA_A100",
				}),
			},
			pods: []client.Object{
				newPod("pod-1", "node-1", map[corev1.ResourceName]resource.Quantity{
					plugin.NvidiaGPUKubernetesResource: resource.MustParse("1"),
					corev1.ResourceCPU:                 resource.MustParse("4"),
					corev1.ResourceMemory:              resource.MustParse("16Gi"),
				}, corev1.PodRunning),
			},
			expectedResources: v1.ClusterResources{
				AcceleratorMetadata: map[v1.AcceleratorType]*v1.AcceleratorMetadata{v1.AcceleratorTypeNVIDIAGPU: {Products: map[v1.AcceleratorProduct]*v1.AcceleratorProductMetadata{"NVIDIA_A100": {PeakFP16TFLOPS: ptr.To(312.0)}}}},
				ResourceStatus: v1.ResourceStatus{
					Allocatable: &v1.ResourceInfo{
						AcceleratorGroups: map[v1.AcceleratorType]*v1.AcceleratorGroup{
							v1.AcceleratorTypeNVIDIAGPU: {
								Quantity: 2,
								ProductGroups: map[v1.AcceleratorProduct]float64{
									"NVIDIA_A100": 2,
								},
							},
						},
						CPU:    16,
						Memory: 64,
					},
					Available: &v1.ResourceInfo{
						AcceleratorGroups: map[v1.AcceleratorType]*v1.AcceleratorGroup{
							v1.AcceleratorTypeNVIDIAGPU: {
								Quantity: 1,
								ProductGroups: map[v1.AcceleratorProduct]float64{
									"NVIDIA_A100": 1,
								},
							},
						},
						CPU:    12,
						Memory: 48,
					},
				},
				NodeResources: map[string]*v1.NodeResourceStatus{
					"node-1": {
						Ready:         ptr.To(false),
						ControlPlane:  ptr.To(false),
						Unschedulable: ptr.To(false),
						ResourceStatus: v1.ResourceStatus{
							Allocatable: &v1.ResourceInfo{
								AcceleratorGroups: map[v1.AcceleratorType]*v1.AcceleratorGroup{
									v1.AcceleratorTypeNVIDIAGPU: {
										Quantity: 2,
										ProductGroups: map[v1.AcceleratorProduct]float64{
											"NVIDIA_A100": 2,
										},
									},
								},
								CPU:    16,
								Memory: 64,
							},
							Available: &v1.ResourceInfo{
								AcceleratorGroups: map[v1.AcceleratorType]*v1.AcceleratorGroup{
									v1.AcceleratorTypeNVIDIAGPU: {
										Quantity: 1,
										ProductGroups: map[v1.AcceleratorProduct]float64{
											"NVIDIA_A100": 1,
										},
									},
								},
								CPU:    12,
								Memory: 48,
							},
						},
					},
				},
			},
		},
		{
			name: "Single node with NVIDIA GPU, Pod is Succeeded",
			nodes: []client.Object{
				newNode("node-1", true, map[corev1.ResourceName]resource.Quantity{
					plugin.NvidiaGPUKubernetesResource: resource.MustParse("2"),
					corev1.ResourceCPU:                 resource.MustParse("16"),
					corev1.ResourceMemory:              resource.MustParse("64Gi"),
				}, map[string]string{
					plugin.NvidiaGPUKubernetesNodeSelectorKey: "NVIDIA_A100",
				}),
			},
			pods: []client.Object{
				newPod("pod-1", "node-1", map[corev1.ResourceName]resource.Quantity{
					plugin.NvidiaGPUKubernetesResource: resource.MustParse("1"),
					corev1.ResourceCPU:                 resource.MustParse("4"),
					corev1.ResourceMemory:              resource.MustParse("16Gi"),
				}, corev1.PodSucceeded), // Succeeded pod should not count against used resources
			},
			expectedResources: v1.ClusterResources{
				AcceleratorMetadata: map[v1.AcceleratorType]*v1.AcceleratorMetadata{v1.AcceleratorTypeNVIDIAGPU: {Products: map[v1.AcceleratorProduct]*v1.AcceleratorProductMetadata{"NVIDIA_A100": {PeakFP16TFLOPS: ptr.To(312.0)}}}},
				ResourceStatus: v1.ResourceStatus{
					Allocatable: &v1.ResourceInfo{
						AcceleratorGroups: map[v1.AcceleratorType]*v1.AcceleratorGroup{
							v1.AcceleratorTypeNVIDIAGPU: {
								Quantity: 2,
								ProductGroups: map[v1.AcceleratorProduct]float64{
									"NVIDIA_A100": 2,
								},
							},
						},
						CPU:    16,
						Memory: 64,
					},
					Available: &v1.ResourceInfo{
						AcceleratorGroups: map[v1.AcceleratorType]*v1.AcceleratorGroup{
							v1.AcceleratorTypeNVIDIAGPU: {
								Quantity: 2,
								ProductGroups: map[v1.AcceleratorProduct]float64{
									"NVIDIA_A100": 2,
								},
							},
						},
						CPU:    16,
						Memory: 64,
					},
				},
				NodeResources: map[string]*v1.NodeResourceStatus{
					"node-1": {
						Ready:         ptr.To(false),
						ControlPlane:  ptr.To(false),
						Unschedulable: ptr.To(false),
						ResourceStatus: v1.ResourceStatus{
							Allocatable: &v1.ResourceInfo{
								AcceleratorGroups: map[v1.AcceleratorType]*v1.AcceleratorGroup{
									v1.AcceleratorTypeNVIDIAGPU: {
										Quantity: 2,
										ProductGroups: map[v1.AcceleratorProduct]float64{
											"NVIDIA_A100": 2,
										},
									},
								},
								CPU:    16,
								Memory: 64,
							},
							Available: &v1.ResourceInfo{
								AcceleratorGroups: map[v1.AcceleratorType]*v1.AcceleratorGroup{
									v1.AcceleratorTypeNVIDIAGPU: {
										Quantity: 2,
										ProductGroups: map[v1.AcceleratorProduct]float64{
											"NVIDIA_A100": 2,
										},
									},
								},
								CPU:    16,
								Memory: 64,
							},
						},
					},
				},
			},
		},
		{
			name: "Single node with NVIDIA GPU, Node is unschedulable",
			nodes: []client.Object{
				newNode("node-1", false, map[corev1.ResourceName]resource.Quantity{
					plugin.NvidiaGPUKubernetesResource: resource.MustParse("2"),
					corev1.ResourceCPU:                 resource.MustParse("16"),
					corev1.ResourceMemory:              resource.MustParse("64Gi"),
				}, map[string]string{
					plugin.NvidiaGPUKubernetesNodeSelectorKey: "NVIDIA_A100",
				}),
			},
			pods: []client.Object{
				newPod("pod-1", "node-1", map[corev1.ResourceName]resource.Quantity{
					plugin.NvidiaGPUKubernetesResource: resource.MustParse("1"),
					corev1.ResourceCPU:                 resource.MustParse("4"),
					corev1.ResourceMemory:              resource.MustParse("16Gi"),
				}, corev1.PodSucceeded), // Succeeded pod should not count against used resources
			},
			expectedResources: v1.ClusterResources{
				AcceleratorMetadata: map[v1.AcceleratorType]*v1.AcceleratorMetadata{
					v1.AcceleratorTypeNVIDIAGPU: {Products: map[v1.AcceleratorProduct]*v1.AcceleratorProductMetadata{"NVIDIA_A100": {PeakFP16TFLOPS: ptr.To(312.0)}}},
				},
				ResourceStatus: v1.ResourceStatus{Allocatable: cordonedCapacity, Available: cordonedCapacity},
				NodeResources: map[string]*v1.NodeResourceStatus{
					"node-1": {
						Ready:          ptr.To(false),
						ControlPlane:   ptr.To(false),
						Unschedulable:  ptr.To(true),
						ResourceStatus: v1.ResourceStatus{Allocatable: cordonedCapacity, Available: cordonedCapacity},
					},
				},
			},
		},
		{
			name:                             "Single node with Neutree NVIDIA vGPU resources",
			acceleratorVirtualizationEnabled: true,
			nodes: []client.Object{
				newNodeWithAnnotations("node-1", true, map[corev1.ResourceName]resource.Quantity{
					plugin.NvidiaGPUKubernetesResource: resource.MustParse("20"),
					corev1.ResourceCPU:                 resource.MustParse("16"),
					corev1.ResourceMemory:              resource.MustParse("64Gi"),
				}, map[string]string{
					plugin.NvidiaGPUKubernetesNodeSelectorKey: "Tesla-T4",
					plugin.NvidiaGPUVirtualizationLabelKey:    "true",
					plugin.NvidiaGPUCountResource:             "2",
				}, map[string]string{
					resourceparser.NeutreeAcceleratorDevicesAnnotation: `[
						{"uuid":"GPU-1","product_model":"Tesla-T4","memory_mib":15360,"healthy":true},
						{"uuid":"GPU-2","product_model":"Tesla-T4","memory_mib":15360,"healthy":true}
					]`,
				}),
			},
			pods: []client.Object{
				newPodWithAnnotations("pod-1", "node-1", map[corev1.ResourceName]resource.Quantity{
					plugin.NvidiaGPUKubernetesResource:       resource.MustParse("1"),
					plugin.NvidiaGPUMemoryPercentageResource: resource.MustParse("100"),
					plugin.NvidiaGPUCoreResource:             resource.MustParse("100"),
					corev1.ResourceCPU:                       resource.MustParse("4"),
					corev1.ResourceMemory:                    resource.MustParse("16Gi"),
				}, map[string]string{
					resourceparser.NeutreeAcceleratorAllocationsAnnotation: `[
						{"uuid":"GPU-1","product":"Tesla-T4","memory_mib":15360,"core_units":100}
					]`,
				}, corev1.PodRunning),
			},
			expectedResources: v1.ClusterResources{
				AcceleratorMetadata: map[v1.AcceleratorType]*v1.AcceleratorMetadata{
					v1.AcceleratorTypeNVIDIAGPU: {
						Products: map[v1.AcceleratorProduct]*v1.AcceleratorProductMetadata{
							"Tesla-T4": {
								MemoryTotalMiB: 15360,
								PeakFP16TFLOPS: ptr.To(65.0),
							},
						},
					},
				},
				ResourceStatus: v1.ResourceStatus{
					Allocatable: &v1.ResourceInfo{
						AcceleratorGroups: map[v1.AcceleratorType]*v1.AcceleratorGroup{
							v1.AcceleratorTypeNVIDIAGPU: {
								Quantity: 2,
								ProductGroups: map[v1.AcceleratorProduct]float64{
									"Tesla-T4": 2,
								},
								Products: map[v1.AcceleratorProduct]*v1.AcceleratorProductResource{
									"Tesla-T4": {
										Quantity: 2,
										Virtualization: &v1.AcceleratorVirtualizationResource{
											MemoryMiB: 30720,
											CoreUnits: 200,
										},
									},
								},
							},
						},
						CPU:    16,
						Memory: 64,
					},
					Available: &v1.ResourceInfo{
						AcceleratorGroups: map[v1.AcceleratorType]*v1.AcceleratorGroup{
							v1.AcceleratorTypeNVIDIAGPU: {
								Quantity: 1,
								ProductGroups: map[v1.AcceleratorProduct]float64{
									"Tesla-T4": 1,
								},
								Products: map[v1.AcceleratorProduct]*v1.AcceleratorProductResource{
									"Tesla-T4": {
										Quantity: 1,
										Virtualization: &v1.AcceleratorVirtualizationResource{
											MemoryMiB: 15360,
											CoreUnits: 100,
										},
									},
								},
							},
						},
						CPU:    12,
						Memory: 48,
					},
				},
				NodeResources: map[string]*v1.NodeResourceStatus{
					"node-1": {
						Ready:         ptr.To(false),
						ControlPlane:  ptr.To(false),
						Unschedulable: ptr.To(false),
						ResourceStatus: v1.ResourceStatus{
							Allocatable: &v1.ResourceInfo{
								AcceleratorGroups: map[v1.AcceleratorType]*v1.AcceleratorGroup{
									v1.AcceleratorTypeNVIDIAGPU: {
										Quantity: 2,
										ProductGroups: map[v1.AcceleratorProduct]float64{
											"Tesla-T4": 2,
										},
										Products: map[v1.AcceleratorProduct]*v1.AcceleratorProductResource{
											"Tesla-T4": {
												Quantity: 2,
												Virtualization: &v1.AcceleratorVirtualizationResource{
													MemoryMiB: 30720,
													CoreUnits: 200,
												},
											},
										},
									},
								},
								CPU:    16,
								Memory: 64,
							},
							Available: &v1.ResourceInfo{
								AcceleratorGroups: map[v1.AcceleratorType]*v1.AcceleratorGroup{
									v1.AcceleratorTypeNVIDIAGPU: {
										Quantity: 1,
										ProductGroups: map[v1.AcceleratorProduct]float64{
											"Tesla-T4": 1,
										},
										Products: map[v1.AcceleratorProduct]*v1.AcceleratorProductResource{
											"Tesla-T4": {
												Quantity: 1,
												Virtualization: &v1.AcceleratorVirtualizationResource{
													MemoryMiB: 15360,
													CoreUnits: 100,
												},
											},
										},
									},
								},
								CPU:    12,
								Memory: 48,
							},
						},
						Devices: []*v1.DeviceResource{
							{
								UUID:          "GPU-1",
								Product:       "Tesla-T4",
								Health:        true,
								Unschedulable: ptr.To(false),
								Allocatable: &v1.DeviceResourcePool{
									MemoryMiB: 15360,
									CoreUnits: 100,
								},
								Available: &v1.DeviceResourcePool{
									MemoryMiB: 0,
									CoreUnits: 0,
								},
							},
							{
								UUID:          "GPU-2",
								Product:       "Tesla-T4",
								Health:        true,
								Unschedulable: ptr.To(false),
								Allocatable: &v1.DeviceResourcePool{
									MemoryMiB: 15360,
									CoreUnits: 100,
								},
								Available: &v1.DeviceResourcePool{
									MemoryMiB: 15360,
									CoreUnits: 100,
								},
							},
						},
					},
				},
			},
		},
		{
			name:                             "NVIDIA node without Neutree annotations uses standard GPU resources",
			acceleratorVirtualizationEnabled: true,
			nodes: []client.Object{
				newNode("node-1", true, map[corev1.ResourceName]resource.Quantity{
					plugin.NvidiaGPUKubernetesResource: resource.MustParse("20"),
					corev1.ResourceCPU:                 resource.MustParse("16"),
					corev1.ResourceMemory:              resource.MustParse("64Gi"),
				}, map[string]string{
					plugin.NvidiaGPUKubernetesNodeSelectorKey: "Tesla-T4",
					plugin.NvidiaGPUVirtualizationLabelKey:    "true",
				}),
			},
			expectedResources: v1.ClusterResources{
				AcceleratorMetadata: map[v1.AcceleratorType]*v1.AcceleratorMetadata{v1.AcceleratorTypeNVIDIAGPU: {Products: map[v1.AcceleratorProduct]*v1.AcceleratorProductMetadata{"Tesla-T4": {PeakFP16TFLOPS: ptr.To(65.0)}}}},
				ResourceStatus: v1.ResourceStatus{
					Allocatable: &v1.ResourceInfo{
						AcceleratorGroups: map[v1.AcceleratorType]*v1.AcceleratorGroup{
							v1.AcceleratorTypeNVIDIAGPU: {
								Quantity: 20,
								ProductGroups: map[v1.AcceleratorProduct]float64{
									"Tesla-T4": 20,
								},
							},
						},
						CPU:    16,
						Memory: 64,
					},
					Available: &v1.ResourceInfo{
						AcceleratorGroups: map[v1.AcceleratorType]*v1.AcceleratorGroup{
							v1.AcceleratorTypeNVIDIAGPU: {
								Quantity: 20,
								ProductGroups: map[v1.AcceleratorProduct]float64{
									"Tesla-T4": 20,
								},
							},
						},
						CPU:    16,
						Memory: 64,
					},
				},
				NodeResources: map[string]*v1.NodeResourceStatus{
					"node-1": {
						Ready:         ptr.To(false),
						ControlPlane:  ptr.To(false),
						Unschedulable: ptr.To(false),
						ResourceStatus: v1.ResourceStatus{
							Allocatable: &v1.ResourceInfo{
								AcceleratorGroups: map[v1.AcceleratorType]*v1.AcceleratorGroup{
									v1.AcceleratorTypeNVIDIAGPU: {
										Quantity: 20,
										ProductGroups: map[v1.AcceleratorProduct]float64{
											"Tesla-T4": 20,
										},
									},
								},
								CPU:    16,
								Memory: 64,
							},
							Available: &v1.ResourceInfo{
								AcceleratorGroups: map[v1.AcceleratorType]*v1.AcceleratorGroup{
									v1.AcceleratorTypeNVIDIAGPU: {
										Quantity: 20,
										ProductGroups: map[v1.AcceleratorProduct]float64{
											"Tesla-T4": 20,
										},
									},
								},
								CPU:    16,
								Memory: 64,
							},
						},
					},
				},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cluster := &NativeKubernetesClusterReconciler{}
			acceleratorMgr := acceleratormocks.NewMockManager(t)
			acceleratorMgr.On("GetAllParsers").Return(map[string]resourceparser.ResourceParser{
				string(v1.AcceleratorTypeNVIDIAGPU): &plugin.GPUResourceParser{},
			}).Maybe()
			cluster.acceleratorMgr = acceleratorMgr
			reconcileCtx := &ReconcileContext{
				Ctx: context.TODO(),
				Cluster: &v1.Cluster{
					Spec: &v1.ClusterSpec{
						AcceleratorVirtualization: &v1.AcceleratorVirtualizationSpec{
							Enabled: tt.acceleratorVirtualizationEnabled,
						},
					},
				},
				ctrClient: fake.NewClientBuilder().
					WithScheme(scheme.Scheme).
					WithObjects(tt.nodes...).
					WithObjects(tt.pods...).
					WithIndex(&corev1.Pod{}, "status.phase", func(obj client.Object) []string {
						pod := obj.(*corev1.Pod)
						return []string{string(pod.Status.Phase)}
					}).
					Build(),
			}

			for _, node := range tt.expectedResources.NodeResources {
				node.Labels = map[string]string{}
			}

			resources, err := cluster.calculateResources(reconcileCtx)
			require.NoError(t, err)
			equal, diff, err := util.JsonEqual(resources, tt.expectedResources)
			require.NoError(t, err)
			require.True(t, equal, "expected resources do not match actual resources: %s", diff)
		})
	}
}

func TestComputeAdditionalComponents_Metrics(t *testing.T) {
	cluster := &NativeKubernetesClusterReconciler{}

	reconcileCtx := &ReconcileContext{
		Cluster: &v1.Cluster{
			Metadata: &v1.Metadata{
				Name:      "test-cluster",
				Workspace: "default",
			},
		},
		kubernetesClusterConfig: &v1.KubernetesClusterConfig{},
	}

	imagePrefix := "test-prefix/"

	tests := []struct {
		name                   string
		metricsRemoteWriteURL  string
		expectedReconcileCount int
		expectedDeleteCount    int
	}{
		{
			name:                   "Valid HTTP URL for metrics",
			metricsRemoteWriteURL:  "http://example.com/metrics",
			expectedReconcileCount: 1,
			expectedDeleteCount:    1,
		},
		{
			name:                   "URL without HTTP/HTTPS scheme for metrics",
			metricsRemoteWriteURL:  "invalid-url",
			expectedReconcileCount: 1,
			expectedDeleteCount:    1,
		},
		{
			name:                   "Empty URL for metrics",
			metricsRemoteWriteURL:  "",
			expectedReconcileCount: 1,
			expectedDeleteCount:    1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cluster.metricsRemoteWriteURL = tt.metricsRemoteWriteURL

			reconcileComps, deleteComps := cluster.ComputeAdditionalComponents(reconcileCtx, imagePrefix)

			if len(reconcileComps) != tt.expectedReconcileCount {
				t.Errorf("expected %d reconcile components, got %d", tt.expectedReconcileCount, len(reconcileComps))
			}
			if len(deleteComps) != tt.expectedDeleteCount {
				t.Errorf("expected %d delete components, got %d", tt.expectedDeleteCount, len(deleteComps))
			}
		})
	}
}

func TestComputeAdditionalComponents_HAMi(t *testing.T) {
	reconciler := &NativeKubernetesClusterReconciler{}
	reconcileCtx := &ReconcileContext{
		Cluster: &v1.Cluster{
			Metadata: &v1.Metadata{
				Name:      "test-cluster",
				Workspace: "default",
			},
			Spec: &v1.ClusterSpec{
				Type: v1.KubernetesClusterType,
				AcceleratorVirtualization: &v1.AcceleratorVirtualizationSpec{
					Enabled: true,
				},
			},
		},
		kubernetesClusterConfig: &v1.KubernetesClusterConfig{},
	}

	reconcileComps, deleteComps := reconciler.ComputeAdditionalComponents(reconcileCtx, "test-prefix/")

	if len(reconcileComps) != 2 {
		t.Fatalf("expected metrics and accelerator virtualization components to be reconciled, got %d components", len(reconcileComps))
	}
	if len(deleteComps) != 0 {
		t.Fatalf("expected no component deletions when accelerator virtualization is enabled, got %d components", len(deleteComps))
	}
}

func TestKubernetesReconcileDeleteCleansAcceleratorVirtualizationNodeScope(t *testing.T) {
	cluster := &v1.Cluster{
		Metadata: &v1.Metadata{Name: "test-cluster", Workspace: "default"},
		Status:   &v1.ClusterStatus{Phase: v1.ClusterPhaseDeleting},
		Spec: &v1.ClusterSpec{
			Type: v1.KubernetesClusterType,
			AcceleratorVirtualization: &v1.AcceleratorVirtualizationSpec{
				Enabled: true,
			},
		},
	}
	namespace := &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name: util.ClusterNamespace(cluster),
		},
	}
	gpuNode := newNodeWithAnnotations("gpu-node", true, nil, map[string]string{
		plugin.NvidiaGPUVirtualizationLabelKey: "true",
	}, map[string]string{
		accelerator.NeutreeOwnerAnnotation:                 "true",
		"hami.io/node-nvidia-register":                     `[{"id":"GPU-delete-path"}]`,
		resourceparser.NeutreeAcceleratorDevicesAnnotation: `[{"uuid":"GPU-delete-path"}]`,
	})
	metricsClusterRole := newUnstructuredObject("rbac.authorization.k8s.io/v1", "ClusterRole",
		"", "vmagent-node-reader-test")
	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme.Scheme).
		WithObjects(namespace, gpuNode, metricsClusterRole).
		Build()
	setLastAppliedConfig(t, fakeClient, namespace.Name, cluster.Metadata.Name, "metrics",
		[]unstructured.Unstructured{*metricsClusterRole})
	acceleratorMgr := acceleratormocks.NewMockManager(t)
	acceleratorMgr.On("SupportPlugins").Return([]string{string(v1.AcceleratorTypeNVIDIAGPU)})
	acceleratorMgr.On("GetPlugin", string(v1.AcceleratorTypeNVIDIAGPU)).
		Return(testVirtualizationPlugin{}, true)
	reconciler := &NativeKubernetesClusterReconciler{
		acceleratorMgr: acceleratorMgr,
	}
	reconcileCtx := &ReconcileContext{
		Ctx:                     context.TODO(),
		Cluster:                 cluster,
		clusterNamespace:        util.ClusterNamespace(cluster),
		kubernetesClusterConfig: &v1.KubernetesClusterConfig{},
		ctrClient:               fakeClient,
	}

	err := reconciler.reconcileDelete(reconcileCtx)

	require.ErrorContains(t, err, "metrics resources are not fully deleted")

	gotNode := &corev1.Node{}
	require.NoError(t, fakeClient.Get(context.TODO(), client.ObjectKey{Name: "gpu-node"}, gotNode))
	require.NotContains(t, gotNode.Labels, plugin.NvidiaGPUVirtualizationLabelKey)
	require.NotContains(t, gotNode.Annotations, "hami.io/node-nvidia-register")
	require.NotContains(t, gotNode.Annotations, resourceparser.NeutreeAcceleratorDevicesAnnotation)

	gotClusterRole := newUnstructuredObject("rbac.authorization.k8s.io/v1", "ClusterRole",
		"", "vmagent-node-reader-test")
	require.Error(t, fakeClient.Get(context.TODO(), client.ObjectKey{Name: "vmagent-node-reader-test"}, gotClusterRole))

	gotNamespace := &corev1.Namespace{}
	require.NoError(t, fakeClient.Get(context.TODO(), client.ObjectKey{Name: namespace.Name}, gotNamespace))

	err = reconciler.reconcileDelete(reconcileCtx)

	require.ErrorContains(t, err, "waiting for namespace deletion")
	require.Error(t, fakeClient.Get(context.TODO(), client.ObjectKey{Name: namespace.Name}, gotNamespace))
}

func TestKubernetesReconcileDeleteCleansAcceleratorVirtualizationNodeScopeFromStatus(t *testing.T) {
	cluster := &v1.Cluster{
		Metadata: &v1.Metadata{Name: "test-cluster", Workspace: "default"},
		Spec: &v1.ClusterSpec{
			Type: v1.KubernetesClusterType,
			AcceleratorVirtualization: &v1.AcceleratorVirtualizationSpec{
				Enabled: false,
			},
		},
		Status: &v1.ClusterStatus{
			ComponentStatus: map[string]*v1.ComponentStatus{
				v1.ComponentStatusAcceleratorVirtualizationKey: {
					Phase:   v1.ComponentPhaseReady,
					Managed: true,
				},
			},
		},
	}
	namespace := &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name: util.ClusterNamespace(cluster),
		},
	}
	gpuNode := newNodeWithAnnotations("gpu-node", true, nil, map[string]string{
		plugin.NvidiaGPUVirtualizationLabelKey: "true",
	}, map[string]string{
		"hami.io/node-nvidia-register":                     `[{"id":"GPU-delete-status"}]`,
		resourceparser.NeutreeAcceleratorDevicesAnnotation: `[{"uuid":"GPU-delete-status"}]`,
	})
	metricsClusterRole := newUnstructuredObject("rbac.authorization.k8s.io/v1", "ClusterRole",
		"", "vmagent-node-reader-test")
	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme.Scheme).
		WithObjects(namespace, gpuNode, metricsClusterRole).
		Build()
	setLastAppliedConfig(t, fakeClient, namespace.Name, cluster.Metadata.Name, "metrics",
		[]unstructured.Unstructured{*metricsClusterRole})
	acceleratorMgr := acceleratormocks.NewMockManager(t)
	acceleratorMgr.On("SupportPlugins").Return([]string{string(v1.AcceleratorTypeNVIDIAGPU)})
	acceleratorMgr.On("GetPlugin", string(v1.AcceleratorTypeNVIDIAGPU)).
		Return(testVirtualizationPlugin{}, true)
	reconciler := &NativeKubernetesClusterReconciler{
		acceleratorMgr: acceleratorMgr,
	}
	reconcileCtx := &ReconcileContext{
		Ctx:                     context.TODO(),
		Cluster:                 cluster,
		clusterNamespace:        util.ClusterNamespace(cluster),
		kubernetesClusterConfig: &v1.KubernetesClusterConfig{},
		ctrClient:               fakeClient,
	}

	err := reconciler.reconcileDelete(reconcileCtx)

	require.ErrorContains(t, err, "metrics resources are not fully deleted")

	gotNode := &corev1.Node{}
	require.NoError(t, fakeClient.Get(context.TODO(), client.ObjectKey{Name: "gpu-node"}, gotNode))
	require.NotContains(t, gotNode.Labels, plugin.NvidiaGPUVirtualizationLabelKey)
	require.NotContains(t, gotNode.Annotations, "hami.io/node-nvidia-register")
	require.NotContains(t, gotNode.Annotations, resourceparser.NeutreeAcceleratorDevicesAnnotation)
}

func newUnstructuredObject(apiVersion, kind, namespace, name string) *unstructured.Unstructured {
	obj := &unstructured.Unstructured{}
	obj.SetAPIVersion(apiVersion)
	obj.SetKind(kind)
	obj.SetNamespace(namespace)
	obj.SetName(name)

	return obj
}

func setLastAppliedConfig(
	t *testing.T,
	ctrlClient client.Client,
	namespace,
	resourceName,
	componentName string,
	objs []unstructured.Unstructured,
) {
	t.Helper()

	config, err := json.Marshal(objs)
	require.NoError(t, err)
	require.NoError(t, deploy.NewConfigStore(ctrlClient).Set(context.TODO(),
		namespace, resourceName, componentName, string(config), nil))
}

type testVirtualizationPlugin struct{}

func (testVirtualizationPlugin) Handle() plugin.AcceleratorPluginHandle {
	return nil
}

func (testVirtualizationPlugin) Resource() string {
	return string(v1.AcceleratorTypeNVIDIAGPU)
}

func (testVirtualizationPlugin) Type() string {
	return plugin.InternalPluginType
}

func (testVirtualizationPlugin) ResolveClusterVirtualizationConfig(
	context.Context,
	*v1.Cluster,
) (*accelerator.VirtualizationConfig, error) {
	return &accelerator.VirtualizationConfig{
		Supported: true,
		NodeScopeLabel: accelerator.VirtualizationNodeScopeLabel{
			Key:           plugin.NvidiaGPUVirtualizationLabelKey,
			EnabledValue:  "true",
			DisabledValue: "false",
		},
	}, nil
}

func TestKubernetesAcceleratorOperatorUsesRegisteredFactory(t *testing.T) {
	for _, tc := range []struct {
		name, acceleratorType            string
		managed, wantOperator, wantError bool
		hasGPU, deleting, matchError     bool
	}{
		{name: "GPU factory runs without managed dependencies", acceleratorType: accelerator.NvidiaAcceleratorType, hasGPU: true, wantOperator: true},
		{name: "managed driver failure reported", acceleratorType: accelerator.NvidiaAcceleratorType, managed: true, hasGPU: true, wantOperator: true, wantError: true},
		{name: "delete state after GPU discovery disappears", deleting: true},
		{name: "discovery failure does not select Legacy", matchError: true},
		{name: "no discovered GPU keeps Legacy", acceleratorType: accelerator.NvidiaAcceleratorType},
		{name: "hardware discovery overrides configured type", acceleratorType: v1.AcceleratorTypeAMDGPU.String(), hasGPU: true, wantOperator: true},
		{name: "unregistered factory remains Legacy", acceleratorType: v1.AcceleratorTypeAMDGPU.String()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			scheme := runtime.NewScheme()
			require.NoError(t, corev1.AddToScheme(scheme))
			require.NoError(t, appsv1.AddToScheme(scheme))
			require.NoError(t, nodev1.AddToScheme(scheme))
			scheme.AddKnownTypeWithName(schema.GroupVersionKind{Group: "nvidia.com", Version: "v1", Kind: "ClusterPolicy"}, &unstructured.Unstructured{})
			scheme.AddKnownTypeWithName(schema.GroupVersionKind{Group: "nvidia.com", Version: "v1", Kind: "ClusterPolicyList"}, &unstructured.UnstructuredList{})
			var objects []client.Object
			if tc.deleting {
				objects = append(objects, &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "gpu-1", Annotations: map[string]string{accelerator.NeutreeOwnerAnnotation: "true"}, Labels: map[string]string{accelerator.NvidiaGPUClientLabel: "false"}}})
			}
			if tc.hasGPU {
				objects = append(objects, &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "gpu-1", Labels: map[string]string{accelerator.NvidiaGPUDiscoveryLabelKey: "true"}}})
			}
			if tc.managed {
				objects = append(objects, &unstructured.Unstructured{Object: map[string]interface{}{
					"apiVersion": "nvidia.com/v1", "kind": "ClusterPolicy", "metadata": map[string]interface{}{"name": "policy"},
					"spec": map[string]interface{}{"driver": map[string]interface{}{"enabled": true}, "toolkit": map[string]interface{}{"enabled": true}},
				}})
			}
			ctrlClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).WithInterceptorFuncs(interceptor.Funcs{
				List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
					if tc.matchError {
						return errors.New("node discovery denied")
					}
					return c.List(ctx, list, opts...)
				},
			}).Build()
			reconcileCtx := &ReconcileContext{Ctx: context.Background(), ctrClient: ctrlClient, Cluster: &v1.Cluster{
				Metadata: &v1.Metadata{Name: "cluster", Workspace: "workspace"},
				Spec:     &v1.ClusterSpec{Type: v1.KubernetesClusterType, Config: &v1.ClusterConfig{AcceleratorType: ptr.To(tc.acceleratorType)}},
			}}
			reconciler := &NativeKubernetesClusterReconciler{acceleratorMgr: internalaccelerator.NewManager()}
			if tc.deleting {
				reconcileCtx.clusterNamespace = "test"
				reconcileCtx.kubernetesClusterConfig = &v1.KubernetesClusterConfig{}
				require.NoError(t, reconciler.deleteClusterComponents(reconcileCtx))
				node := &corev1.Node{}
				require.NoError(t, ctrlClient.Get(reconcileCtx.Ctx, client.ObjectKey{Name: "gpu-1"}, node))
				require.NotContains(t, node.Annotations, accelerator.NeutreeOwnerAnnotation)
				require.Equal(t, "false", node.Labels[accelerator.NvidiaGPUClientLabel])
				return
			}
			err := reconciler.reconcileAcceleratorOperators(reconcileCtx)
			if tc.matchError {
				require.ErrorContains(t, err, "node discovery denied")
				require.Nil(t, reconcileCtx.acceleratorOperators, "failed MatchCluster cannot be published as a Legacy selection")
				return
			}
			if tc.wantError {
				require.ErrorContains(t, err, "gpu-1 has no driver Pod")
			} else {
				require.NoError(t, err)
			}
			if tc.wantOperator {
				require.Len(t, reconcileCtx.acceleratorOperators, 1)
			} else {
				require.Empty(t, reconcileCtx.acceleratorOperators)
			}
		})
	}
}

func TestKubernetesDeleteWaitsForRuntimeClassDependents(t *testing.T) {
	for _, tc := range []struct {
		name, componentName string
		namespaceGone       bool
	}{
		{name: "wait for Metrics", componentName: "metrics"},
		{name: "wait for Hami", componentName: "hami"},
		{name: "namespace already gone", namespaceGone: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cluster := &v1.Cluster{Metadata: &v1.Metadata{Name: "cluster", Workspace: "workspace"}, Spec: &v1.ClusterSpec{Type: v1.KubernetesClusterType, AcceleratorVirtualization: &v1.AcceleratorVirtualizationSpec{Enabled: true}}}
			namespace := util.ClusterNamespace(cluster)
			objects := []client.Object{}
			if !tc.namespaceGone {
				objects = append(objects, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}})
			}
			workload := newUnstructuredObject("apps/v1", "DaemonSet", namespace, "dependent-agent")
			if tc.componentName != "" {
				workload.SetFinalizers([]string{"example.com/drain"})
				objects = append(objects, workload)
			}
			ctrlClient := fake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(objects...).Build()
			require.NoError(t, accelerator.EnsureRuntimeClass(context.Background(), ctrlClient, cluster, nil))
			if tc.componentName != "" {
				setLastAppliedConfig(t, ctrlClient, namespace, cluster.GetName(), tc.componentName, []unstructured.Unstructured{*workload})
			}
			manager := acceleratormocks.NewMockManager(t)
			manager.On("SupportPlugins").Return([]string{accelerator.NvidiaAcceleratorType})
			manager.On("GetPlugin", accelerator.NvidiaAcceleratorType).Return(&testNvidiaVirtualizationOperatorPlugin{}, true)
			reconciler := &NativeKubernetesClusterReconciler{acceleratorMgr: manager}
			reconcileCtx := &ReconcileContext{Ctx: context.Background(), Cluster: cluster, ctrClient: ctrlClient, clusterNamespace: namespace, kubernetesClusterConfig: &v1.KubernetesClusterConfig{}}
			if tc.namespaceGone {
				require.NoError(t, reconciler.reconcileDelete(reconcileCtx))
			} else {
				err := reconciler.deleteClusterComponents(reconcileCtx)
				require.ErrorContains(t, err, "resources are not fully deleted")
				require.NoError(t, ctrlClient.Get(reconcileCtx.Ctx, client.ObjectKey{Name: accelerator.NeutreeNvidiaRuntimeClass}, &nodev1.RuntimeClass{}))
				require.Error(t, reconciler.deleteClusterComponents(reconcileCtx), "a terminating dependency must keep the RuntimeClass")
				require.NoError(t, ctrlClient.Get(reconcileCtx.Ctx, client.ObjectKeyFromObject(workload), workload))
				workload.SetFinalizers(nil)
				require.NoError(t, ctrlClient.Update(reconcileCtx.Ctx, workload))
				require.NoError(t, reconciler.deleteClusterComponents(reconcileCtx))
			}
			require.True(t, apierrors.IsNotFound(ctrlClient.Get(reconcileCtx.Ctx, client.ObjectKey{Name: accelerator.NeutreeNvidiaRuntimeClass}, &nodev1.RuntimeClass{})))
		})
	}
}

// Retain real Operator construction while supplying the virtualization scope locally.
type testNvidiaVirtualizationOperatorPlugin struct{ plugin.GPUAcceleratorPlugin }

func (testNvidiaVirtualizationOperatorPlugin) ResolveClusterVirtualizationConfig(ctx context.Context, cluster *v1.Cluster) (*accelerator.VirtualizationConfig, error) {
	return testVirtualizationPlugin{}.ResolveClusterVirtualizationConfig(ctx, cluster)
}
