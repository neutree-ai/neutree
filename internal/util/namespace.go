package util

import (
	"os"
	"strings"
)

const serviceAccountNamespaceFile = "/var/run/secrets/kubernetes.io/serviceaccount/namespace"

// CurrentNamespace returns the Kubernetes namespace this process works in:
// explicit if set, then $POD_NAMESPACE, then the pod's service account
// namespace. It returns "" if none is known. neutree-core cleans up the
// leases that neutree-api writes, so both must resolve it the same way.
func CurrentNamespace(explicit string) string {
	return currentNamespace(explicit, serviceAccountNamespaceFile)
}

func currentNamespace(explicit, serviceAccountFile string) string {
	if explicit != "" {
		return explicit
	}

	if ns := os.Getenv("POD_NAMESPACE"); ns != "" {
		return ns
	}

	data, err := os.ReadFile(serviceAccountFile)
	if err != nil {
		return ""
	}

	return strings.TrimSpace(string(data))
}
