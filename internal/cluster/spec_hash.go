package cluster

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"k8s.io/klog/v2"

	v1 "github.com/neutree-ai/neutree/api/v1"
)

// ComputeClusterSpecHash excludes credentials and normalizes unordered scheduling policies.
func ComputeClusterSpecHash(spec *v1.ClusterSpec) string {
	specJSON, err := json.Marshal(spec)
	if err != nil {
		klog.Warningf("ComputeClusterSpecHash: failed to marshal spec: %v", err)
		return ""
	}

	specCopy := &v1.ClusterSpec{}

	if err = json.Unmarshal(specJSON, specCopy); err != nil {
		klog.Warningf("ComputeClusterSpecHash: failed to unmarshal spec copy: %v", err)
		return ""
	}

	specCopy.Nodes = slices.DeleteFunc(specCopy.Nodes, func(node v1.ClusterNodeSpec) bool {
		return !node.Disable && len(node.CordonDevices) == 0
	})
	slices.SortFunc(specCopy.Nodes, func(left, right v1.ClusterNodeSpec) int {
		return strings.Compare(left.Name, right.Name)
	})

	for index := range specCopy.Nodes {
		node := &specCopy.Nodes[index]
		node.UID, node.Labels = "", nil
		slices.Sort(node.CordonDevices)
	}

	// Exclude connection credentials - rotation should not trigger Updating
	if specCopy.Config != nil && specCopy.Config.KubernetesConfig != nil {
		specCopy.Config.KubernetesConfig.Kubeconfig = ""
	}

	if specCopy.Config != nil && specCopy.Config.SSHConfig != nil {
		specCopy.Config.SSHConfig.Auth.SSHPrivateKey = ""
	}

	cleanJSON, err := json.Marshal(specCopy)
	if err != nil {
		klog.Warningf("ComputeClusterSpecHash: failed to marshal cleaned spec: %v", err)
		return ""
	}

	hash := sha256.Sum256(cleanJSON)

	return fmt.Sprintf("%x", hash)
}
