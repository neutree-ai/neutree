package resource

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	k8sresource "k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/klog/v2"
	resourceutil "k8s.io/kubectl/pkg/util/resource"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/internal/accelerator/resourceparser"
	"github.com/neutree-ai/neutree/internal/util"
)

const (
	kubernetesDefaultDeviceCoreUnits = int64(100)
	startupLogLimitBytes             = int64(2 * 1024 * 1024)
	startupLogTimeout                = 3 * time.Second
)

var (
	vllmModelLoadingRegex     = regexp.MustCompile(`Model loading took ([0-9]+(?:\.[0-9]+)?)\s*(?:GiB|GB)`)
	vllmAvailableKVCacheRegex = regexp.MustCompile(`Available KV cache memory:\s*([0-9]+(?:\.[0-9]+)?)\s*(?:GiB|GB)`)
)

type kubernetesNeutreeDeviceAnnotation struct {
	ID          string `json:"id,omitempty"`
	UUID        string `json:"uuid,omitempty"`
	MinorNumber *int   `json:"minor_number,omitempty"`
	MemoryMiB   int64  `json:"memory_mib,omitempty"`
	Healthy     bool   `json:"healthy,omitempty"`
}

type kubernetesNeutreeDeviceOrder struct {
	MinorNumber *int
	Order       *int
}

type kubernetesNeutreeDeviceUsage struct {
	memoryMiB int64
	coreUnits int64
}

type kubernetesNeutreeDeviceResource struct {
	uuid        string
	memoryMiB   int64
	coreUnits   int64
	healthy     bool
	minorNumber *int
	order       *int
}

type kubernetesNeutreeAcceleratorResources struct {
	Allocatable         *v1.ResourceInfo
	Available           *v1.ResourceInfo
	Devices             []*v1.DeviceResource
	AcceleratorMetadata map[v1.AcceleratorType]*v1.AcceleratorMetadata
}

type K8sResourceClient struct {
	client       client.Client
	parsers      map[string]resourceparser.ResourceParser
	podLogClient util.K8sClient
}

func NewK8sResourceClient(ctrClient client.Client, parsers map[string]resourceparser.ResourceParser) *K8sResourceClient {
	return &K8sResourceClient{
		client:       ctrClient,
		parsers:      parsers,
		podLogClient: &util.DefaultK8sClient{},
	}
}

func (c *K8sResourceClient) ListNodes(ctx context.Context, _ *v1.Cluster) ([]ResourceNode, error) {
	nodeList := &corev1.NodeList{}
	if err := c.client.List(ctx, nodeList); err != nil {
		return nil, fmt.Errorf("failed to list k8s nodes: %w", err)
	}

	return c.nodeResources(ctx, nodeList.Items, nil)
}

func (c *K8sResourceClient) ClusterResourcesForNodes(
	ctx context.Context, nodes []corev1.Node, previous *v1.ClusterResources, expected sets.Set[string],
) (*v1.ClusterResources, sets.Set[string], error) {
	failures := make(map[string]error)
	resources, err := c.nodeResources(ctx, nodes, failures)
	unavailable := sets.New[string]()

	if err != nil {
		if previous == nil {
			previous = &v1.ClusterResources{}
		}

		current := make(map[string]*v1.NodeResourceStatus, len(nodes))

		for index := range nodes {
			node := &nodes[index]
			unavailable.Insert(node.Name)

			status := previous.NodeResources[node.Name]
			if status == nil {
				status = &v1.NodeResourceStatus{}
			}

			status.Ready = ptr.To(nodeReady(*node))
			status.ControlPlane = ptr.To(nodeControlPlane(*node))
			status.Unschedulable = ptr.To(node.Spec.Unschedulable)
			current[node.Name] = status
		}

		previous.NodeResources = current

		return previous, unavailable, err
	}

	var errs []error

	for index := range resources {
		node := &resources[index]

		var old *v1.NodeResourceStatus
		if previous != nil {
			old = previous.NodeResources[node.ID]
		}

		nodeErr := failures[node.ID]
		if nodeErr == nil && expected.Has(node.ID) && len(node.Status.Devices) == 0 {
			nodeErr = fmt.Errorf("waiting for Node Agent to report accelerator devices on node %s", node.ID)
		}

		if nodeErr != nil {
			unavailable.Insert(node.ID)

			errs = append(errs, nodeErr)

			if old != nil {
				if node.Status.Allocatable == nil || node.Status.Available == nil {
					node.Status.ResourceStatus = old.ResourceStatus
				} else if old.Allocatable != nil && old.Available != nil {
					node.Status.Allocatable.AcceleratorGroups = old.Allocatable.AcceleratorGroups
					node.Status.Available.AcceleratorGroups = old.Available.AcceleratorGroups
				}

				node.Status.Devices = old.Devices
			}

			continue
		}

		if old != nil {
			mergeDeviceScheduling(node.Status.Devices, old.Devices)
		}
	}

	return buildClusterResourcesFromResourceNodes(resources), unavailable, errors.Join(errs...)
}

