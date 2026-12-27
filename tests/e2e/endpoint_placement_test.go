package e2e

import (
	"context"
	"encoding/json"
	"net/http"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	v1 "github.com/neutree-ai/neutree/api/v1"
)

func verifyPlacementLifecycle(cluster v1.Cluster, product string) {
	name := "e2e-placement-" + Cfg.RunID
	clusterName := cluster.Metadata.Name
	namespace := k8sClusterNamespace(clusterName)
	kube := NewK8sHelper(profileKubeconfig())
	nodes, err := kube.ListNodes(context.Background(), "neutree.ai/nvidia-vgpu-enabled=true")
	Expect(err).NotTo(HaveOccurred())

	var nodeName, hostname, id string
	for _, node := range nodes {
		info := cluster.Status.ResourceInfo.NodeResources[node.Name]
		if info == nil || node.Labels["kubernetes.io/hostname"] == "" {
			continue
		}

		for _, device := range info.Devices {
			if device != nil && (device.Unschedulable == nil || !*device.Unschedulable) && device.Product == product && device.Health && device.Available != nil &&
				device.Available.MemoryMiB >= vgpuEndpointMemoryMiBValue && device.Available.CoreUnits >= vgpuEndpointCorePercentValue {
				nodeName, hostname, id = node.Name, node.Labels["kubernetes.io/hostname"], device.UUID
				break
			}
		}

		if id != "" {
			break
		}
	}

	Expect(id).NotTo(BeEmpty(), "the test requires a managed GPU with capacity for the profile")
	placement := &v1.Placement{
		NodeSelector:   map[string]string{"kubernetes.io/hostname": hostname},
		DeviceSelector: []v1.DeviceSelector{{Node: nodeName, IDs: []string{id}}},
	}
	apply := func(replicas int, desired *v1.Placement) {
		path := applyEndpoint(name, clusterName,
			withAccelerator(string(v1.AcceleratorTypeNVIDIAGPU), product),
			withAcceleratorVirtualization(vgpuEndpointMemoryMiB, "", vgpuEndpointCorePercent),
			withReplicas(replicas), withPlacement(desired))
		DeferCleanup(removeFileIfExists, path)
	}

	apply(1, placement)
	DeferCleanup(deleteEndpoint, name)
	checkChat := profileModelTask() == "text-generation"

	for _, action := range []string{"create", "resume"} {
		if action == "resume" {
			apply(0, placement)
			waitEndpointPaused(name)
			Expect(getEndpoint(name).Spec.Placement).To(Equal(placement))
			apply(1, placement)
		}

		waitEndpointRunning(name)

		deployment, err := kube.GetDeployment(context.Background(), namespace, name)
		Expect(err).NotTo(HaveOccurred())
		Expect(deployment.Spec.Template.Spec.SchedulerName).To(BeElementOf("", "default-scheduler"))

		var endpoint v1.Endpoint

		Eventually(func(check Gomega) {
			endpoint = getEndpoint(name)

			if checkChat {
				check.Expect(endpoint.Status.ServedModels).NotTo(BeEmpty())
			}

			check.Expect(endpoint.Spec.Placement).To(Equal(placement))
			check.Expect(endpoint.Status.Resources).NotTo(BeNil())
			check.Expect(endpoint.Status.Resources.Replicas).To(HaveLen(1))
			replica := endpoint.Status.Resources.Replicas[0]
			check.Expect(replica.NodeID).To(Equal(nodeName))
			check.Expect(replica.Devices).To(HaveLen(1))
			check.Expect(replica.Devices[0].UUID).To(Equal(id))
			pods, listErr := kube.ListPods(context.Background(), namespace, "endpoint="+name)
			check.Expect(listErr).NotTo(HaveOccurred())
			check.Expect(pods).To(HaveLen(1))
			pod := pods[0]
			check.Expect(pod.Name).To(Equal(replica.InstanceID))
			check.Expect(pod.Spec.SchedulerName).To(Equal("hami-scheduler"))
			check.Expect(pod.Spec.NodeName).To(Equal(nodeName))
			check.Expect(pod.Spec.NodeSelector).To(HaveKeyWithValue("kubernetes.io/hostname", hostname))
			check.Expect(pod.Annotations).To(HaveKeyWithValue("nvidia.com/use-gpuuuid", id))
			check.Expect(pod.Annotations["hami.io/vgpu-devices-allocated"]).To(ContainSubstring(id + ","))
			var observations []map[string]any
			check.Expect(json.Unmarshal([]byte(pod.Annotations["neutree.ai/accelerator-allocations"]), &observations)).To(Succeed())
			check.Expect(observations).To(HaveLen(1))
			check.Expect(observations[0]["uuid"]).To(Equal(id))
			check.Expect(observations[0]["node_id"]).To(Equal(nodeName))
		}, TerminalPhaseTimeout, 5*time.Second).Should(Succeed())
		if checkChat {
			code, body, err := inferChatWithModel(endpoint.Status.ServiceURL, endpoint.Status.ServedModels[0], "Hello")
			Expect(err).NotTo(HaveOccurred())
			Expect(code).To(Equal(http.StatusOK), body)
			Expect(body).To(ContainSubstring("choices"))
		}
	}

	apply(1, nil)
	Eventually(func(check Gomega) {
		deployment, err := kube.GetDeployment(context.Background(), namespace, name)
		check.Expect(err).NotTo(HaveOccurred())
		check.Expect(deployment.Spec.Template.Annotations).NotTo(HaveKey("nvidia.com/use-gpuuuid"))
		check.Expect(deployment.Spec.Template.Spec.NodeSelector).NotTo(HaveKey("kubernetes.io/hostname"))
	}, TerminalPhaseTimeout, 5*time.Second).Should(Succeed())
	waitEndpointRunning(name)
	Expect(getEndpoint(name).Spec.Placement).To(BeNil())
}
