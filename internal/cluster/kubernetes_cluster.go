package cluster

import (
	"context"
	"strconv"

	"github.com/pkg/errors"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	utilerrors "k8s.io/apimachinery/pkg/util/errors"
	"k8s.io/klog/v2"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/internal/accelerator"
	acceleratoroperator "github.com/neutree-ai/neutree/internal/accelerator/operator"
	"github.com/neutree-ai/neutree/internal/accelerator/resourceparser"
	"github.com/neutree-ai/neutree/internal/cluster/component"
	"github.com/neutree-ai/neutree/internal/cluster/component/hami"
	"github.com/neutree-ai/neutree/internal/cluster/component/metrics"
	"github.com/neutree-ai/neutree/internal/cluster/component/router"
	resourceview "github.com/neutree-ai/neutree/internal/resource"
	"github.com/neutree-ai/neutree/internal/util"
	publicaccelerator "github.com/neutree-ai/neutree/pkg/accelerator"
	"github.com/neutree-ai/neutree/pkg/clustercache"
	"github.com/neutree-ai/neutree/pkg/storage"
)

var _ ClusterReconcile = &NativeKubernetesClusterReconciler{}

type NativeKubernetesClusterReconciler struct {
	cacheProviders        *clustercache.Providers
	storage               storage.Storage
	acceleratorMgr        accelerator.Manager
	nodeManager           nodeManager
	deviceManager         deviceManager
	metricsRemoteWriteURL string
}

func NewNativeKubernetesClusterReconciler(
	storage storage.Storage,
	acceleratorMgr accelerator.Manager,
	metricsRemoteWriteURL string) *NativeKubernetesClusterReconciler {
	c := &NativeKubernetesClusterReconciler{
		metricsRemoteWriteURL: metricsRemoteWriteURL,
		storage:               storage,
		acceleratorMgr:        acceleratorMgr,
		nodeManager:           nodeManager{},
		deviceManager:         newDeviceManager(acceleratorMgr),
	}

	return c
}

func (c *NativeKubernetesClusterReconciler) Reconcile(ctx context.Context, cluster *v1.Cluster) (err error) {
	WriteEarlyStatus(cluster, c.storage)

	reconcileCtx := &ReconcileContext{
		Cluster: cluster,
		Ctx:     ctx,

		clusterNamespace: util.ClusterNamespace(cluster),
		logger:           klog.LoggerWithValues(klog.Background(), "cluster", cluster.Metadata.WorkspaceName()),
	}

	err = c.generateConfig(reconcileCtx)
	if err != nil {
		return errors.Wrap(err, "failed to generate config")
	}

	return c.reconcile(reconcileCtx)
}

func (c *NativeKubernetesClusterReconciler) generateConfig(reconcileCtx *ReconcileContext) error {
	config, err := util.ParseKubernetesClusterConfig(reconcileCtx.Cluster)
	if err != nil {
		return errors.Wrap(err, "failed to parse kubernetes cluster config")
	}

	reconcileCtx.kubernetesClusterConfig = config

	ctrlClient, err := util.GetClientFromCluster(reconcileCtx.Cluster)
	if err != nil {
		return errors.Wrap(err, "failed to create kubernetes client from cluster")
	}

	reconcileCtx.ctrClient = ctrlClient

	return nil
}

func (c *NativeKubernetesClusterReconciler) reconcile(reconcileCtx *ReconcileContext) error {
	cluster := reconcileCtx.Cluster
	if cluster.Status == nil {
		cluster.Status = &v1.ClusterStatus{}
	}

	// Resource collection and scheduling can still progress when a component fails.
	componentErr := c.syncComponents(reconcileCtx)
	schedulingErr := c.syncNodeResources(reconcileCtx)

	return utilerrors.NewAggregate([]error{componentErr, schedulingErr})
}