func mergeDeviceScheduling(current, previous []*v1.DeviceResource) {
	if len(current) == 0 || len(previous) == 0 {
		return
	}

	usable := make(map[string]*bool, len(previous))

	for _, device := range previous {
		if device != nil {
			usable[device.UUID] = device.Usable
		}
	}

	for _, device := range current {
		if device != nil {
			device.Usable = usable[device.UUID]
		}
	}
}

func (c *K8sResourceClient) nodeResources(ctx context.Context, inventory []corev1.Node, failures map[string]error) ([]ResourceNode, error) {
	podList := &corev1.PodList{}
	if err := c.client.List(ctx, podList, &client.ListOptions{
		Raw: &metav1.ListOptions{
			FieldSelector: "spec.nodeName!=,status.phase!=Failed,status.phase!=Succeeded",
		},
	}); err != nil {
		return nil, fmt.Errorf("failed to list k8s pods: %w", err)
	}

	type nodeResourceInfo struct {
		allocatableResource map[corev1.ResourceName]k8sresource.Quantity
		availableResource   map[corev1.ResourceName]k8sresource.Quantity
		labels              map[string]string
		annotations         map[string]string
		ready               bool
		controlPlane        bool
		unschedulable       bool
		pods                []resourceparser.KubernetesPodResourceContext
	}
	nodesByID := make(map[string]*nodeResourceInfo)

	for _, node := range inventory {
		nodesByID[node.Name] = &nodeResourceInfo{
			allocatableResource: node.Status.Allocatable.DeepCopy(),
			availableResource:   node.Status.Allocatable.DeepCopy(),
			labels:              node.Labels,
			annotations:         node.Annotations,
			ready:               nodeReady(node),
			controlPlane:        nodeControlPlane(node),
			unschedulable:       node.Spec.Unschedulable,
		}
	}

	for _, pod := range podList.Items {
		nodeName := pod.Spec.NodeName
		if nodeName == "" || pod.Status.Phase == corev1.PodFailed || pod.Status.Phase == corev1.PodSucceeded {
			continue
		}

		nodeInfo, exists := nodesByID[nodeName]
		if !exists {
			continue
		}

		podContext := kubernetesPodResourceContext(pod)
		totalRequested := podContext.Requests
		nodeInfo.pods = append(nodeInfo.pods, podContext)

		for resourceName, quantity := range totalRequested {
			if existingQty, exists := nodeInfo.availableResource[resourceName]; exists {
				existingQty.Sub(quantity)
				nodeInfo.availableResource[resourceName] = existingQty
			} else {
				// Slice resources may not be exposed on Node allocatable. Device-level
				// capacity is accounted from Neutree annotations when available.
				klog.V(4).Infof("pod %s requests resource %s that is not exposed in node %s allocatable resources",
					pod.Name, resourceName, nodeName)
			}
		}
	}

	nodes := make([]ResourceNode, 0, len(nodesByID))

	for nodeID, nodeInfo := range nodesByID {
		klog.V(4).Infof("Node %s allocatable resources: %+v", nodeID, nodeInfo.allocatableResource)
		klog.V(4).Infof("Node %s available resources: %+v", nodeID, nodeInfo.availableResource)

		resourceStatus, devices, err := transformKubernetesNodeResources(
			resourceparser.KubernetesNodeResourceContext{
				NodeName:             nodeID,
				AllocatableResources: nodeInfo.allocatableResource,
				AvailableResources:   nodeInfo.availableResource,
				Labels:               nodeInfo.labels,
				Annotations:          nodeInfo.annotations,
				Pods:                 nodeInfo.pods,
			},
			c.parsers,
		)
		if err != nil {
			err = fmt.Errorf("failed to transform resources for node %s: %w", nodeID, err)

			switch {
			case failures != nil:
				failures[nodeID] = err
			case resourceStatus == nil:
				return nil, err
			default:
				klog.Warningf("Skipping Neutree accelerator annotation enhancement: %v", err)
			}
		}

		if resourceStatus == nil {
			resourceStatus = &v1.ResourceStatus{}
		}

		node := resourceNodeFromStatus(nodeID, resourceStatus)
		node.Status.Ready = ptr.To(nodeInfo.ready)
		node.Status.ControlPlane = ptr.To(nodeInfo.controlPlane)
		node.Status.Unschedulable = ptr.To(nodeInfo.unschedulable)

		if node.Status != nil && len(devices) > 0 {
			node.Status.Devices = devices
		}

		nodes = append(nodes, node)
	}

	sort.Slice(nodes, func(i, j int) bool {
		return nodes[i].ID < nodes[j].ID
	})

	return nodes, nil
}

