package proxies

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"

	v1 "github.com/neutree-ai/neutree/api/v1"
	clusterversion "github.com/neutree-ai/neutree/internal/cluster/version"
)

func forwardCordons(ctx *gin.Context, payload map[string]json.RawMessage, nodes *[]v1.ClusterNodeSpec) error {
	var spec map[string]json.RawMessage
	if err := json.Unmarshal(payload["spec"], &spec); err != nil {
		return err
	}

	if !ctx.Request.URL.Query().Has("metadata->>update_timestamp") {
		delete(spec, "nodes")
	} else {
		canonical, err := json.Marshal(nodes)
		if err != nil {
			return err
		}

		spec["nodes"] = canonical
	}

	raw, err := json.Marshal(spec)
	if err != nil {
		return err
	}

	payload["spec"] = raw

	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}

	ctx.Request.Body = io.NopCloser(bytes.NewReader(body))
	ctx.Request.ContentLength = int64(len(body))
	ctx.Request.Header.Set("Content-Length", strconv.Itoa(len(body)))

	return nil
}

func validateClusterCordons(input *ValidationInput[v1.Cluster]) error {
	next := input.New.Spec
	if next == nil || next.Nodes == nil {
		return nil
	}

	if input.Current == nil {
		if len(*next.Nodes) != 0 {
			return errors.New("configure scheduling after the cluster has discovered its nodes")
		}

		return nil
	}

	current := input.Current
	if current.Spec.Nodes != nil && !next.AcceleratorVirtualizationEnabled() {
		for _, node := range *current.Spec.Nodes {
			if len(node.CordonDevices) != 0 {
				return errors.New("restore GPU scheduling before disabling accelerator virtualization")
			}
		}
	}

	if reflect.DeepEqual(current.Spec.Nodes, next.Nodes) || (current.Spec.Nodes == nil && len(*next.Nodes) == 0) {
		return nil
	}

	if next.Type != v1.KubernetesClusterType || current.Spec.Type != v1.KubernetesClusterType {
		return errors.New("scheduling policies require an existing Kubernetes cluster")
	}

	if current.Metadata == nil || current.Metadata.UpdateTimestamp == "" ||
		input.QueryParams.Get("metadata->>update_timestamp") != "eq."+current.Metadata.UpdateTimestamp {
		return errors.New("refresh the cluster and include its current metadata->>update_timestamp equality filter when updating scheduling policies")
	}

	return validateCordonTargets(current, *next.Nodes, next.AcceleratorVirtualizationEnabled())
}

func validateCordonTargets(current *v1.Cluster, targets []v1.ClusterNodeSpec, virtualization bool) error {
	previous := make(map[string]string)
	disabled := make(map[string]bool)

	if current.Spec.Nodes != nil {
		for _, node := range *current.Spec.Nodes {
			disabled[node.Name] = node.Disable

			for _, uuid := range node.CordonDevices {
				previous[uuid] = node.Name
			}
		}
	}

	names := make(map[string]bool)
	seen := make(map[string]bool)

	for index := range targets {
		node := &targets[index]
		if strings.TrimSpace(node.Name) == "" || names[node.Name] {
			return errors.New("each node requires a unique name")
		}

		names[node.Name] = true

		if node.CordonDevices == nil {
			node.CordonDevices = []string{}
		}

		if node.Disable && !disabled[node.Name] {
			if err := validateNewNodeCordon(current.Status, node.Name); err != nil {
				return err
			}
		}

		for _, uuid := range node.CordonDevices {
			if uuid == "" || strings.ContainsAny(uuid, ", \t\r\n") || seen[uuid] {
				return fmt.Errorf("invalid or duplicate device UUID %q", uuid)
			}

			seen[uuid] = true

			if previous[uuid] == node.Name {
				continue
			}

			if !virtualization || !current.Spec.AcceleratorVirtualizationEnabled() {
				return errors.New("GPU cordons require accelerator virtualization enabled")
			}

			if err := validateNewCordon(current, node.Name, uuid); err != nil {
				return err
			}
		}
	}

	return nil
}

func validateNewNodeCordon(status *v1.ClusterStatus, name string) error {
	if status == nil || !clusterversion.SupportsCordon(status.Version) {
		return errors.New("node cordons require a running cluster version greater than v1.3.0")
	}

	if info := status.ResourceInfo; info != nil && info.NodeCordonErrors["*"] == "" {
		node := info.NodeResources[name]
		if node != nil && node.Unschedulable != nil && !*node.Unschedulable {
			return nil
		}
	}

	return fmt.Errorf("node %q is already cordoned or its scheduling status is unavailable", name)
}

func validateNewCordon(cluster *v1.Cluster, nodeName, uuid string) error {
	status := cluster.Status
	if status == nil || !clusterversion.SupportsCordon(status.Version) {
		return errors.New("GPU cordons require a running cluster version greater than v1.3.0")
	}

	component := status.ComponentStatus[v1.ComponentStatusAcceleratorVirtualizationKey]
	if component == nil || component.Phase != v1.ComponentPhaseReady || status.ResourceInfo == nil {
		return errors.New("accelerator virtualization is not ready for GPU cordons")
	}

	if node := status.ResourceInfo.NodeResources[nodeName]; node != nil {
		for _, device := range node.Devices {
			if device != nil && device.UUID == uuid && device.Usable != nil && *device.Usable {
				return nil
			}
		}
	}

	return fmt.Errorf("GPU %q on node %q is not available for a new cordon", uuid, nodeName)
}