func (c *NativeKubernetesClusterReconciler) syncComponents(reconcileCtx *ReconcileContext) error {
	imageRegistry, err := getUsedImageRegistries(reconcileCtx.Cluster, c.storage)
	if err != nil {
		return errors.Wrap(err, "failed to get used image registries")
	}

	reconcileCtx.ImageRegistry = imageRegistry
	ns := generateInstallNs(reconcileCtx.Cluster)

	imagePullSecret, err := generateImagePullSecret(ns.Name, reconcileCtx.ImageRegistry)
	if err != nil {
		return errors.Wrap(err, "failed to generate image pull secret")
	}

	imagePullSecret.Labels = map[string]string{
		v1.LabelManagedBy:                  v1.LabelManagedByValue,
		v1.NeutreeClusterLabelKey:          reconcileCtx.Cluster.Metadata.Name,
		v1.NeutreeClusterWorkspaceLabelKey: reconcileCtx.Cluster.Metadata.Workspace,
	}

	installObjs := []client.Object{ns, imagePullSecret}
	for _, obj := range installObjs {
		err = util.CreateOrPatch(reconcileCtx.Ctx, obj, reconcileCtx.ctrClient)
		if err != nil {
			return errors.Wrap(err, "failed to create or patch object "+obj.GetName())
		}
	}

	errs := []error{
		c.reconcileComponents(reconcileCtx),
		c.reconcileModelCache(reconcileCtx),
	}

	// Cache health is reported in its own status; ordinary inference must not
	// be blocked by an optional Runtime or its control-plane installation.
	c.reconcileCache(reconcileCtx)

	if err := utilerrors.NewAggregate(errs); err != nil {
		return err
	}

	// Update status fields after successful reconcile
	cluster := reconcileCtx.Cluster
	if cluster.Status == nil {
		cluster.Status = &v1.ClusterStatus{}
	}

	cluster.Status.Initialized = true

	// When reconcile succeeds, all components (Router, Metrics) have verified
	// that their Pods are running with the correct version. Set status.version
	// to match spec.version.
	if cluster.GetVersion() != "" {
		cluster.Status.Version = cluster.GetVersion()
	}

	return nil
}

func (c *NativeKubernetesClusterReconciler) reconcileComponents(reconcileCtx *ReconcileContext) error {
	imagePrefix, err := util.GetImagePrefix(reconcileCtx.ImageRegistry)
	if err != nil {
		return errors.Wrap(err, "failed to get image prefix")
	}

	reconcileComps := []component.Component{}
	reconcileDeleteComps := []component.Component{}

	operatorErr := c.reconcileAcceleratorOperators(reconcileCtx)

	// The Router component is a core component of the cluster and cannot be removed; it should be added first.
	routerComp := router.NewRouterComponent(reconcileCtx.Cluster,
		reconcileCtx.clusterNamespace, imagePrefix, ImagePullSecretName, *reconcileCtx.kubernetesClusterConfig, reconcileCtx.ctrClient)
	reconcileComps = append(reconcileComps, routerComp)

	needReconcileAdditionalComps, needDeleteAdditionalComps := c.ComputeAdditionalComponents(reconcileCtx, imagePrefix)
	reconcileComps = append(reconcileComps, needReconcileAdditionalComps...)
	reconcileDeleteComps = append(reconcileDeleteComps, needDeleteAdditionalComps...)

	var errs []error
	if operatorErr != nil {
		errs = append(errs, operatorErr)
	}

	for _, comp := range reconcileComps {
		err = comp.Reconcile()
		if err != nil {
			errs = append(errs, err)
		}
	}

	// Clear device cordons before HAMi removes the labels used to identify its nodes.
	if !reconcileCtx.Cluster.Spec.AcceleratorVirtualizationEnabled() {
		if err := c.cleanupScheduling(reconcileCtx, false); err != nil {
			return utilerrors.NewAggregate(append(errs, err))
		}
	}

	for _, comp := range reconcileDeleteComps {
		err = comp.Delete()
		if err != nil {
			errs = append(errs, err)
		}
	}

	if len(errs) > 0 {
		return utilerrors.NewAggregate(errs)
	}

	// Update DashboardURL after successful reconcile
	if endpoint, routerErr := routerComp.GetRouteEndpoint(reconcileCtx.Ctx); routerErr != nil {
		klog.Warningf("failed to get route endpoint for cluster %s: %v", reconcileCtx.Cluster.Metadata.WorkspaceName(), routerErr)
	} else {
		if reconcileCtx.Cluster.Status == nil {
			reconcileCtx.Cluster.Status = &v1.ClusterStatus{}
		}

		reconcileCtx.Cluster.Status.DashboardURL = endpoint
	}

	return nil
}