func nodeReady(node corev1.Node) bool {
	for _, condition := range node.Status.Conditions {
		if condition.Type == corev1.NodeReady {
			return condition.Status == corev1.ConditionTrue
		}
	}

	return false
}

func nodeControlPlane(node corev1.Node) bool {
	_, controlPlane := node.Labels["node-role.kubernetes.io/control-plane"]
	if controlPlane {
		return true
	}

	_, master := node.Labels["node-role.kubernetes.io/master"]

	return master
}

func (c *K8sResourceClient) ListEndpointInstances(
	ctx context.Context,
	cluster *v1.Cluster,
	endpoint *v1.Endpoint,
) ([]EndpointInstanceResource, error) {
	namespace := ""
	if cluster != nil {
		namespace = util.ClusterNamespace(cluster)
	}

	if namespace == "" {
		return nil, fmt.Errorf("endpoint namespace is empty")
	}

	selectorLabels := map[string]string{
		"app":      "inference",
		"endpoint": endpoint.Metadata.Name,
	}

	podList := &corev1.PodList{}
	if err := c.client.List(ctx, podList,
		client.InNamespace(namespace),
		client.MatchingLabels(selectorLabels),
	); err != nil {
		return nil, fmt.Errorf("failed to list endpoint pods: %w", err)
	}

	product := endpointAcceleratorProduct(endpoint)
	instances := make([]EndpointInstanceResource, 0, len(podList.Items))

	for _, pod := range podList.Items {
		if pod.Spec.NodeName == "" || pod.Status.Phase == corev1.PodFailed || pod.Status.Phase == corev1.PodSucceeded {
			continue
		}

		instances = append(instances, endpointInstanceFromPod(pod, product))
	}

	if len(instances) == 0 {
		return nil, nil
	}

	c.populateEndpointStartupMemoryStats(ctx, cluster, endpoint, namespace, podList.Items, instances)

	sortEndpointInstanceResources(instances)

	return instances, nil
}

func (c *K8sResourceClient) populateEndpointStartupMemoryStats(
	ctx context.Context,
	cluster *v1.Cluster,
	endpoint *v1.Endpoint,
	namespace string,
	pods []corev1.Pod,
	instances []EndpointInstanceResource,
) {
	if endpoint == nil || endpoint.Spec == nil || endpoint.Spec.Engine == nil || endpoint.Spec.Engine.Engine != "vllm" {
		return
	}

	podsByName := make(map[string]corev1.Pod, len(pods))
	for _, pod := range pods {
		podsByName[pod.Name] = pod
	}

	prevByPod := make(map[string]v1.ReplicaDeviceAllocation)

	if endpoint.Status != nil && endpoint.Status.Resources != nil {
		for _, prev := range endpoint.Status.Resources.Replicas {
			key := prev.ReplicaID
			if key == "" {
				key = prev.InstanceID
			}

			if key != "" {
				prevByPod[key] = prev
			}
		}
	}

	// Bound the entire collection pass, including reading response bodies.
	logCtx, cancel := context.WithTimeout(ctx, startupLogTimeout)
	defer cancel()

	engineArgs, _ := endpoint.Spec.Variables["engine_args"].(map[string]interface{})

	_, overrideUnderscore := engineArgs["num_gpu_blocks_override"]
	_, overrideDash := engineArgs["num-gpu-blocks-override"]

	for i := range instances {
		podName := instances[i].ReplicaID
		if podName == "" {
			podName = instances[i].InstanceID
		}

		pod, ok := podsByName[podName]
		if !ok {
			continue
		}

		containerName, containerID, ready := mainContainerReadyStatus(pod)
		if !ready || containerID == "" {
			continue
		}

		if prev, exists := prevByPod[podName]; exists && prev.ContainerID == containerID {
			instances[i].ContainerID = prev.ContainerID
			instances[i].ModelWeightsMiB = prev.ModelWeightsMiB
			instances[i].KVCacheCapacityMiB = prev.KVCacheCapacityMiB

			if overrideUnderscore || overrideDash {
				instances[i].KVCacheCapacityMiB = nil
			}

			continue
		}

		if c.podLogClient == nil || logCtx.Err() != nil {
			continue
		}

		limit := startupLogLimitBytes

		stream, err := c.podLogClient.GetPodLogs(logCtx, cluster, namespace, pod.Name, &corev1.PodLogOptions{
			Container:  containerName,
			LimitBytes: &limit,
		})
		if err != nil {
			klog.V(4).Infof("Skipping startup log parse for pod %s/%s: %v", namespace, pod.Name, err)
			continue
		}

		rawLogs, readErr := io.ReadAll(io.LimitReader(stream, limit))
		_ = stream.Close()

		if readErr != nil {
			klog.V(4).Infof("Failed reading startup logs for pod %s/%s: %v", namespace, pod.Name, readErr)
			continue
		}

		weightsMiB, kvCacheMiB := parseVLLMStartupMemoryMiB(string(rawLogs))
		if overrideUnderscore || overrideDash {
			kvCacheMiB = nil
		}

		// A successful read completes collection for this container, even without matching logs.

		instances[i].ContainerID = containerID
		instances[i].ModelWeightsMiB = weightsMiB
		instances[i].KVCacheCapacityMiB = kvCacheMiB
	}
}

