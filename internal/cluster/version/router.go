package version

import (
	"fmt"
	"strings"

	"github.com/neutree-ai/neutree/internal/semver"
)

const (
	RouterClientConfigVersionGate = "v1.2.1"
	RouterMultiProtocolMinVersion = "v1.4.0-alpha.4"
)

// SupportsRouterClientConfig reports whether a Router version accepts the
// native client configuration flags.
func SupportsRouterClientConfig(routerVersion string) (bool, error) {
	if strings.TrimSpace(routerVersion) != routerVersion {
		return false, fmt.Errorf("invalid Router version %q: surrounding whitespace is not allowed", routerVersion)
	}

	return semver.LessThan(RouterClientConfigVersionGate, routerVersion)
}

// SupportsRouterMultiProtocol reports whether the Router serves native Responses and Messages.
func SupportsRouterMultiProtocol(routerVersion string) (bool, error) {
	if strings.TrimSpace(routerVersion) != routerVersion {
		return false, fmt.Errorf("invalid Router version %q: surrounding whitespace is not allowed", routerVersion)
	}

	older, err := semver.LessThan(routerVersion, RouterMultiProtocolMinVersion)

	return err == nil && !older, err
}
