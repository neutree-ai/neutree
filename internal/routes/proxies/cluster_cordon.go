package proxies

import (
	"errors"
	"fmt"
	"strings"

	v1 "github.com/neutree-ai/neutree/api/v1"
	clusterversion "github.com/neutree-ai/neutree/internal/cluster/version"
)

func validateClusterCordons(current *v1.Cluster, spec *v1.ClusterSpec) error {
	if spec == nil || len(spec.Nodes) == 0 {
		return nil
	}

	if spec.Type != v1.KubernetesClusterType {
		return errors.New("scheduling policies require a Kubernetes cluster")
	}

	version := spec.Version
	if current != nil {
		version = ""
		if current.Status != nil {
			version = current.Status.Version
		}
	}

	if !clusterversion.SupportsCordon(version) {
		return errors.New("scheduling policies require a cluster version greater than v1.3.0")
	}

	names := make(map[string]bool)
	for _, node := range spec.Nodes {
		if strings.TrimSpace(node.Name) == "" || names[node.Name] {
			return errors.New("each scheduling policy requires a unique node name")
		}

		names[node.Name] = true

		if len(node.CordonDevices) > 0 && !spec.AcceleratorVirtualizationEnabled() {
			return errors.New("clear device cordons before disabling accelerator virtualization")
		}

		seen := make(map[string]bool)
		for _, id := range node.CordonDevices {
			if id == "" || strings.ContainsAny(id, ", \t\r\n") || seen[id] {
				return fmt.Errorf("invalid or duplicate device ID %q on node %s", id, node.Name)
			}

			seen[id] = true
		}
	}

	return nil
}