// reconcileAcceleratorOperators invokes registered operators by default. The
// operator owns node labels and annotations; Legacy components still own all
// workload deployment and deletion.
func (c *NativeKubernetesClusterReconciler) reconcileAcceleratorOperators(reconcileCtx *ReconcileContext) error {
	reconcileCtx.acceleratorOperators = nil
	candidates := map[string]acceleratoroperator.AcceleratorOperator{}

	if c.acceleratorMgr == nil {
		reconcileCtx.acceleratorOperators = candidates
		return nil
	}

	for _, acceleratorType := range c.acceleratorMgr.SupportPlugins() {
		plugin, ok := c.acceleratorMgr.GetPlugin(acceleratorType)
		if !ok {
			continue
		}

		opCtx := &acceleratoroperator.OperatorContext{Cluster: reconcileCtx.Cluster, Client: reconcileCtx.ctrClient, Namespace: reconcileCtx.clusterNamespace}

		acceleratorOperator, err := publicaccelerator.ResolveOperator(reconcileCtx.Ctx, plugin, opCtx, c.acceleratorMgr)
		if err != nil {
			return errors.Wrapf(err, "create accelerator operator %s", acceleratorType)
		}

		if acceleratorOperator == nil {
			continue // Plugins without a factory retain the Legacy path.
		}

		candidates[acceleratorType] = acceleratorOperator
	}

	if len(candidates) > 1 {
		return errors.Errorf("multiple accelerator operators match cluster: %d", len(candidates))
	}
	// Publish matching only after discovery succeeds; an API error must not select Legacy.
	reconcileCtx.acceleratorOperators = candidates

	if len(candidates) == 0 {
		return nil
	}

	var errs []error

	for acceleratorType, acceleratorOperator := range candidates {
		operatorContext := &acceleratoroperator.OperatorContext{Cluster: reconcileCtx.Cluster, Client: reconcileCtx.ctrClient, Namespace: reconcileCtx.clusterNamespace}

		if err := acceleratorOperator.Reconcile(reconcileCtx.Ctx, operatorContext); err != nil {
			errs = append(errs, errors.Wrapf(err, "reconcile accelerator operator %s", acceleratorType))
			continue
		}

		if err := acceleratorOperator.Status(reconcileCtx.Ctx, operatorContext); err != nil {
			errs = append(errs, errors.Wrapf(err, "accelerator operator %s", acceleratorOperator.Name()))
		}
	}

	return utilerrors.NewAggregate(errs)
}

// inferenceScrapeRules derives the metrics-scrape adjustments for this cluster
// from the engines registered in its workspace.
//
// A listing failure is not fatal: it yields the zero value, which renders the
// inference job exactly as it did before engines could declare capabilities.
// Failing the whole cluster reconcile over a capability refinement would be a
// worse outcome than scraping one engine that asked not to be scraped.
func (c *NativeKubernetesClusterReconciler) inferenceScrapeRules(cluster *v1.Cluster) metrics.InferenceScrapeRules {
	if c.storage == nil {
		return metrics.InferenceScrapeRules{}
	}

	engines, err := c.storage.ListEngine(storage.ListOption{
		Filters: []storage.Filter{
			{
				Column:   "metadata->workspace",
				Operator: "eq",
				Value:    strconv.Quote(cluster.Metadata.Workspace),
			},
		},
	})
	if err != nil {
		klog.Warningf("failed to list engines for cluster %s, falling back to scraping every inference pod: %v",
			cluster.Metadata.WorkspaceName(), err)

		return metrics.InferenceScrapeRules{}
	}

	return metrics.BuildInferenceScrapeRules(engines, v1.DefaultMetricsExportPort, v1.DefaultMetricsExportPath)
}

