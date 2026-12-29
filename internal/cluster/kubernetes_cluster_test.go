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

func TestNodeCordonReconcileAndCleanup(t *testing.T) {
	cluster := cordonTestCluster()
	cluster.Spec.AcceleratorVirtualization.Enabled = false
	cpu := corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("4")}
	manual := newNode("manual", false, cpu, map[string]string{corev1.LabelHostname: "manual"})
	alreadyCordoned := newNode("already-cordoned", false, cpu, map[string]string{corev1.LabelHostname: "already-cordoned"})
	worker := newNode("worker", true, cpu, map[string]string{corev1.LabelHostname: "worker"})
	worker.Annotations = map[string]string{"example.com/owner": "operator"}
	cluster.Spec.Nodes = []v1.ClusterNodeSpec{
		{Name: "worker", Disable: true},
		{Name: alreadyCordoned.Name, Disable: true},
		{Name: "missing", Disable: true},
	}
	writer := fake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(manual, alreadyCordoned, worker).Build()
	state := &ReconcileContext{Ctx: context.Background(), Cluster: cluster, ctrClient: writer}
	reconciler := NewNativeKubernetesClusterReconciler(nil, internalaccelerator.NewManager(), "")
	require.NoError(t, reconciler.syncNodeResources(state))
	require.NotContains(t, cluster.Status.ResourceInfo.NodeResources, "missing")
	for _, node := range []*corev1.Node{manual, alreadyCordoned, worker} {
		require.NoError(t, writer.Get(state.Ctx, client.ObjectKeyFromObject(node), node))
	}
	require.True(t, manual.Spec.Unschedulable)
	require.Equal(t, ptr.To(true), cluster.Status.ResourceInfo.NodeResources[manual.Name].Unschedulable)
	require.True(t, alreadyCordoned.Spec.Unschedulable)
	require.Equal(t, "true", alreadyCordoned.Annotations[nodeSchedulerManagedAnnotation])
	require.True(t, worker.Spec.Unschedulable)
	require.Equal(t, "true", worker.Annotations["neutree.ai/node-scheduler-managed"])
	require.NoError(t, reconciler.reconcileManagerCleanup(state))
	require.NoError(t, writer.Get(state.Ctx, client.ObjectKeyFromObject(manual), manual))
	require.True(t, manual.Spec.Unschedulable)
	require.NoError(t, writer.Get(state.Ctx, client.ObjectKeyFromObject(alreadyCordoned), alreadyCordoned))
	require.False(t, alreadyCordoned.Spec.Unschedulable)
	require.NotContains(t, alreadyCordoned.Annotations, nodeSchedulerManagedAnnotation)
	require.NoError(t, writer.Get(state.Ctx, client.ObjectKeyFromObject(worker), worker))
	require.False(t, worker.Spec.Unschedulable)
	require.NotContains(t, worker.Annotations, nodeSchedulerManagedAnnotation)
	require.Equal(t, "operator", worker.Annotations["example.com/owner"])
}

func TestNodeCordonSupportsOldVersions(t *testing.T) {
	cluster := cordonTestCluster()
	cluster.Status.Version = "v1.3.0"
	cluster.Spec.Version = cluster.Status.Version
	worker := newNode("worker", true, corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("4")}, map[string]string{plugin.NvidiaGPUDiscoveryLabelKey: "true"})
	cluster.Spec.Nodes = []v1.ClusterNodeSpec{{Name: worker.Name, Disable: true}}
	writer := fake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(worker).Build()
	state := &ReconcileContext{Ctx: t.Context(), Cluster: cluster, ctrClient: writer}
	reconciler := NewNativeKubernetesClusterReconciler(nil, internalaccelerator.NewManager(), "")
	require.NoError(t, reconciler.syncNodeResources(state))
	require.True(t, *cluster.Status.ResourceInfo.NodeResources[worker.Name].Unschedulable)
	cluster.Spec.Nodes = nil
	require.NoError(t, reconciler.syncNodeResources(state))
	require.False(t, *cluster.Status.ResourceInfo.NodeResources[worker.Name].Unschedulable)
}