func mainContainerReadyStatus(pod corev1.Pod) (string, string, bool) {
	var containerName string
	if len(pod.Spec.Containers) > 0 {
		containerName = pod.Spec.Containers[0].Name
	}

	for _, status := range pod.Status.ContainerStatuses {
		if containerName == "" || status.Name == containerName {
			return status.Name, strings.TrimSpace(status.ContainerID), status.Ready
		}
	}

	if len(pod.Status.ContainerStatuses) > 0 {
		status := pod.Status.ContainerStatuses[0]
		return status.Name, strings.TrimSpace(status.ContainerID), status.Ready
	}

	return containerName, "", false
}

func parseVLLMStartupMemoryMiB(logs string) (*float64, *float64) {
	return parseStartupMemoryMiB(vllmModelLoadingRegex, logs, false),
		parseStartupMemoryMiB(vllmAvailableKVCacheRegex, logs, true)
}

// Startup logs provide replica-level representative values: maximum model
// weights and minimum available KV memory among the records read.
func parseStartupMemoryMiB(pattern *regexp.Regexp, logs string, takeMin bool) *float64 {
	var value float64

	for _, match := range pattern.FindAllStringSubmatch(logs, -1) {
		gib, err := strconv.ParseFloat(match[1], 64)
		if err != nil || gib <= 0 {
			continue
		}

		if value == 0 || (takeMin && gib < value) || (!takeMin && gib > value) {
			value = gib
		}
	}

	if value == 0 {
		return nil
	}

	mib := roundFloat64ToTwoDecimals(value * 1024)

	return &mib
}

func kubernetesPodResourceContext(pod corev1.Pod) resourceparser.KubernetesPodResourceContext {
	totalRequested, totalLimits := resourceutil.PodRequestsAndLimits(&pod)

	return resourceparser.KubernetesPodResourceContext{
		Namespace:   pod.Namespace,
		Name:        pod.Name,
		UID:         string(pod.UID),
		NodeName:    pod.Spec.NodeName,
		Labels:      pod.Labels,
		Requests:    totalRequested,
		Limits:      totalLimits,
		Annotations: pod.Annotations,
	}
}

func transformKubernetesNodeResources(
	input resourceparser.KubernetesNodeResourceContext,
	parsers map[string]resourceparser.ResourceParser,
) (*v1.ResourceStatus, []*v1.DeviceResource, error) {
	status := newKubernetesResourceStatus(input.AvailableResources, input.AllocatableResources)

	if err := mergeKubernetesStandardAccelerators(status, input.AvailableResources, input.AllocatableResources, input.Labels, parsers); err != nil {
		return nil, nil, err
	}

	result, matched, err := kubernetesNeutreeAcceleratorResourcesFromAnnotations(
		status,
		input.Annotations,
		input.Pods,
	)
	if err != nil {
		return status, nil, err
	}

	if matched && result != nil {
		enhanceKubernetesResourceStatusWithNeutreeAnnotations(status, result)
		enrichKubernetesResourceMetadata(status, result.AcceleratorMetadata)

		return status, result.Devices, nil
	}

	return status, nil, nil
}

