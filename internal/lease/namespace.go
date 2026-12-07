package lease

import (
	"os"
	"strings"
)

const serviceAccountNamespaceFile = "/var/run/secrets/kubernetes.io/serviceaccount/namespace"

// ResolveNamespace returns the namespace for Kubernetes Leases: explicit if
// set, then $POD_NAMESPACE, then the pod's service account namespace. It
// returns "" if none is known. neutree-core cleans up expired leases only in
// its own namespace, so every component must resolve it the same way.
func ResolveNamespace(explicit string) string {
	return resolveNamespace(explicit, serviceAccountNamespaceFile)
}

func resolveNamespace(explicit, serviceAccountFile string) string {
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
