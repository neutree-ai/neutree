package gateway

import (
	"errors"
	"sync"

	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/pkg/storage"
)

var (
	ErrGatewayNotSupported = errors.New("gateway not supported")
)

type GatewayOptions struct {
	ProxyUrl          string
	AdminUrl          string
	LogRemoteWriteUrl string
	Storage           storage.Storage
	// QuotaAPIURL + ServiceToken let the per-key quota plugin pull the dynamic
	// remaining token count at request time. It is the PostgREST access URL
	// (Storage.AccessURL) — the plugin calls the get_api_key_remaining RPC over
	// PostgREST — NOT the neutree-api (Gin) server URL.
	QuotaAPIURL  string
	ServiceToken string
	// ProbeKey, when set, is the credential of the probe consumer that alert
	// rules send inference requests with. Init installs it.
	ProbeKey string
}

// Gateway defines the interface for API gateway operations
type Gateway interface {
	// Init initializes the gateway configuration for neutree
	Init() error
	// SyncAPIKey synchronizes an API key configuration to the gateway
	SyncAPIKey(apiKey *v1.ApiKey) error
	// DeleteAPIKey removes an API key configuration from the gateway
	DeleteAPIKey(apiKey *v1.ApiKey) error
	// SyncEndpoint synchronizes an endpoint configuration to the gateway
	SyncEndpoint(endpoint *v1.Endpoint) error
	// DeleteRoute removes an endpoint configuration from the gateway
	DeleteEndpoint(endpoint *v1.Endpoint) error
	// SyncCluster synchronizes an cluster configuration to the gateway
	SyncCluster(cluster *v1.Cluster) error
	// DeleteBackendService removes an cluster configuration from the gateway
	DeleteCluster(cluster *v1.Cluster) error
	// GetServeUrl returns the endpoint serving url of the gateway
	GetEndpointServeUrl(ep *v1.Endpoint) (string, error)
	// SyncExternalEndpoint synchronizes an external endpoint configuration to the gateway
	// It returns the per-upstream resolution result, so the caller can surface
	// which upstreams are unavailable even when the sync as a whole succeeded.
	SyncExternalEndpoint(ee *v1.ExternalEndpoint) ([]v1.ExternalEndpointUpstreamStatus, error)
	// DeleteExternalEndpoint removes an external endpoint configuration from the gateway
	DeleteExternalEndpoint(ee *v1.ExternalEndpoint) error
	// GetExternalEndpointServeUrl returns the external endpoint serving url of the gateway
	GetExternalEndpointServeUrl(ee *v1.ExternalEndpoint) (string, error)
	// SyncBenchmarkIdentity makes the gateway identity of a running benchmark exist
	SyncBenchmarkIdentity(identity *BenchmarkIdentity) error
	// DeleteBenchmarkIdentity removes the gateway identity of a benchmark
	DeleteBenchmarkIdentity(benchmarkID int) error
}

type newGateway func(opts GatewayOptions) (Gateway, error)

type GatewayFactory map[string]newGateway

var (
	gatewayFactory = make(GatewayFactory)
	factoryMutex   sync.Mutex
)

func registerGateway(name string, newGateway newGateway) {
	factoryMutex.Lock()
	defer factoryMutex.Unlock()

	gatewayFactory[name] = newGateway
}

func GetGateway(gatewayType string, opts GatewayOptions) (Gateway, error) {
	factoryMutex.Lock()
	defer factoryMutex.Unlock()

	if _, ok := gatewayFactory[gatewayType]; !ok {
		return nil, ErrGatewayNotSupported
	}

	return gatewayFactory[gatewayType](opts)
}