func enrichKubernetesResourceMetadata(status *v1.ResourceStatus, annotations map[v1.AcceleratorType]*v1.AcceleratorMetadata) {
	for _, info := range []*v1.ResourceInfo{status.Allocatable, status.Available} {
		mergeResourceInfoMetadata(info, annotations)

		for acceleratorType, metadata := range annotations {
			for product, collected := range metadata.Products {
				info.AcceleratorMetadata[acceleratorType].Products[product].MemoryTotalMiB = collected.MemoryTotalMiB
			}
		}
	}
}

func mergeKubernetesStandardAccelerators(
	result *v1.ResourceStatus,
	availableResources, allocatableResources map[corev1.ResourceName]k8sresource.Quantity,
	labels map[string]string,
	parsers map[string]resourceparser.ResourceParser,
) error {
	for _, key := range sortedParserKeys(parsers) {
		parser := parsers[key]
		allocatableInfo, err := parser.ParseFromKubernetes(allocatableResources, labels)

		if err != nil {
			return fmt.Errorf("failed to parse allocatable Kubernetes resources for parser %s: %w", key, err)
		}

		if allocatableInfo != nil && len(allocatableInfo.AcceleratorGroups) > 0 {
			mergeAcceleratorGroups(result.Allocatable.AcceleratorGroups, allocatableInfo.AcceleratorGroups)
			mergeResourceInfoMetadata(result.Allocatable, allocatableInfo.AcceleratorMetadata)
		}

		availableInfo, err := parser.ParseFromKubernetes(availableResources, labels)
		if err != nil {
			return fmt.Errorf("failed to parse available Kubernetes resources for parser %s: %w", key, err)
		}

		if availableInfo != nil && len(availableInfo.AcceleratorGroups) > 0 {
			mergeAcceleratorGroups(result.Available.AcceleratorGroups, availableInfo.AcceleratorGroups)
			mergeResourceInfoMetadata(result.Available, availableInfo.AcceleratorMetadata)
		}
	}

	return nil
}

func kubernetesNeutreeAcceleratorResourcesFromAnnotations(
	base *v1.ResourceStatus,
	annotations map[string]string,
	pods []resourceparser.KubernetesPodResourceContext,
) (*kubernetesNeutreeAcceleratorResources, bool, error) {
	devices, err := parseKubernetesNeutreeDeviceResources(annotations)
	if err != nil {
		return nil, true, err
	}

	if len(devices) == 0 {
		return nil, false, nil
	}

	acceleratorType, product, ok := kubernetesBaseAcceleratorProduct(base)
	if !ok {
		return nil, true, nil
	}

	usage := kubernetesNeutreeDeviceUsageByUUID(pods)

	return buildKubernetesNeutreeAcceleratorResources(devices, usage, acceleratorType, product), true, nil
}

func endpointInstanceFromPod(pod corev1.Pod, product string) EndpointInstanceResource {
	devices, err := parseKubernetesNeutreeEndpointAllocations(
		pod.Annotations[resourceparser.NeutreeAcceleratorAllocationsAnnotation],
		pod.Spec.NodeName,
	)
	if err != nil {
		klog.Warningf("Skipping malformed Neutree accelerator allocation annotation for pod %s/%s: %v",
			pod.Namespace, pod.Name, err)
	}

	if product != "" {
		for i := range devices {
			devices[i].Product = product
		}
	}

	requests, _ := resourceutil.PodRequestsAndLimits(&pod)
	cpuCores := requests.Cpu().AsApproximateFloat64()
	memoryGiB := requests.Memory().AsApproximateFloat64() / BytesPerGiB

	return EndpointInstanceResource{
		CPUCores:   &cpuCores,
		MemoryGiB:  &memoryGiB,
		InstanceID: pod.Name,
		ReplicaID:  pod.Name,
		NodeID:     pod.Spec.NodeName,
		Devices:    devices,
	}
}

func parseKubernetesNeutreeEndpointAllocations(
	value string,
	nodeName string,
) ([]v1.DeviceAllocation, error) {
	if strings.TrimSpace(value) == "" {
		return nil, nil
	}

	var allocations []v1.DeviceAllocation
	if err := json.Unmarshal([]byte(value), &allocations); err != nil {
		return nil, fmt.Errorf("failed to parse %s: %w",
			resourceparser.NeutreeAcceleratorAllocationsAnnotation, err)
	}

	for i := range allocations {
		if allocations[i].NodeID == "" {
			allocations[i].NodeID = nodeName
		}
	}

	return allocations, nil
}