func (c *NativeKubernetesClusterReconciler) ComputeAdditionalComponents(reconcileCtx *ReconcileContext,
	imagePrefix string) ([]component.Component, []component.Component) {
	reconcileComps := []component.Component{}
	reconcileDeleteComps := []component.Component{}

	// Accelerator Operators only synchronize GPU Operator compatibility state;
	// Metrics and HAMi remain the workload owners on this path.
	metricsComp := metrics.NewMetricsComponent(reconcileCtx.Cluster,
		reconcileCtx.clusterNamespace, imagePrefix, ImagePullSecretName,
		c.metricsRemoteWriteURL, *reconcileCtx.kubernetesClusterConfig, reconcileCtx.ctrClient, c.acceleratorMgr).
		WithAcceleratorOperators(reconcileCtx.acceleratorOperators).
		WithInferenceScrapeRules(c.inferenceScrapeRules(reconcileCtx.Cluster)).
		WithCacheProviders(c.cacheProviders)
	reconcileComps = append(reconcileComps, metricsComp)

	hamiComp := hami.NewHAMiComponent(reconcileCtx.Cluster,
		reconcileCtx.clusterNamespace, imagePrefix, ImagePullSecretName,
		*reconcileCtx.kubernetesClusterConfig, reconcileCtx.ctrClient, c.acceleratorMgr)
	if reconcileCtx.Cluster.Spec.AcceleratorVirtualizationEnabled() {
		reconcileComps = append(reconcileComps, hamiComp)
	} else {
		reconcileDeleteComps = append(reconcileDeleteComps, hamiComp)
	}

	return reconcileComps, reconcileDeleteComps
}

func (c *NativeKubernetesClusterReconciler) ReconcileDelete(ctx context.Context, cluster *v1.Cluster) error {
	WriteEarlyDeleting(cluster, c.storage)

	reconcileCtx := &ReconcileContext{
		Cluster: cluster,
		Ctx:     ctx,

		clusterNamespace: util.ClusterNamespace(cluster),
	}

	err := c.generateConfig(reconcileCtx)
	if err != nil {
		return errors.Wrap(err, "failed to generate config")
	}

	return c.reconcileDelete(reconcileCtx)
}

func (c *NativeKubernetesClusterReconciler) reconcileDelete(reconcileCtx *ReconcileContext) error {
	if err := c.cleanupScheduling(reconcileCtx, true); err != nil {
		return err
	}

	ns := generateInstallNs(reconcileCtx.Cluster)

	err := reconcileCtx.ctrClient.Get(reconcileCtx.Ctx, client.ObjectKey{Name: ns.Name}, ns)
	if err != nil {
		if apierrors.IsNotFound(err) {
			// Namespace deletion does not remove cluster-scoped Operator dependencies.
			return c.deleteAcceleratorOperators(reconcileCtx)
		}

		return errors.Wrap(err, "failed to get namespace")
	}

	if ns.DeletionTimestamp != nil {
		return errors.New("waiting for namespace deletion")
	}

	if reconcileCtx.Cluster.Status != nil && reconcileCtx.Cluster.Status.Cache != nil {
		reconcileCtx.ImageRegistry, err = getUsedImageRegistries(reconcileCtx.Cluster, c.storage)
		if err != nil {
			return errors.Wrap(err, "get image registry for cache cleanup")
		}
	}

	if err := c.deleteCache(reconcileCtx); err != nil {
		return err
	}

	if err := c.deleteClusterComponents(reconcileCtx); err != nil {
		return err
	}

	err = reconcileCtx.ctrClient.Delete(reconcileCtx.Ctx, ns)
	if err != nil {
		return errors.Wrap(err, "failed to delete namespace")
	}

	return errors.New("waiting for namespace deletion")
}