func TestNodeAndDeviceSchedulingAreIndependent(t *testing.T) {
	nodeConflict := errors.New("node update conflict")
	deviceDenied := errors.New("device update denied")
	for _, test := range []struct {
		name               string
		disableNode        bool
		managed            bool
		wantNodeBlocked    bool
		wantDeviceBlocked  bool
		nodeErr, deviceErr error
	}{
		{name: "device-only policy preserves external node cordon", wantNodeBlocked: true, wantDeviceBlocked: true},
		{name: "restore managed node despite device error", managed: true, deviceErr: deviceDenied},
		{name: "restore device despite node error", disableNode: true, nodeErr: nodeConflict},
		{name: "report both failures", disableNode: true, wantDeviceBlocked: true, nodeErr: nodeConflict, deviceErr: deviceDenied},
	} {
		t.Run(test.name, func(t *testing.T) {
			cluster := cordonTestCluster()
			worker := cordonWorker("worker")
			worker.Spec.Unschedulable = !test.disableNode
			if test.managed {
				worker.Annotations[nodeSchedulerManagedAnnotation] = "true"
			}
			nodeSpec := v1.ClusterNodeSpec{Name: worker.Name, Disable: test.disableNode}
			if test.disableNode {
				worker.Annotations["hami.io/device-cordon"] = "GPU-a"
			} else {
				nodeSpec.CordonDevices = []string{"GPU-a"}
			}
			cluster.Spec.Nodes = []v1.ClusterNodeSpec{nodeSpec}
			builder := fake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(worker)
			builder.WithInterceptorFuncs(interceptor.Funcs{
				Patch: func(ctx context.Context, writer client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
					updated, ok := obj.(*corev1.Node)
					require.True(t, ok)
					if updated.Spec.Unschedulable != worker.Spec.Unschedulable && test.nodeErr != nil {
						return test.nodeErr
					}
					if updated.Annotations["hami.io/device-cordon"] != worker.Annotations["hami.io/device-cordon"] && test.deviceErr != nil {
						return test.deviceErr
					}
					return writer.Patch(ctx, obj, patch, opts...)
				},
			})
			state := &ReconcileContext{Ctx: t.Context(), Cluster: cluster, ctrClient: builder.Build()}
			reconciler := NewNativeKubernetesClusterReconciler(nil, internalaccelerator.NewManager(), "")
			err := reconciler.syncNodeResources(state)
			require.Equal(t, test.nodeErr != nil, errors.Is(err, nodeConflict))
			require.Equal(t, test.deviceErr != nil, errors.Is(err, deviceDenied))
			require.NoError(t, state.ctrClient.Get(state.Ctx, client.ObjectKeyFromObject(worker), worker))
			require.Equal(t, test.wantNodeBlocked, worker.Spec.Unschedulable)
			if !test.disableNode {
				require.NotContains(t, worker.Annotations, nodeSchedulerManagedAnnotation)
			}
			status := cluster.Status.ResourceInfo.NodeResources[worker.Name]
			require.Equal(t, ptr.To(worker.Spec.Unschedulable), status.Unschedulable)

			require.Equal(t, test.wantDeviceBlocked, worker.Annotations["hami.io/device-cordon"] == "GPU-a")
			require.Equal(t, ptr.To(test.wantDeviceBlocked), status.Devices[0].Unschedulable)
			if test.nodeErr == nil && test.deviceErr == nil {
				require.NoError(t, err)
			}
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

func TestNodeManagerDeviceCordonObservation(t *testing.T) {
	cluster := cordonTestCluster()
	worker := newNodeWithAnnotations("worker", true, corev1.ResourceList{
		plugin.NvidiaGPUKubernetesResource: resource.MustParse("2"),
	}, map[string]string{
		plugin.NvidiaGPUKubernetesNodeSelectorKey: "Tesla-T4",
		plugin.NvidiaGPUDiscoveryLabelKey:         plugin.NvidiaGPUDiscoveryLabelValue,
		plugin.NvidiaGPUVirtualizationLabelKey:    "true",
	}, map[string]string{
		resourceparser.NeutreeAcceleratorDevicesAnnotation: `[{"id":"GPU-a","memory_mib":15360,"healthy":true},{"id":"GPU-b","memory_mib":15360,"healthy":true}]`,
	})
	cluster.Spec.Nodes = []v1.ClusterNodeSpec{{Name: worker.Name, Disable: true, CordonDevices: []string{"GPU-a", "GPU-missing"}}}
	writer := fake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(worker).Build()
	state := &ReconcileContext{Ctx: t.Context(), Cluster: cluster, ctrClient: writer}
	reconciler := NewNativeKubernetesClusterReconciler(nil, internalaccelerator.NewManager(), "")
	status := cluster.Status
	requireDeviceCordons := func(gpuABlocked, gpuBBlocked bool) {
		t.Helper()
		devices := status.ResourceInfo.NodeResources[worker.Name].Devices
		require.Len(t, devices, 2)
		actual := make(map[string]*bool, len(devices))
		for _, device := range devices {
			actual[device.UUID] = device.Unschedulable
		}
		require.Equal(t, map[string]*bool{"GPU-a": ptr.To(gpuABlocked), "GPU-b": ptr.To(gpuBBlocked)}, actual)
	}

	require.NoError(t, reconciler.syncNodeResources(state))
	require.Same(t, status, cluster.Status)
	requireDeviceCordons(true, false)

	require.NoError(t, writer.Get(state.Ctx, client.ObjectKeyFromObject(worker), worker))
	require.True(t, worker.Spec.Unschedulable)
	require.Equal(t, "GPU-a", worker.Annotations["hami.io/device-cordon"])
	version := worker.ResourceVersion
	require.NoError(t, reconciler.syncNodeResources(state))
	require.NoError(t, writer.Get(state.Ctx, client.ObjectKeyFromObject(worker), worker))
	require.Equal(t, version, worker.ResourceVersion)
	cluster.Spec.Nodes = nil
	require.NoError(t, reconciler.syncNodeResources(state))
	requireDeviceCordons(false, false)
	require.NoError(t, writer.Get(state.Ctx, client.ObjectKeyFromObject(worker), worker))
	require.False(t, worker.Spec.Unschedulable)
	require.NotContains(t, worker.Annotations, nodeSchedulerManagedAnnotation)
	require.NotContains(t, worker.Annotations, "hami.io/device-cordon")

	cluster.Spec.Nodes = []v1.ClusterNodeSpec{{Name: worker.Name, CordonDevices: []string{"GPU-a", "GPU-b"}}}
	require.NoError(t, reconciler.syncNodeResources(state))
	require.NoError(t, writer.Get(state.Ctx, client.ObjectKeyFromObject(worker), worker))
	require.Equal(t, "GPU-a,GPU-b", worker.Annotations["hami.io/device-cordon"])
	delete(worker.Labels, plugin.NvidiaGPUDiscoveryLabelKey)
	require.NoError(t, writer.Update(state.Ctx, worker))
	version = worker.ResourceVersion
	cluster.Spec.Nodes[0].CordonDevices = []string{"GPU-a"}
	require.NoError(t, reconciler.syncNodeResources(state))
	require.NoError(t, writer.Get(state.Ctx, client.ObjectKeyFromObject(worker), worker))
	require.Equal(t, version, worker.ResourceVersion)
	requireDeviceCordons(true, true)

	cluster.Spec.Nodes = nil
	require.NoError(t, reconciler.syncNodeResources(state))
	require.NoError(t, writer.Get(state.Ctx, client.ObjectKeyFromObject(worker), worker))
	require.Equal(t, version, worker.ResourceVersion)
	require.Equal(t, "GPU-a,GPU-b", worker.Annotations["hami.io/device-cordon"])
	requireDeviceCordons(true, true)

	worker.Labels[plugin.NvidiaGPUDiscoveryLabelKey] = plugin.NvidiaGPUDiscoveryLabelValue
	require.NoError(t, writer.Update(state.Ctx, worker))
	require.NoError(t, reconciler.syncNodeResources(state))
	require.NoError(t, writer.Get(state.Ctx, client.ObjectKeyFromObject(worker), worker))
	require.NotContains(t, worker.Annotations, "hami.io/device-cordon")
	requireDeviceCordons(false, false)
}

func TestNodeManagerResourceReadFailure(t *testing.T) {
	cluster := cordonTestCluster()
	previous := &v1.ClusterResources{NodeResources: map[string]*v1.NodeResourceStatus{
		"worker": {Unschedulable: ptr.To(false), Devices: []*v1.DeviceResource{{UUID: "GPU-a", Unschedulable: ptr.To(false)}}},
		"gone":   {Unschedulable: ptr.To(true)},
	}}
	cluster.Status.ResourceInfo = previous
	cluster.Spec.Nodes = []v1.ClusterNodeSpec{{Name: "worker", Disable: true, CordonDevices: []string{"GPU-a"}}}
	worker := newNode("worker", true, nil, map[string]string{
		plugin.NvidiaGPUDiscoveryLabelKey:      plugin.NvidiaGPUDiscoveryLabelValue,
		plugin.NvidiaGPUVirtualizationLabelKey: "true",
	})
	nodeErr := errors.New("node list denied")
	denied := errors.New("pod list denied")
	writer := fake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(worker).WithInterceptorFuncs(interceptor.Funcs{
		List: func(ctx context.Context, reader client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if _, ok := list.(*corev1.NodeList); ok && nodeErr != nil {
				return nodeErr
			}
			if _, ok := list.(*corev1.PodList); ok {
				return denied
			}

			return reader.List(ctx, list, opts...)
		},
	}).Build()
	state := &ReconcileContext{Ctx: t.Context(), Cluster: cluster, ctrClient: writer}
	reconciler := NewNativeKubernetesClusterReconciler(nil, internalaccelerator.NewManager(), "")
	require.ErrorIs(t, reconciler.syncNodeResources(state), nodeErr)
	require.Same(t, previous, cluster.Status.ResourceInfo)
	require.Contains(t, previous.NodeResources, "gone")
	require.False(t, *previous.NodeResources["worker"].Unschedulable)

	nodeErr = nil
	err := reconciler.syncNodeResources(state)
	require.ErrorIs(t, err, denied)
	require.NotContains(t, err.Error(), "missing")
	require.Same(t, previous, cluster.Status.ResourceInfo)
	require.Contains(t, previous.NodeResources, "gone")
	require.False(t, *previous.NodeResources["worker"].Unschedulable)
	require.Equal(t, "GPU-a", previous.NodeResources["worker"].Devices[0].UUID)
	require.NoError(t, writer.Get(state.Ctx, client.ObjectKeyFromObject(worker), worker))
	require.False(t, worker.Spec.Unschedulable)
	require.NotContains(t, worker.Annotations, "hami.io/device-cordon")
}

func TestDeviceInventoryUsesNodeMatcher(t *testing.T) {
	for _, test := range []struct {
		name                  string
		version               string
		labels                map[string]string
		disableVirtualization bool
		wait                  bool
	}{
		{name: "CPU", version: "v1.4.0", labels: map[string]string{"kubernetes.io/hostname": "worker"}},
		{name: "physical GPU without virtualization", version: "v1.4.0", labels: map[string]string{plugin.NvidiaGPUDiscoveryLabelKey: "true"}, disableVirtualization: true},
		{name: "before cordon support", version: "v1.3.0", labels: map[string]string{plugin.NvidiaGPUDiscoveryLabelKey: "true"}},
		{name: "first supported release candidate", version: "v1.3.1-rc.1", labels: map[string]string{plugin.NvidiaGPUDiscoveryLabelKey: "true"}, wait: true},
		{name: "driver not ready", version: "v1.4.0", labels: map[string]string{
			plugin.NvidiaGPUDiscoveryLabelKey: "true", accelerator.NvidiaGPUClientLabel: "false",
		}, wait: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			cluster := cordonTestCluster()
			cluster.Spec.Version = test.version
			cluster.Status.Version = test.version
			cluster.Spec.AcceleratorVirtualization.Enabled = !test.disableVirtualization
			worker := newNode("worker", true, corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("4")}, test.labels)
			writer := fake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(worker).Build()
			state := &ReconcileContext{Ctx: t.Context(), Cluster: cluster, ctrClient: writer}
			reconciler := NewNativeKubernetesClusterReconciler(nil, internalaccelerator.NewManager(), "")
			err := reconciler.syncNodeResources(state)
			if test.wait {
				require.ErrorContains(t, err, "waiting for Node Agent to report accelerator devices")
				require.ErrorContains(t, err, "worker")
				require.Nil(t, cluster.Status.ResourceInfo)
				return
			}
			require.NoError(t, err)
			require.Equal(t, float64(4), cluster.Status.ResourceInfo.NodeResources[worker.Name].Allocatable.CPU)
		})
	}
}

func TestClusterDeviceInventory(t *testing.T) {
	const name = "gpu-node"
	for _, test := range []struct{ name, annotation, failure string }{
		{"not collected", "", "waiting for Node Agent"},
		{"invalid inventory", "{", "failed to parse neutree.ai/accelerator-devices"},
		{"current inventory", `[{"uuid":"same","memory_mib":15360,"healthy":true},{"uuid":"new"}]`, ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			node := newNodeWithAnnotations(name, true, corev1.ResourceList{
				corev1.ResourceCPU:                 resource.MustParse("8"),
				plugin.NvidiaGPUKubernetesResource: resource.MustParse("2"),
			}, map[string]string{
				plugin.NvidiaGPUKubernetesNodeSelectorKey: "Tesla-T4",
				plugin.NvidiaGPUDiscoveryLabelKey:         plugin.NvidiaGPUDiscoveryLabelValue,
			}, map[string]string{resourceparser.NeutreeAcceleratorDevicesAnnotation: test.annotation})
			cluster := cordonTestCluster()
			previous := &v1.ClusterResources{NodeResources: map[string]*v1.NodeResourceStatus{
				name: {
					ResourceStatus: v1.ResourceStatus{Allocatable: &v1.ResourceInfo{CPU: 4}},
					Devices:        []*v1.DeviceResource{{UUID: "removed", Unschedulable: ptr.To(false)}, {UUID: "same", Unschedulable: ptr.To(true)}},
				},
				"other": {Devices: []*v1.DeviceResource{{UUID: "new", Unschedulable: ptr.To(true)}}},
			}}
			cluster.Status.ResourceInfo = previous
			writer := fake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(node).Build()
			state := &ReconcileContext{Ctx: t.Context(), Cluster: cluster, ctrClient: writer}
			reconciler := NewNativeKubernetesClusterReconciler(nil, internalaccelerator.NewManager(), "")
			err := reconciler.syncNodeResources(state)
			info := cluster.Status.ResourceInfo
			status := info.NodeResources[name]
			if test.failure != "" {
				require.ErrorContains(t, err, test.failure)
				require.ErrorContains(t, err, name)
				require.Same(t, previous, info)
				require.Equal(t, float64(4), status.Allocatable.CPU)
				require.Len(t, status.Devices, 2)
				require.Equal(t, "removed", status.Devices[0].UUID)
				require.Equal(t, "same", status.Devices[1].UUID)
				return
			}
			require.NoError(t, err)
			require.NotContains(t, info.NodeResources, "other")
			require.Equal(t, float64(8), status.Allocatable.CPU)
			require.Len(t, status.Devices, 2)
			require.Equal(t, "same", status.Devices[0].UUID)
			require.Nil(t, status.Devices[0].Unschedulable)
			require.True(t, status.Devices[0].Health)
			require.Equal(t, int64(15360), status.Devices[0].Allocatable.MemoryMiB)
			require.Equal(t, "new", status.Devices[1].UUID)
			require.Nil(t, status.Devices[1].Unschedulable)
		})
	}
}

func TestDeviceReadFailureRetainsOnlyConfirmedRestrictionsOnPresentDevices(t *testing.T) {
	cluster := cordonTestCluster()
	cluster.Status.ResourceInfo = &v1.ClusterResources{NodeResources: map[string]*v1.NodeResourceStatus{
		"worker": {Devices: []*v1.DeviceResource{
			{UUID: "GPU-removed", Unschedulable: ptr.To(true)},
			{UUID: "GPU-a", Unschedulable: ptr.To(true)},
			{UUID: "GPU-b", Unschedulable: ptr.To(false)},
		}},
	}}
	cluster.Spec.Nodes = []v1.ClusterNodeSpec{{Name: "worker", Disable: true}, {Name: "other", CordonDevices: []string{"GPU-c"}}}
	readErr := errors.New("read device cordons")
	worker := newNodeWithAnnotations("worker", true, corev1.ResourceList{
		plugin.NvidiaGPUKubernetesResource: resource.MustParse("2"),
	}, map[string]string{plugin.NvidiaGPUDiscoveryLabelKey: "true", plugin.NvidiaGPUKubernetesNodeSelectorKey: "Tesla-T4", plugin.NvidiaGPUVirtualizationLabelKey: "true"},
		map[string]string{resourceparser.NeutreeAcceleratorDevicesAnnotation: `[{"uuid":"GPU-a","healthy":true},{"uuid":"GPU-b"}]`, "hami.io/device-cordon": "GPU-a"})
	other := newNodeWithAnnotations("other", true, corev1.ResourceList{
		plugin.NvidiaGPUKubernetesResource: resource.MustParse("1"),
	}, worker.Labels, map[string]string{resourceparser.NeutreeAcceleratorDevicesAnnotation: `[{"uuid":"GPU-c"}]`})
	writer := fake.NewClientBuilder().WithObjects(worker, other).WithInterceptorFuncs(interceptor.Funcs{
		Get: func(ctx context.Context, reader client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if key.Name == worker.Name && readErr != nil {
				return readErr
			}
			return reader.Get(ctx, key, obj, opts...)
		},
	}).Build()
	state := &ReconcileContext{Ctx: t.Context(), Cluster: cluster, ctrClient: writer}
	reconciler := NewNativeKubernetesClusterReconciler(nil, internalaccelerator.NewManager(), "")
	require.ErrorIs(t, reconciler.syncNodeResources(state), readErr)
	actual := cluster.Status.ResourceInfo.NodeResources[worker.Name]
	require.Equal(t, ptr.To(true), actual.Unschedulable)
	require.Len(t, actual.Devices, 2)
	require.Equal(t, "GPU-a", actual.Devices[0].UUID)
	require.Equal(t, ptr.To(true), actual.Devices[0].Unschedulable)
	require.True(t, actual.Devices[0].Health)
	require.Equal(t, "GPU-b", actual.Devices[1].UUID)
	require.Nil(t, actual.Devices[1].Unschedulable)
	require.Equal(t, ptr.To(true), cluster.Status.ResourceInfo.NodeResources[other.Name].Devices[0].Unschedulable)

	readErr = nil
	require.NoError(t, reconciler.syncNodeResources(state))
	require.Equal(t, ptr.To(false), cluster.Status.ResourceInfo.NodeResources[worker.Name].Devices[0].Unschedulable)
	require.NoError(t, writer.Get(state.Ctx, client.ObjectKeyFromObject(worker), worker))
	require.NotContains(t, worker.Annotations, "hami.io/device-cordon")
}

func TestDeviceInventoryRefreshAndRecovery(t *testing.T) {
	cluster := cordonTestCluster()
	cluster.Spec.Nodes = []v1.ClusterNodeSpec{
		{Name: "ready", CordonDevices: []string{"GPU-a", "GPU-b", "GPU-c"}},
		{Name: "waiting", Disable: true, CordonDevices: []string{"GPU-d"}},
	}
	previous := &v1.ClusterResources{NodeResources: map[string]*v1.NodeResourceStatus{
		"gone":  {Unschedulable: ptr.To(true)},
		"ready": {Devices: []*v1.DeviceResource{{UUID: "GPU-a", Unschedulable: ptr.To(false)}, {UUID: "GPU-b", Unschedulable: ptr.To(true)}}},
		"waiting": {
			ResourceStatus: v1.ResourceStatus{
				Allocatable: &v1.ResourceInfo{AcceleratorGroups: map[v1.AcceleratorType]*v1.AcceleratorGroup{v1.AcceleratorTypeNVIDIAGPU: {Quantity: 1}}},
				Available:   &v1.ResourceInfo{AcceleratorGroups: map[v1.AcceleratorType]*v1.AcceleratorGroup{v1.AcceleratorTypeNVIDIAGPU: {Quantity: 0.5}}},
			},
			Devices: []*v1.DeviceResource{{UUID: "GPU-d", Unschedulable: ptr.To(false)}},
		},
	}}
	gpu := v1.AcceleratorTypeNVIDIAGPU
	previous.Available = &v1.ResourceInfo{AcceleratorGroups: map[v1.AcceleratorType]*v1.AcceleratorGroup{gpu: {Quantity: 0.5}}}
	cluster.Status.ResourceInfo = previous
	newWorker := func(name string) *corev1.Node {
		return newNodeWithAnnotations(name, true, corev1.ResourceList{
			plugin.NvidiaGPUKubernetesResource: resource.MustParse("1"),
		}, map[string]string{
			plugin.NvidiaGPUKubernetesNodeSelectorKey: "Tesla-T4",
			plugin.NvidiaGPUDiscoveryLabelKey:         plugin.NvidiaGPUDiscoveryLabelValue,
			plugin.NvidiaGPUVirtualizationLabelKey:    "true",
		}, map[string]string{})
	}
	ready := newWorker("ready")
	ready.Annotations[resourceparser.NeutreeAcceleratorDevicesAnnotation] = `[{"uuid":"GPU-a"},{"uuid":"GPU-c"}]`
	ready.Annotations["hami.io/device-cordon"] = "GPU-a,GPU-b"
	waiting := newWorker("waiting")
	var writes int
	writer := fake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(ready, waiting).WithInterceptorFuncs(interceptor.Funcs{
		Patch: func(ctx context.Context, writer client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			writes++
			return writer.Patch(ctx, obj, patch, opts...)
		},
	}).Build()
	state := &ReconcileContext{Ctx: t.Context(), Cluster: cluster, ctrClient: writer}
	reconciler := NewNativeKubernetesClusterReconciler(nil, internalaccelerator.NewManager(), "")
	err := reconciler.syncNodeResources(state)
	require.ErrorContains(t, err, "waiting for Node Agent to report accelerator devices")
	require.ErrorContains(t, err, "node waiting")
	require.Zero(t, writes)
	require.Same(t, previous, cluster.Status.ResourceInfo)
	observed := cluster.Status.ResourceInfo.NodeResources
	require.Contains(t, observed, "gone")
	require.Len(t, observed["ready"].Devices, 2)
	require.Equal(t, "GPU-b", observed["ready"].Devices[1].UUID)
	require.Equal(t, ptr.To(false), observed["ready"].Devices[0].Unschedulable)
	require.Equal(t, ptr.To(true), observed["ready"].Devices[1].Unschedulable)
	require.Equal(t, ptr.To(false), observed["waiting"].Devices[0].Unschedulable)
	require.Equal(t, 0.5, observed["waiting"].Available.AcceleratorGroups[gpu].Quantity)
	require.Equal(t, 0.5, cluster.Status.ResourceInfo.Available.AcceleratorGroups[gpu].Quantity)
	require.Nil(t, observed["waiting"].Unschedulable)
	require.NoError(t, writer.Get(state.Ctx, client.ObjectKeyFromObject(ready), ready))
	require.Equal(t, "GPU-a,GPU-b", ready.Annotations["hami.io/device-cordon"])
	require.NoError(t, writer.Get(state.Ctx, client.ObjectKeyFromObject(waiting), waiting))
	require.False(t, waiting.Spec.Unschedulable)
	require.NotContains(t, waiting.Annotations, "hami.io/device-cordon")

	ready.Annotations[resourceparser.NeutreeAcceleratorDevicesAnnotation] = `[{"uuid":"GPU-a"},{"uuid":"GPU-b"},{"uuid":"GPU-c"}]`
	require.NoError(t, writer.Update(state.Ctx, ready))
	waiting.Annotations = map[string]string{resourceparser.NeutreeAcceleratorDevicesAnnotation: `[{"uuid":"GPU-d"}]`}
	require.NoError(t, writer.Update(state.Ctx, waiting))
	require.NoError(t, reconciler.syncNodeResources(state))
	require.NotContains(t, cluster.Status.ResourceInfo.NodeResources, "gone")
	require.Len(t, cluster.Status.ResourceInfo.NodeResources["ready"].Devices, 3)
	require.Equal(t, float64(4), cluster.Status.ResourceInfo.Allocatable.AcceleratorGroups[gpu].Quantity)
	require.NoError(t, writer.Get(state.Ctx, client.ObjectKeyFromObject(ready), ready))
	require.Equal(t, "GPU-a,GPU-b,GPU-c", ready.Annotations["hami.io/device-cordon"])
	require.Equal(t, ptr.To(true), cluster.Status.ResourceInfo.NodeResources["waiting"].Devices[0].Unschedulable)
	require.Equal(t, ptr.To(true), cluster.Status.ResourceInfo.NodeResources["waiting"].Unschedulable)
}

func TestResourceErrorsWithComponentFailure(t *testing.T) {
	cluster := cordonTestCluster()
	cluster.Metadata = &v1.Metadata{Name: "cluster"}
	cluster.Status.ObservedSpecHash = ComputeClusterSpecHash(cluster.Spec)
	worker := newNodeWithAnnotations("worker", true, corev1.ResourceList{
		plugin.NvidiaGPUKubernetesResource: resource.MustParse("1"),
	}, map[string]string{plugin.NvidiaGPUDiscoveryLabelKey: "true"}, map[string]string{
		resourceparser.NeutreeAcceleratorDevicesAnnotation: "{",
	})
	writer := fake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(worker).Build()
	state := &ReconcileContext{Ctx: t.Context(), Cluster: cluster, ctrClient: writer}
	store := storagemocks.NewMockStorage(t)
	registryErr := errors.New("registry unavailable")
	store.On("ListImageRegistry", mock.Anything).Return(nil, registryErr)
	reconciler := NewNativeKubernetesClusterReconciler(store, internalaccelerator.NewManager(), "")
	err := reconciler.reconcile(state)
	require.ErrorIs(t, err, registryErr)
	require.ErrorContains(t, err, "failed to parse neutree.ai/accelerator-devices")
	require.ErrorContains(t, err, "worker")
	require.Nil(t, cluster.Status.ResourceInfo)
	require.Equal(t, v1.ClusterPhaseFailed, DetermineClusterPhase(err == nil, cluster))
}

func TestManagerCleanupRestoresBothPoliciesWithVirtualizationOff(t *testing.T) {
	cluster := cordonTestCluster()
	cluster.Spec.AcceleratorVirtualization.Enabled = false
	worker := newNodeWithAnnotations("worker", false, nil,
		map[string]string{plugin.NvidiaGPUVirtualizationLabelKey: "true"},
		map[string]string{"hami.io/device-cordon": "GPU-a", "other": "unchanged", nodeSchedulerManagedAnnotation: "true"})
	unmanaged := newNodeWithAnnotations("unmanaged", true, nil,
		map[string]string{plugin.NvidiaGPUDiscoveryLabelKey: plugin.NvidiaGPUDiscoveryLabelValue, plugin.NvidiaGPUVirtualizationLabelKey: "false"},
		map[string]string{"hami.io/device-cordon": "GPU-b"})
	writer := fake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(worker, unmanaged).Build()
	state := &ReconcileContext{Ctx: t.Context(), Cluster: cluster, ctrClient: writer}
	reconciler := NewNativeKubernetesClusterReconciler(nil, internalaccelerator.NewManager(), "")
	require.NoError(t, reconciler.reconcileManagerCleanup(state))
	require.NoError(t, writer.Get(state.Ctx, client.ObjectKeyFromObject(worker), worker))
	require.False(t, worker.Spec.Unschedulable)
	require.NotContains(t, worker.Annotations, "hami.io/device-cordon")
	require.Equal(t, "unchanged", worker.Annotations["other"])
	require.NoError(t, writer.Get(state.Ctx, client.ObjectKeyFromObject(unmanaged), unmanaged))
	require.Equal(t, "GPU-b", unmanaged.Annotations["hami.io/device-cordon"])
}

func TestManagerCleanupRestoresNodeDespiteDeviceReadFailure(t *testing.T) {
	cluster := cordonTestCluster()
	worker := newNode("worker", false, nil, map[string]string{plugin.NvidiaGPUVirtualizationLabelKey: "true"})
	worker.Annotations = map[string]string{nodeSchedulerManagedAnnotation: "true"}
	readErr := errors.New("device status denied")
	writer := fake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(worker).WithInterceptorFuncs(interceptor.Funcs{
		Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
			return readErr
		},
	}).Build()
	state := &ReconcileContext{Ctx: t.Context(), Cluster: cluster, ctrClient: writer}
	reconciler := NewNativeKubernetesClusterReconciler(nil, internalaccelerator.NewManager(), "")
	require.ErrorIs(t, reconciler.reconcileManagerCleanup(state), readErr)
	nodes := &corev1.NodeList{}
	require.NoError(t, writer.List(state.Ctx, nodes))
	require.False(t, nodes.Items[0].Spec.Unschedulable)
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
								UUID:    "GPU-1",
								Product: "Tesla-T4",
								Health:  true,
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
								UUID:    "GPU-2",
								Product: "Tesla-T4",
								Health:  true,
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