func parseKubernetesNeutreeDeviceResources(
	annotations map[string]string,
) ([]kubernetesNeutreeDeviceResource, error) {
	value := annotations[resourceparser.NeutreeAcceleratorDevicesAnnotation]
	if strings.TrimSpace(value) == "" {
		return nil, nil
	}

	var devices []kubernetesNeutreeDeviceAnnotation
	if err := json.Unmarshal([]byte(value), &devices); err != nil {
		return nil, fmt.Errorf("failed to parse %s: %w",
			resourceparser.NeutreeAcceleratorDevicesAnnotation, err)
	}

	devicesWithMinor := make([]kubernetesNeutreeDeviceAnnotation, 0, len(devices))

	seen := sets.New[string]()

	for index, device := range devices {
		uuid := kubernetesNeutreeDeviceUUID(device)
		if uuid == "" {
			return nil, fmt.Errorf("%s: missing device identity at index %d", resourceparser.NeutreeAcceleratorDevicesAnnotation, index)
		}

		if seen.Has(uuid) {
			return nil, fmt.Errorf("%s: duplicate device identity %s", resourceparser.NeutreeAcceleratorDevicesAnnotation, uuid)
		}

		seen.Insert(uuid)

		if device.MinorNumber == nil {
			continue
		}

		device.UUID = uuid
		devicesWithMinor = append(devicesWithMinor, device)
	}

	sort.SliceStable(devicesWithMinor, func(i, j int) bool {
		return *devicesWithMinor[i].MinorNumber < *devicesWithMinor[j].MinorNumber
	})

	orders := make(map[string]kubernetesNeutreeDeviceOrder, len(devicesWithMinor))

	for order, device := range devicesWithMinor {
		minorNumber := *device.MinorNumber
		displayOrder := order
		orders[device.UUID] = kubernetesNeutreeDeviceOrder{
			MinorNumber: &minorNumber,
			Order:       &displayOrder,
		}
	}

	result := make([]kubernetesNeutreeDeviceResource, 0, len(devices))

	for _, device := range devices {
		uuid := kubernetesNeutreeDeviceUUID(device)
		order := orders[uuid]
		result = append(result, kubernetesNeutreeDeviceResource{
			uuid:        uuid,
			memoryMiB:   device.MemoryMiB,
			coreUnits:   kubernetesDefaultDeviceCoreUnits,
			healthy:     device.Healthy,
			minorNumber: order.MinorNumber,
			order:       order.Order,
		})
	}

	return result, nil
}

func kubernetesNeutreeDeviceUsageByUUID(
	pods []resourceparser.KubernetesPodResourceContext,
) map[string]kubernetesNeutreeDeviceUsage {
	result := make(map[string]kubernetesNeutreeDeviceUsage)

	for _, pod := range pods {
		allocations, err := parseKubernetesNeutreeEndpointAllocations(
			pod.Annotations[resourceparser.NeutreeAcceleratorAllocationsAnnotation],
			pod.NodeName,
		)
		if err != nil {
			klog.Warningf("Skipping malformed Neutree accelerator allocation annotation for pod %s/%s: %v",
				pod.Namespace, pod.Name, err)
			continue
		}

		for _, allocation := range allocations {
			usage := result[allocation.UUID]
			usage.memoryMiB += allocation.MemoryMiB
			usage.coreUnits += allocation.CoreUnits
			result[allocation.UUID] = usage
		}
	}

	return result
}

