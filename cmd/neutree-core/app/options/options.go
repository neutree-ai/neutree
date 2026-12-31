package options

import (
	"github.com/gin-gonic/gin"
	"github.com/pkg/errors"
	"github.com/spf13/pflag"
	"github.com/supabase-community/gotrue-go"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/klog"

	"github.com/neutree-ai/neutree/cmd/neutree-core/app/config"
	"github.com/neutree-ai/neutree/internal/alert"
	"github.com/neutree-ai/neutree/internal/alert/rules"
	"github.com/neutree-ai/neutree/internal/gateway"
	"github.com/neutree-ai/neutree/internal/lease"
	"github.com/neutree-ai/neutree/internal/model_registry"
	"github.com/neutree-ai/neutree/internal/observability/logsink"
	"github.com/neutree-ai/neutree/internal/observability/manager"
	"github.com/neutree-ai/neutree/internal/registry"
	"github.com/neutree-ai/neutree/internal/util"
	"github.com/neutree-ai/neutree/pkg/scheme"
	"github.com/neutree-ai/neutree/pkg/storage"
)

type NeutreeCoreOptions struct {
	Storage       *StorageOptions
	Gateway       *GatewayOptions
	Controller    *ControllerOptions
	Server        *ServerOptions
	Observability *ObservabilityOptions
	Cluster       *ClusterOptions
	Auth          *AuthOptions
	ModelRegistry *ModelRegistryOptions
	LogSink       *LogSinkOptions
	LeaderElect   *LeaderElectionOptions
	Alert         *AlertOptions
	API           *APIOptions
}

func NewOptions() *NeutreeCoreOptions {
	return &NeutreeCoreOptions{
		Storage:       NewStorageOptions(),
		Gateway:       NewGatewayOptions(),
		Controller:    NewControllerOptions(),
		Server:        NewServerOptions(),
		Observability: NewObservabilityOptions(),
		Cluster:       NewClusterOptions(),
		Auth:          NewAuthOptions(),
		ModelRegistry: NewModelRegistryOptions(),
		LogSink:       NewLogSinkOptions(),
		LeaderElect:   NewLeaderElectionOptions(),
		Alert:         NewAlertOptions(),
		API:           NewAPIOptions(),
	}
}

func (o *NeutreeCoreOptions) AddFlags(fs *pflag.FlagSet) {
	o.Storage.AddFlags(fs)
	o.Gateway.AddFlags(fs)
	o.Controller.AddFlags(fs)
	o.Server.AddFlags(fs)
	o.Observability.AddFlags(fs)
	o.Cluster.AddFlags(fs)
	o.Auth.AddFlags(fs)
	o.ModelRegistry.AddFlags(fs)
	o.LogSink.AddFlags(fs)
	o.LeaderElect.AddFlags(fs)
	o.Alert.AddFlags(fs)
	o.API.AddFlags(fs)
}

func (o *NeutreeCoreOptions) Validate() error {
	if err := o.Auth.Validate(); err != nil {
		return err
	}

	if err := o.LeaderElect.Validate(); err != nil {
		return err
	}

	if err := o.Alert.Validate(); err != nil {
		return err
	}

	return nil
}