func (c *NativeKubernetesClusterReconciler) deleteClusterComponents(
	reconcileCtx *ReconcileContext,
) error {
	var errs []error

	if shouldDeleteAcceleratorVirtualizationComponent(reconcileCtx.Cluster) {
		hamiComp := hami.NewHAMiComponent(reconcileCtx.Cluster,
			reconcileCtx.clusterNamespace, "", ImagePullSecretName,
			*reconcileCtx.kubernetesClusterConfig, reconcileCtx.ctrClient, c.acceleratorMgr)

		if err := hamiComp.Delete(); err != nil {
			errs = append(errs, errors.Wrap(err, "failed to delete accelerator virtualization component"))
		}
	}

	metricsComp := metrics.NewMetricsComponent(reconcileCtx.Cluster,
		reconcileCtx.clusterNamespace, "", ImagePullSecretName,
		c.metricsRemoteWriteURL, *reconcileCtx.kubernetesClusterConfig, reconcileCtx.ctrClient, c.acceleratorMgr)
	if err := metricsComp.Delete(); err != nil {
		errs = append(errs, errors.Wrap(err, "failed to delete metrics component"))
	}

	routerComp := router.NewRouterComponent(reconcileCtx.Cluster,
		reconcileCtx.clusterNamespace, "", ImagePullSecretName,
		*reconcileCtx.kubernetesClusterConfig, reconcileCtx.ctrClient)
	if err := routerComp.Delete(); err != nil {
		errs = append(errs, errors.Wrap(err, "failed to delete router component"))
	}

	if len(errs) > 0 {
		return utilerrors.NewAggregate(errs)
	}

	// Operators may own cluster-scoped dependencies still needed while workloads delete.
	return c.deleteAcceleratorOperators(reconcileCtx)
}

func (c *NativeKubernetesClusterReconciler) deleteAcceleratorOperators(reconcileCtx *ReconcileContext) error {
	var errs []error

	if c.acceleratorMgr != nil {
		for _, acceleratorType := range c.acceleratorMgr.SupportPlugins() {
			plugin, ok := c.acceleratorMgr.GetPlugin(acceleratorType)
			if !ok {
				continue
			}

			factory, ok := plugin.(publicaccelerator.OperatorFactory)
			if !ok {
				continue
			}

			// Cleanup still applies after hardware discovery labels disappear.
			acceleratorOperator, err := factory.NewKubernetesOperator(reconcileCtx.Cluster, c.acceleratorMgr)
			if err != nil {
				errs = append(errs, errors.Wrapf(err, "create accelerator operator %s for deletion", acceleratorType))
				continue
			}

			if acceleratorOperator == nil {
				continue
			}

			operatorContext := &acceleratoroperator.OperatorContext{
				Cluster: reconcileCtx.Cluster, Client: reconcileCtx.ctrClient, Namespace: reconcileCtx.clusterNamespace,
			}
			if err := acceleratorOperator.Delete(reconcileCtx.Ctx, operatorContext); err != nil {
				errs = append(errs, errors.Wrapf(err, "failed to delete accelerator operator %s state", acceleratorType))
			}
		}
	}

	return utilerrors.NewAggregate(errs)
}

func shouldDeleteAcceleratorVirtualizationComponent(cluster *v1.Cluster) bool {
	if cluster == nil {
		return false
	}

	if cluster.Spec != nil && cluster.Spec.AcceleratorVirtualizationEnabled() {
		return true
	}

	if cluster.Status == nil || cluster.Status.ComponentStatus == nil {
		return false
	}

	_, ok := cluster.Status.ComponentStatus[v1.ComponentStatusAcceleratorVirtualizationKey]

	return ok
}

func (c *NativeKubernetesClusterReconciler) cleanupScheduling(rc *ReconcileContext, restoreNodes bool) error {
	restoreDevices := shouldDeleteAcceleratorVirtualizationComponent(rc.Cluster)
	if !restoreNodes && !restoreDevices {
		return nil
	}

	ctx, cancel := context.WithTimeout(rc.Ctx, schedulingTimeout)
	defer cancel()

	nodes := &corev1.NodeList{}
	if err := rc.ctrClient.List(ctx, nodes); err != nil {
		return errors.Wrap(err, "list nodes for scheduling cleanup")
	}

	var errs []error
	if restoreNodes {
		errs = append(errs, c.nodeManager.Cleanup(rc, nodes.Items))
	}

	if restoreDevices {
		errs = append(errs, c.deviceManager.Cleanup(rc, nodes.Items))
	}

	return utilerrors.NewAggregate(errs)
}