func buildKubernetesNeutreeAcceleratorResources(
	devices []kubernetesNeutreeDeviceResource,
	usage map[string]kubernetesNeutreeDeviceUsage,
	acceleratorType v1.AcceleratorType,
	product v1.AcceleratorProduct,
) *kubernetesNeutreeAcceleratorResources {
	allocatableGroup := newAcceleratorGroup()
	availableGroup := newAcceleratorGroup()
	metadata := &v1.AcceleratorMetadata{
		Products: make(map[v1.AcceleratorProduct]*v1.AcceleratorProductMetadata),
	}
	deviceResources := make([]*v1.DeviceResource, 0, len(devices))

	for _, device := range devices {
		allocatable := &v1.DeviceResourcePool{
			MemoryMiB: nonZeroInt64(device.memoryMiB, 0),
			CoreUnits: nonZeroInt64(device.coreUnits, kubernetesDefaultDeviceCoreUnits),
		}
		used := usage[device.uuid]
		available := &v1.DeviceResourcePool{
			MemoryMiB: nonNegativeInt64(allocatable.MemoryMiB - used.memoryMiB),
			CoreUnits: nonNegativeInt64(allocatable.CoreUnits - used.coreUnits),
		}

		deviceResources = append(deviceResources, &v1.DeviceResource{
			UUID:        device.uuid,
			Product:     string(product),
			Health:      device.healthy,
			MinorNumber: device.minorNumber,
			Order:       device.order,
			Allocatable: allocatable,
			Available:   available,
		})

		addKubernetesNeutreeProductResource(allocatableGroup, product, 1, allocatable)
		var availablePool *v1.DeviceResourcePool

		if hasDeviceAvailableCapacity(available) {
			availablePool = available
		}

		addKubernetesNeutreeProductResource(
			availableGroup,
			product,
			deviceAvailableEquivalentQuantity(allocatable, available),
			availablePool,
		)

		if _, exists := metadata.Products[product]; !exists && allocatable.MemoryMiB > 0 {
			metadata.Products[product] = &v1.AcceleratorProductMetadata{
				MemoryTotalMiB: float64(allocatable.MemoryMiB),
			}
		}
	}

	return &kubernetesNeutreeAcceleratorResources{
		Allocatable: &v1.ResourceInfo{
			AcceleratorGroups: map[v1.AcceleratorType]*v1.AcceleratorGroup{
				acceleratorType: allocatableGroup,
			},
		},
		Available: &v1.ResourceInfo{
			AcceleratorGroups: map[v1.AcceleratorType]*v1.AcceleratorGroup{
				acceleratorType: availableGroup,
			},
		},
		Devices: deviceResources,
		AcceleratorMetadata: map[v1.AcceleratorType]*v1.AcceleratorMetadata{
			acceleratorType: metadata,
		},
	}
}

func enhanceKubernetesResourceStatusWithNeutreeAnnotations(
	status *v1.ResourceStatus,
	result *kubernetesNeutreeAcceleratorResources,
) {
	if status == nil || result == nil {
		return
	}

	replaceKubernetesNeutreeResourceInfo(status.Allocatable, result.Allocatable)
	replaceKubernetesNeutreeResourceInfo(status.Available, result.Available)
}

func kubernetesNeutreeDeviceUUID(device kubernetesNeutreeDeviceAnnotation) string {
	if uuid := strings.TrimSpace(device.UUID); uuid != "" {
		return uuid
	}

	return strings.TrimSpace(device.ID)
}

func addKubernetesNeutreeProductResource(
	group *v1.AcceleratorGroup,
	product v1.AcceleratorProduct,
	quantity float64,
	pool *v1.DeviceResourcePool,
) {
	group.Quantity += quantity
	group.ProductGroups[product] += quantity

	productResource := group.Products[product]
	if productResource == nil {
		productResource = &v1.AcceleratorProductResource{}
		group.Products[product] = productResource
	}

	productResource.Quantity += quantity

	if pool == nil {
		return
	}

	if productResource.Virtualization == nil {
		productResource.Virtualization = &v1.AcceleratorVirtualizationResource{}
	}

	productResource.Virtualization.MemoryMiB += float64(pool.MemoryMiB)
	productResource.Virtualization.CoreUnits += float64(pool.CoreUnits)
}

func replaceKubernetesNeutreeResourceInfo(target, enhancement *v1.ResourceInfo) {
	if target == nil || enhancement == nil {
		return
	}

	// Kubernetes virtualization can scale native device resources such as
	// nvidia.com/gpu beyond the physical card count. Neutree annotations carry
	// the device-level view, so use them to replace group quantities precisely.
	for acceleratorType, sourceGroup := range enhancement.AcceleratorGroups {
		if sourceGroup == nil {
			continue
		}

		targetGroup := target.AcceleratorGroups[acceleratorType]
		if targetGroup == nil {
			continue
		}

		targetGroup.Quantity = sourceGroup.Quantity

		if targetGroup.ProductGroups == nil {
			targetGroup.ProductGroups = make(map[v1.AcceleratorProduct]float64)
		}

		if targetGroup.Products == nil {
			targetGroup.Products = make(map[v1.AcceleratorProduct]*v1.AcceleratorProductResource)
		}

		for _, product := range kubernetesAcceleratorGroupProducts(targetGroup, sourceGroup) {
			sourceQuantity := sourceGroup.ProductGroups[product]
			targetGroup.ProductGroups[product] = sourceQuantity

			targetProduct := targetGroup.Products[product]
			if targetProduct == nil {
				targetProduct = &v1.AcceleratorProductResource{}
				targetGroup.Products[product] = targetProduct
			}

			targetProduct.Quantity = sourceQuantity

			sourceProduct := sourceGroup.Products[product]
			if sourceProduct == nil || sourceProduct.Virtualization == nil {
				targetProduct.Virtualization = nil
				continue
			}

			targetProduct.Virtualization = &v1.AcceleratorVirtualizationResource{
				MemoryMiB: sourceProduct.Virtualization.MemoryMiB,
				CoreUnits: sourceProduct.Virtualization.CoreUnits,
			}
		}
	}
}