func (o *NeutreeCoreOptions) Config(scheme *scheme.Scheme) (*config.CoreConfig, error) {
	c := &config.CoreConfig{
		Scheme: scheme,
	}

	gin.SetMode(o.Server.GinMode)
	e := gin.New()
	// Kubelet probes every few seconds on each replica; keep them out of the access log.
	e.Use(gin.LoggerWithConfig(gin.LoggerConfig{SkipPaths: []string{config.HealthzPath}}), gin.Recovery())
	c.GinEngine = e

	var err error

	// Convert external access URLs for component dependencies
	// Currently, the following configurations need to be converted to external access URLs:
	// 1. Gateway proxy URL, used for user access to inference endpoints
	// 2. Metrics remote write URL, used for remote metric writing; the Neutree cluster may not be on the same Kubernetes cluster as the control plane.
	// 3. API external URL, used by jobs on clusters to upload artifacts.
	// Other URLs only require internal access.
	o.Gateway.ProxyUrl, err = util.GetExternalAccessUrl(o.Gateway.ProxyUrl)
	if err != nil {
		return nil, errors.Wrapf(err, "failed to transform gateway proxy url")
	}

	klog.Infof("Transformed gateway proxy url: %s", o.Gateway.ProxyUrl)

	o.Observability.MetricsRemoteWriteURL, err = util.GetExternalAccessUrl(o.Observability.MetricsRemoteWriteURL)
	if err != nil {
		return nil, errors.Wrapf(err, "failed to transform metrics remote write url")
	}

	klog.Infof("Transformed metrics remote write url: %s", o.Observability.MetricsRemoteWriteURL)

	if o.API.ExternalURL != "" {
		o.API.ExternalURL, err = util.GetExternalAccessUrl(o.API.ExternalURL)
		if err != nil {
			return nil, errors.Wrapf(err, "failed to transform api external url")
		}

		klog.Infof("Transformed api external url: %s", o.API.ExternalURL)
	}

	s, err := storage.New(storage.Options{
		AccessURL: o.Storage.AccessURL,
		Scheme:    "api",
		JwtSecret: o.Storage.JwtSecret,
	})
	if err != nil {
		return nil, errors.Wrapf(err, "failed to init storage")
	}

	objStorage, err := storage.NewObjectStorage(storage.Options{
		AccessURL: o.Storage.AccessURL,
		Scheme:    "api",
		JwtSecret: o.Storage.JwtSecret,
	}, c.Scheme)

	if err != nil {
		return nil, errors.Wrapf(err, "failed to init object storage")
	}

	c.ObjectStorage = objStorage
	c.Storage = s

	imageService := registry.NewImageService()
	c.ImageService = imageService
	c.RepositoryService = registry.NewRepositoryService()

	gwToken, err := storage.CreateServiceToken(o.Storage.JwtSecret)
	if err != nil {
		return nil, errors.Wrapf(err, "failed to create gateway service token")
	}

	policy, err := alert.ParseAddressPolicy(o.Alert.WebhookDenyCIDRs, o.Alert.WebhookAllowCIDRs)
	if err != nil {
		return nil, errors.Wrap(err, "invalid alert webhook CIDRs")
	}

	c.AlertOptions = alert.Options{ConsoleURL: o.Alert.ConsoleExternalURL, AddressPolicy: policy}

	if alert.ProxyConfigured() {
		klog.Warningf("Alert webhooks go through the proxy set in the environment: the webhook address check " +
			"resolves receiver hosts here and lets a host that does not resolve here through to the proxy, so it is best effort")
	}

	// The one place that turns the endpoint probe on; an empty key means off.
	var probeKey string

	// Probes run inside this process, so they need the gateway as reachable from here.
	probeGatewayURL := o.Gateway.InternalProxyUrl

	if o.Gateway.Type == "kong" && probeGatewayURL != "" {
		if probeKey, err = gateway.NewProbeKey(); err != nil {
			return nil, errors.Wrap(err, "failed to create the alert probe key")
		}
	} else {
		klog.Infof("Endpoint probe alert rule is off: --gateway-internal-proxy-url is not set")
	}

	gw, err := gateway.GetGateway(o.Gateway.Type, gateway.GatewayOptions{
		ProxyUrl:          o.Gateway.ProxyUrl,
		AdminUrl:          o.Gateway.AdminUrl,
		LogRemoteWriteUrl: o.Gateway.LogRemoteWriteUrl,
		Storage:           s,
		// The quota plugin calls get_api_key_remaining over PostgREST, so this is
		// the PostgREST access URL (not the neutree-api server URL).
		QuotaAPIURL:  o.Storage.AccessURL,
		ServiceToken: *gwToken,
		ProbeKey:     probeKey,
	})
	if err != nil {
		return nil, errors.Wrapf(err, "failed to init gateway")
	}

	// gw.Init runs in App.Run once this replica is the leader.
	c.Gateway = gw

	if probeKey != "" {
		var syncProbe func() error
		if p, ok := gw.(gateway.ProbeConsumerSyncer); ok {
			syncProbe = p.SyncProbeConsumer
		}

		c.NewAlertRules = func(probesReady <-chan struct{}) []alert.Rule {
			return []alert.Rule{rules.NewEndpointUnavailable(s, probeGatewayURL, probeKey, probesReady, syncProbe)}
		}
	}

	c.LeaderElector, err = o.LeaderElect.Elector(rest.InClusterConfig)
	if err != nil {
		return nil, errors.Wrapf(err, "failed to init leader election")
	}

	// Not --leader-elect-namespace: neutree-api writes leases in the namespace
	// util.CurrentNamespace resolves, and it cannot see core's flags.
	leaseBackend, err := lease.NewBackend(rest.InClusterConfig, util.CurrentNamespace(""))
	if err != nil {
		return nil, errors.Wrapf(err, "failed to init leases")
	}

	// In-process leases end with the process and need no cleanup.
	if k, ok := leaseBackend.(*lease.Kubernetes); ok {
		c.LeaseCleaner = k
	}

	obsCollectConfigManager, err := manager.NewObsCollectConfigManager(manager.ObsCollectConfigOptions{
		LocalCollectConfigPath:                o.Observability.LocalCollectConfigPath,
		KubernetesMetricsCollectConfigMapName: o.Observability.KubernetesMetricsCollectConfigMap,
		KubernetesCollectConfigNamespace:      o.Observability.KubernetesCollectConfigNamespace,
	})
	if err != nil {
		return nil, errors.Wrapf(err, "failed to init obs collect config manager")
	}

	c.ObsCollectConfigManager = obsCollectConfigManager

	logSinkSyncer, err := newLogSinkSyncer(o.LogSink, o.Observability.KubernetesCollectConfigNamespace)
	if err != nil {
		return nil, errors.Wrapf(err, "failed to init log sink syncer")
	}

	c.LogSinkConfig = &config.LogSinkConfig{
		Syncer:               logSinkSyncer,
		MetricsURL:           o.LogSink.MetricsURL,
		TracePipelineEnabled: o.LogSink.TracePipelineEnabled,
	}

	c.ControllerConfig = &config.ControllerConfig{
		Workers:              o.Controller.Workers,
		EnableBuiltinEngines: o.Controller.EnableBuiltinEngines,
	}
	c.JobControllerConfig = &config.JobControllerConfig{
		JwtSecret:      o.Storage.JwtSecret,
		APIExternalURL: o.API.ExternalURL,
	}
	c.ClusterControllerConfig = &config.ClusterControllerConfig{
		DefaultClusterVersion: o.Cluster.DefaultClusterVersion,
		MetricsRemoteWriteURL: o.Observability.MetricsRemoteWriteURL,
	}
	c.ServerConfig = &config.ServerConfig{
		Port: o.Server.Port,
		Host: o.Server.Host,
	}
	c.ModelRegistryConfig = &config.ModelRegistryConfig{
		Builtin: model_registry.BuiltinConfig{
			Enabled:             o.ModelRegistry.EnableBuiltinPublicRegistries,
			HuggingFaceEndpoint: o.ModelRegistry.HuggingFaceEndpoint,
			ModelScopeEndpoint:  o.ModelRegistry.ModelScopeEndpoint,
		},
	}

	jwtToken, err := storage.CreateServiceToken(o.Storage.JwtSecret)
	if err != nil {
		return nil, errors.Wrapf(err, "failed to create service token for auth client")
	}

	authClient := gotrue.New("", "").
		WithCustomGoTrueURL(o.Auth.AuthEndpoint).
		WithToken(*jwtToken)

	c.AuthClient = authClient

	return c, nil
}

// newLogSinkSyncer writes into Vector's bind-mounted config dir under Docker
// Compose, and into a Secret and ConfigMap the Vector Deployment mounts in Kubernetes.
func newLogSinkSyncer(o *LogSinkOptions, namespace string) (logsink.Syncer, error) {
	restConfig, err := rest.InClusterConfig()
	if err == rest.ErrNotInCluster {
		return logsink.NewFileSyncer(o.VectorConfigDir), nil
	}

	if err != nil {
		return nil, err
	}

	kubeClient, err := kubernetes.NewForConfig(restConfig)
	if err != nil {
		return nil, errors.Wrapf(err, "failed to create kubeclient")
	}

	return logsink.NewKubernetesSyncer(kubeClient, namespace, o.ConfigMap, o.Secret), nil
}