func (c *NativeKubernetesClusterReconciler) syncNodeResources(rc *ReconcileContext) error {
	// Only this pass's inventory can authorize new device cordons.
	current, resourceErr := c.calculateResources(rc)

	var inventory map[string]*v1.NodeResourceStatus
	if current != nil {
		inventory = current.NodeResources
	}

	// Scheduling needs live labels, annotations and resource versions even if pod collection failed.
	ctx, cancel := context.WithTimeout(rc.Ctx, schedulingTimeout)
	defer cancel()

	nodes := &corev1.NodeList{}
	if err := rc.ctrClient.List(ctx, nodes); err != nil {
		return utilerrors.NewAggregate([]error{resourceErr, errors.Wrap(err, "list nodes for scheduling")})
	}

	// Node and device policies are independent. Always merge their confirmed results.
	unschedulable, nodeErr := c.nodeManager.Sync(rc, nodes.Items)
	devices, deviceErr := c.deviceManager.Sync(rc, nodes.Items, inventory)

	if current != nil && len(inventory) != len(nodes.Items) {
		resourceErr = errors.New("node list changed during resource collection")
	}

	rc.Cluster.Status.ResourceInfo = mergeNodeResources(current, rc.Cluster.Status.ResourceInfo, unschedulable, devices)

	return utilerrors.NewAggregate([]error{resourceErr, nodeErr, deviceErr})
}

// calculateResources calculates the allocatable and available resources of the cluster.
func (c *NativeKubernetesClusterReconciler) calculateResources(
	reconcileCtx *ReconcileContext,
) (*v1.ClusterResources, error) {
	parsers := map[string]resourceparser.ResourceParser{}
	if c.acceleratorMgr != nil {
		parsers = c.acceleratorMgr.GetAllParsers()
	}

	resourceClient := resourceview.NewK8sResourceClient(reconcileCtx.ctrClient, parsers)
	resourceBuilder := resourceview.NewResourceViewBuilder(resourceClient)

	return resourceBuilder.BuildClusterResources(reconcileCtx.Ctx, reconcileCtx.Cluster)
}

func mergeNodeResources(
	current, previous *v1.ClusterResources, nodes map[string]bool, devices map[string]deviceStatus,
) *v1.ClusterResources {
	// Capacity and allocations must come from the same collection as the cluster totals.
	complete := current != nil && len(current.NodeResources) == len(nodes)

	for _, status := range devices {
		if status.inventoryUnavailable {
			complete = false
			break
		}
	}

	if !complete && previous != nil {
		current = previous
	}

	if current == nil {
		current = &v1.ClusterResources{}
	}

	if current.NodeResources == nil {
		current.NodeResources = make(map[string]*v1.NodeResourceStatus)
	}

	// Scheduling flags are independent of resource totals and may advance during a collection failure.
	for name, disabled := range nodes {
		node := current.NodeResources[name]
		if node == nil {
			node = &v1.NodeResourceStatus{}
			current.NodeResources[name] = node
		}

		node.Unschedulable = ptr.To(disabled)

		var old *v1.NodeResourceStatus
		if previous != nil {
			old = previous.NodeResources[name]
		}

		mergeDeviceScheduling(node.Devices, old, devices[name])
	}

	return current
}

func mergeDeviceScheduling(current []*v1.DeviceResource, previous *v1.NodeResourceStatus, status deviceStatus) {
	// A failed read may retain usability only for the same device on the same node.
	var usable map[string]*bool
	if status.present == nil && previous != nil {
		usable = make(map[string]*bool, len(previous.Devices))

		for _, device := range previous.Devices {
			if device != nil {
				usable[device.UUID] = device.Usable
			}
		}
	}

	for _, device := range current {
		if device == nil {
			continue
		}

		switch {
		case status.present == nil:
			device.Usable = usable[device.UUID]
		case !status.present.Has(device.UUID) || status.disabled == nil:
			// Retained capacity is not evidence of a current device cordon.
			device.Usable = nil
		default:
			device.Usable = ptr.To(!status.disabled.Has(device.UUID))
		}
	}
}