func kubernetesAcceleratorGroupProducts(groups ...*v1.AcceleratorGroup) []v1.AcceleratorProduct {
	productSet := make(map[v1.AcceleratorProduct]struct{})

	for _, group := range groups {
		if group == nil {
			continue
		}

		for product := range group.ProductGroups {
			if product != "" {
				productSet[product] = struct{}{}
			}
		}

		for product := range group.Products {
			if product != "" {
				productSet[product] = struct{}{}
			}
		}
	}

	products := make([]v1.AcceleratorProduct, 0, len(productSet))
	for product := range productSet {
		products = append(products, product)
	}

	sort.Slice(products, func(i, j int) bool {
		return products[i] < products[j]
	})

	return products
}

func kubernetesBaseAcceleratorProduct(status *v1.ResourceStatus) (v1.AcceleratorType, v1.AcceleratorProduct, bool) {
	if status == nil {
		return "", "", false
	}

	products := map[v1.AcceleratorType]map[v1.AcceleratorProduct]struct{}{}

	for _, info := range []*v1.ResourceInfo{status.Allocatable, status.Available} {
		if info == nil {
			continue
		}

		for acceleratorType, group := range info.AcceleratorGroups {
			if group == nil {
				continue
			}

			if products[acceleratorType] == nil {
				products[acceleratorType] = map[v1.AcceleratorProduct]struct{}{}
			}

			for product := range group.ProductGroups {
				if product != "" {
					products[acceleratorType][product] = struct{}{}
				}
			}

			for product := range group.Products {
				if product != "" {
					products[acceleratorType][product] = struct{}{}
				}
			}
		}
	}

	if len(products) != 1 {
		return "", "", false
	}

	for acceleratorType, acceleratorProducts := range products {
		if len(acceleratorProducts) != 1 {
			return "", "", false
		}

		for product := range acceleratorProducts {
			return acceleratorType, product, true
		}
	}

	return "", "", false
}

func newAcceleratorGroup() *v1.AcceleratorGroup {
	return &v1.AcceleratorGroup{
		ProductGroups: make(map[v1.AcceleratorProduct]float64),
		Products:      make(map[v1.AcceleratorProduct]*v1.AcceleratorProductResource),
	}
}

func newKubernetesResourceStatus(
	availableResources, allocatableResources map[corev1.ResourceName]k8sresource.Quantity,
) *v1.ResourceStatus {
	return &v1.ResourceStatus{
		Allocatable: &v1.ResourceInfo{
			CPU:               quantityCPU(allocatableResources[corev1.ResourceCPU]),
			Memory:            quantityMemoryGiB(allocatableResources[corev1.ResourceMemory]),
			AcceleratorGroups: make(map[v1.AcceleratorType]*v1.AcceleratorGroup),
		},
		Available: &v1.ResourceInfo{
			CPU:               quantityCPU(availableResources[corev1.ResourceCPU]),
			Memory:            quantityMemoryGiB(availableResources[corev1.ResourceMemory]),
			AcceleratorGroups: make(map[v1.AcceleratorType]*v1.AcceleratorGroup),
		},
	}
}

func quantityCPU(quantity k8sresource.Quantity) float64 {
	return nonNegativeRounded(quantity.AsApproximateFloat64())
}

func quantityMemoryGiB(quantity k8sresource.Quantity) float64 {
	return memoryBytesToGiB(quantity.AsApproximateFloat64())
}

func sortedParserKeys(parsers map[string]resourceparser.ResourceParser) []string {
	keys := make([]string, 0, len(parsers))
	for key := range parsers {
		keys = append(keys, key)
	}

	sort.Strings(keys)

	return keys
}
