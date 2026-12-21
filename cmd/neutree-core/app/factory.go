package app

import (
	"github.com/pkg/errors"

	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/cmd/neutree-core/app/config"
	"github.com/neutree-ai/neutree/controllers"
	"github.com/neutree-ai/neutree/internal/cluster/staticnode"
	"github.com/neutree-ai/neutree/internal/model_registry"
	"github.com/neutree-ai/neutree/pkg/scheme"
	"github.com/neutree-ai/neutree/pkg/storage"
)

type ControllerOptions struct {
	config      *config.CoreConfig
	beforeHooks []controllers.HookFunc
	afterHooks  []controllers.HookFunc
	name        string

	scheme  *scheme.Scheme
	storage storage.ObjectStorage
}

// ControllerFactory defines a function type for creating controllers
type ControllerFactory func(opts *ControllerOptions) (controllers.Controller, error)

func NewClusterControllerFactory() ControllerFactory {
	return func(opts *ControllerOptions) (controllers.Controller, error) {
		clusterController, err := controllers.NewClusterController(
			&controllers.ClusterControllerOption{
				CacheProviders:          opts.config.ClusterCacheProviders,
				Storage:                 opts.config.Storage,
				Gw:                      opts.config.Gateway,
				AcceleratorManager:      opts.config.AcceleratorManager,
				ObsCollectConfigManager: opts.config.ObsCollectConfigManager,
				MetricsRemoteWriteURL:   opts.config.ClusterControllerConfig.MetricsRemoteWriteURL,
				DefaultClusterVersion:   opts.config.ClusterControllerConfig.DefaultClusterVersion,
			},
		)

		if err != nil {
			return nil, errors.Wrapf(err, "failed to create cluster controller")
		}

		// Create a new controller with the provided options
		ctrl := controllers.NewController(opts.name,
			controllers.WithWorkers(opts.config.ControllerConfig.Workers),
			controllers.WithBeforeReconcileHook(opts.beforeHooks),
			controllers.WithAfterReconcileHook(opts.afterHooks),
			controllers.WithReconciler(clusterController),
			controllers.WithObject(&v1.Cluster{}),
			controllers.WithScheme(opts.scheme),
			controllers.WithStorage(opts.storage),
		)

		return ctrl, nil
	}
}

func NewEngineControllerFactory() ControllerFactory {
	return func(opts *ControllerOptions) (controllers.Controller, error) {
		engineController, err := controllers.NewEngineController(&controllers.EngineControllerOption{
			Storage: opts.config.Storage,
		})
		if err != nil {
			return nil, errors.Wrapf(err, "failed to create engine controller")
		}

		ctrl := controllers.NewController(opts.name,
			controllers.WithWorkers(opts.config.ControllerConfig.Workers),
			controllers.WithBeforeReconcileHook(opts.beforeHooks),
			controllers.WithAfterReconcileHook(opts.afterHooks),
			controllers.WithReconciler(engineController),
			controllers.WithObject(&v1.Engine{}),
			controllers.WithScheme(opts.scheme),
			controllers.WithStorage(opts.storage),
		)

		return ctrl, nil
	}
}

func NewEndpointControllerFactory() ControllerFactory {
	return func(opts *ControllerOptions) (controllers.Controller, error) {
		endpointController, err := controllers.NewEndpointController(&controllers.EndpointControllerOption{
			KVCacheProviders: opts.config.KVCacheProviders,
			Storage:          opts.config.Storage,
			Gw:               opts.config.Gateway,
			AcceleratorMgr:   opts.config.AcceleratorManager,
		})
		if err != nil {
			return nil, errors.Wrapf(err, "failed to create endpoint controller")
		}

		ctrl := controllers.NewController(opts.name,
			controllers.WithWorkers(opts.config.ControllerConfig.Workers),
			controllers.WithBeforeReconcileHook(opts.beforeHooks),
			controllers.WithAfterReconcileHook(opts.afterHooks),
			controllers.WithReconciler(endpointController),
			controllers.WithObject(&v1.Endpoint{}),
			controllers.WithScheme(opts.scheme),
			controllers.WithStorage(opts.storage),
		)

		return ctrl, nil
	}
}

func NewRoleControllerFactory() ControllerFactory {
	return func(opts *ControllerOptions) (controllers.Controller, error) {
		roleController, err := controllers.NewRoleController(&controllers.RoleControllerOption{
			Storage: opts.config.Storage,
		})
		if err != nil {
			return nil, errors.Wrapf(err, "failed to create role controller")
		}

		ctrl := controllers.NewController(opts.name,
			controllers.WithWorkers(opts.config.ControllerConfig.Workers),
			controllers.WithBeforeReconcileHook(opts.beforeHooks),
			controllers.WithAfterReconcileHook(opts.afterHooks),
			controllers.WithReconciler(roleController),
			controllers.WithObject(&v1.Role{}),
			controllers.WithScheme(opts.scheme),
			controllers.WithStorage(opts.storage),
		)

		return ctrl, nil
	}
}

func NewRoleAssignmentControllerFactory() ControllerFactory {
	return func(opts *ControllerOptions) (controllers.Controller, error) {
		roleAssignmentController, err := controllers.NewRoleAssignmentController(&controllers.RoleAssignmentControllerOption{
			Storage: opts.config.Storage,
		})
		if err != nil {
			return nil, errors.Wrapf(err, "failed to create role assignment controller")
		}

		ctrl := controllers.NewController(opts.name,
			controllers.WithWorkers(opts.config.ControllerConfig.Workers),
			controllers.WithBeforeReconcileHook(opts.beforeHooks),
			controllers.WithAfterReconcileHook(opts.afterHooks),
			controllers.WithReconciler(roleAssignmentController),
			controllers.WithObject(&v1.RoleAssignment{}),
			controllers.WithScheme(opts.scheme),
			controllers.WithStorage(opts.storage),
		)

		return ctrl, nil
	}
}

func NewWorkspaceControllerFactory() ControllerFactory {
	return func(opts *ControllerOptions) (controllers.Controller, error) {
		workspaceController, err := controllers.NewWorkspaceController(&controllers.WorkspaceControllerOption{
			Storage:           opts.config.Storage,
			BuiltinRegistries: builtinModelRegistryConfig(opts),
		})
		if err != nil {
			return nil, errors.Wrapf(err, "failed to create workspace controller")
		}

		ctrl := controllers.NewController(opts.name,
			controllers.WithWorkers(opts.config.ControllerConfig.Workers),
			controllers.WithBeforeReconcileHook(opts.beforeHooks),
			controllers.WithAfterReconcileHook(opts.afterHooks),
			controllers.WithReconciler(workspaceController),
			controllers.WithObject(&v1.Workspace{}),
			controllers.WithScheme(opts.scheme),
			controllers.WithStorage(opts.storage),
		)

		return ctrl, nil
	}
}

func NewApiKeyControllerFactory() ControllerFactory {
	return func(opts *ControllerOptions) (controllers.Controller, error) {
		apiKeyController, err := controllers.NewApiKeyController(&controllers.ApiKeyControllerOption{
			Storage: opts.config.Storage,
			Gw:      opts.config.Gateway,
		})
		if err != nil {
			return nil, errors.Wrapf(err, "failed to create api key controller")
		}

		ctrl := controllers.NewController(opts.name,
			controllers.WithWorkers(opts.config.ControllerConfig.Workers),
			controllers.WithBeforeReconcileHook(opts.beforeHooks),
			controllers.WithAfterReconcileHook(opts.afterHooks),
			controllers.WithReconciler(apiKeyController),
			controllers.WithObject(&v1.ApiKey{}),
			controllers.WithScheme(opts.scheme),
			controllers.WithStorage(opts.storage),
		)

		return ctrl, nil
	}
}

func NewImageRegistryControllerFactory() ControllerFactory {
	return func(opts *ControllerOptions) (controllers.Controller, error) {
		imageRegistryController, err := controllers.NewImageRegistryController(&controllers.ImageRegistryControllerOption{
			Storage:           opts.config.Storage,
			ImageService:      opts.config.ImageService,
			RepositoryService: opts.config.RepositoryService,
		})
		if err != nil {
			return nil, errors.Wrapf(err, "failed to create image registry controller")
		}

		ctrl := controllers.NewController(opts.name,
			controllers.WithWorkers(opts.config.ControllerConfig.Workers),
			controllers.WithBeforeReconcileHook(opts.beforeHooks),
			controllers.WithAfterReconcileHook(opts.afterHooks),
			controllers.WithReconciler(imageRegistryController),
			controllers.WithObject(&v1.ImageRegistry{}),
			controllers.WithScheme(opts.scheme),
			controllers.WithStorage(opts.storage),
		)

		return ctrl, nil
	}
}

func NewModelCatalogControllerFactory() ControllerFactory {
	return func(opts *ControllerOptions) (controllers.Controller, error) {
		modelCatalogController, err := controllers.NewModelCatalogController(&controllers.ModelCatalogControllerOption{
			Storage: opts.config.Storage,
		})
		if err != nil {
			return nil, errors.Wrapf(err, "failed to create model catalog controller")
		}

		ctrl := controllers.NewController(opts.name,
			controllers.WithWorkers(opts.config.ControllerConfig.Workers),
			controllers.WithBeforeReconcileHook(opts.beforeHooks),
			controllers.WithAfterReconcileHook(opts.afterHooks),
			controllers.WithReconciler(modelCatalogController),
			controllers.WithObject(&v1.ModelCatalog{}),
			controllers.WithScheme(opts.scheme),
			controllers.WithStorage(opts.storage),
		)

		return ctrl, nil
	}
}

func NewAlertReceiverControllerFactory() ControllerFactory {
	return func(opts *ControllerOptions) (controllers.Controller, error) {
		alertReceiverController, err := controllers.NewAlertReceiverController(&controllers.AlertReceiverControllerOption{
			Storage: opts.config.Storage,
		})
		if err != nil {
			return nil, errors.Wrapf(err, "failed to create alert receiver controller")
		}

		ctrl := controllers.NewController(opts.name,
			controllers.WithWorkers(opts.config.ControllerConfig.Workers),
			controllers.WithBeforeReconcileHook(opts.beforeHooks),
			controllers.WithAfterReconcileHook(opts.afterHooks),
			controllers.WithReconciler(alertReceiverController),
			controllers.WithObject(&v1.AlertReceiver{}),
			controllers.WithScheme(opts.scheme),
			controllers.WithStorage(opts.storage),
		)

		return ctrl, nil
	}
}

func NewModelRegistryControllerFactory() ControllerFactory {
	return func(opts *ControllerOptions) (controllers.Controller, error) {
		modelRegistryController, err := controllers.NewModelRegistryController(&controllers.ModelRegistryControllerOption{
			Storage: opts.config.Storage,
		})
		if err != nil {
			return nil, errors.Wrapf(err, "failed to create model registry controller")
		}

		ctrl := controllers.NewController(opts.name,
			controllers.WithWorkers(opts.config.ControllerConfig.Workers),
			controllers.WithBeforeReconcileHook(opts.beforeHooks),
			controllers.WithAfterReconcileHook(opts.afterHooks),
			controllers.WithReconciler(modelRegistryController),
			controllers.WithObject(&v1.ModelRegistry{}),
			controllers.WithScheme(opts.scheme),
			controllers.WithStorage(opts.storage),
		)

		return ctrl, nil
	}
}

func NewStaticNodeClusterControllerFactory() ControllerFactory {
	return func(opts *ControllerOptions) (controllers.Controller, error) {
		staticNodeClusterController, err := controllers.NewStaticNodeClusterController(
			&controllers.StaticNodeClusterControllerOption{
				Storage:                    opts.config.Storage,
				AcceleratorProfileProvider: opts.config.AcceleratorManager,
				MetricsRemoteWriteURL:      opts.config.ClusterControllerConfig.MetricsRemoteWriteURL,
			},
		)
		if err != nil {
			return nil, errors.Wrapf(err, "failed to create static node cluster controller")
		}

		ctrl := controllers.NewController(opts.name,
			controllers.WithWorkers(opts.config.ControllerConfig.Workers),
			controllers.WithBeforeReconcileHook(opts.beforeHooks),
			controllers.WithAfterReconcileHook(opts.afterHooks),
			controllers.WithReconciler(staticNodeClusterController),
			controllers.WithObject(&v1.StaticNodeCluster{}),
			controllers.WithScheme(opts.scheme),
			controllers.WithStorage(opts.storage),
		)

		return ctrl, nil
	}
}

func NewStaticNodeControllerFactory() ControllerFactory {
	return func(opts *ControllerOptions) (controllers.Controller, error) {
		staticNodeController, err := controllers.NewStaticNodeController(&controllers.StaticNodeControllerOption{
			Storage:       opts.config.Storage,
			RunnerFactory: staticnode.NewSSHRunnerFactory(),
			Reconciler: &staticnode.Reconciler{
				AcceleratorManager: opts.config.AcceleratorManager,
				HeadReadyChecker: &staticnode.ClusterHeadReadyChecker{
					Storage: opts.config.Storage,
				},
			},
		})
		if err != nil {
			return nil, errors.Wrapf(err, "failed to create static node controller")
		}

		ctrl := controllers.NewController(opts.name,
			controllers.WithWorkers(opts.config.ControllerConfig.Workers),
			controllers.WithBeforeReconcileHook(opts.beforeHooks),
			controllers.WithAfterReconcileHook(opts.afterHooks),
			controllers.WithReconciler(staticNodeController),
			controllers.WithObject(&v1.StaticNode{}),
			controllers.WithScheme(opts.scheme),
			controllers.WithStorage(opts.storage),
		)

		return ctrl, nil
	}
}

func NewUserProfileControllerFactory() ControllerFactory {
	return func(opts *ControllerOptions) (controllers.Controller, error) {
		userProfileController, err := controllers.NewUserProfileController(&controllers.UserProfileControllerOption{
			Storage:    opts.config.Storage,
			AuthClient: opts.config.AuthClient,
		})
		if err != nil {
			return nil, errors.Wrapf(err, "failed to create user profile controller")
		}

		ctrl := controllers.NewController(opts.name,
			controllers.WithWorkers(opts.config.ControllerConfig.Workers),
			controllers.WithBeforeReconcileHook(opts.beforeHooks),
			controllers.WithAfterReconcileHook(opts.afterHooks),
			controllers.WithReconciler(userProfileController),
			controllers.WithObject(&v1.UserProfile{}),
			controllers.WithScheme(opts.scheme),
			controllers.WithStorage(opts.storage),
		)

		return ctrl, nil
	}
}

func NewExternalEndpointControllerFactory() ControllerFactory {
	return func(opts *ControllerOptions) (controllers.Controller, error) {
		externalEndpointController, err := controllers.NewExternalEndpointController(&controllers.ExternalEndpointControllerOption{
			Storage: opts.config.Storage,
			Gw:      opts.config.Gateway,
		})
		if err != nil {
			return nil, errors.Wrapf(err, "failed to create external endpoint controller")
		}

		ctrl := controllers.NewController(opts.name,
			controllers.WithWorkers(opts.config.ControllerConfig.Workers),
			controllers.WithBeforeReconcileHook(opts.beforeHooks),
			controllers.WithAfterReconcileHook(opts.afterHooks),
			controllers.WithReconciler(externalEndpointController),
			controllers.WithObject(&v1.ExternalEndpoint{}),
			controllers.WithScheme(opts.scheme),
			controllers.WithStorage(opts.storage),
		)

		return ctrl, nil
	}
}

// builtinModelRegistryConfig reads the built-in registry configuration, treating
// its absence as "provision nothing". A build or a test that leaves the section
// unset gets an offline deployment, which is the safe end of the switch.
func builtinModelRegistryConfig(opts *ControllerOptions) model_registry.BuiltinConfig {
	if opts.config.ModelRegistryConfig == nil {
		return model_registry.BuiltinConfig{}
	}

	return opts.config.ModelRegistryConfig.Builtin
}

func NewIdentitySourceControllerFactory() ControllerFactory {
	return func(opts *ControllerOptions) (controllers.Controller, error) {
		identitySourceController, err := controllers.NewIdentitySourceController(&controllers.IdentitySourceControllerOption{
			Storage:    opts.config.Storage,
			AuthClient: opts.config.AuthClient,
		})
		if err != nil {
			return nil, errors.Wrapf(err, "failed to create identity source controller")
		}

		ctrl := controllers.NewController(opts.name,
			controllers.WithWorkers(opts.config.ControllerConfig.Workers),
			controllers.WithBeforeReconcileHook(opts.beforeHooks),
			controllers.WithAfterReconcileHook(opts.afterHooks),
			controllers.WithReconciler(identitySourceController),
			controllers.WithObject(&v1.IdentitySource{}),
			controllers.WithScheme(opts.scheme),
			controllers.WithStorage(opts.storage),
		)

		return ctrl, nil
	}
}

// NewLogSinkControllerFactory builds the log sink controller, which runs its
// own aggregate loop rather than the per-object base controller.
func NewLogSinkControllerFactory() ControllerFactory {
	return func(opts *ControllerOptions) (controllers.Controller, error) {
		cfg := opts.config.LogSinkConfig
		if cfg == nil {
			return nil, errors.New("log sink config is required")
		}

		ctrl, err := controllers.NewLogSinkController(&controllers.LogSinkControllerOption{
			Storage:              opts.config.Storage,
			Syncer:               cfg.Syncer,
			MetricsURL:           cfg.MetricsURL,
			TracePipelineEnabled: cfg.TracePipelineEnabled,
		})
		if err != nil {
			return nil, errors.Wrapf(err, "failed to create log sink controller")
		}

		return ctrl, nil
	}
}

func NewJobControllerFactory() ControllerFactory {
	return func(opts *ControllerOptions) (controllers.Controller, error) {
		option := &controllers.JobControllerOption{
			Storage:        opts.config.Storage,
			AcceleratorMgr: opts.config.AcceleratorManager,
		}
		if cfg := opts.config.JobControllerConfig; cfg != nil {
			option.JwtSecret = cfg.JwtSecret
			option.APIExternalURL = cfg.APIExternalURL
		}

		jobController, err := controllers.NewJobController(option)
		if err != nil {
			return nil, errors.Wrapf(err, "failed to create job controller")
		}

		ctrl := controllers.NewController(opts.name,
			controllers.WithWorkers(opts.config.ControllerConfig.Workers),
			controllers.WithBeforeReconcileHook(opts.beforeHooks),
			controllers.WithAfterReconcileHook(opts.afterHooks),
			controllers.WithReconciler(jobController),
			controllers.WithObjectReader(controllers.NewJobReader(opts.storage, opts.scheme)),
		)

		return ctrl, nil
	}
}

func NewDatasetControllerFactory() ControllerFactory {
	return func(opts *ControllerOptions) (controllers.Controller, error) {
		option := &controllers.DatasetControllerOption{
			Storage: opts.config.Storage,
		}
		if cfg := opts.config.JobControllerConfig; cfg != nil {
			option.APIExternalURL = cfg.APIExternalURL
		}

		datasetController, err := controllers.NewDatasetController(option)
		if err != nil {
			return nil, errors.Wrapf(err, "failed to create dataset controller")
		}

		ctrl := controllers.NewController(opts.name,
			controllers.WithWorkers(opts.config.ControllerConfig.Workers),
			controllers.WithBeforeReconcileHook(opts.beforeHooks),
			controllers.WithAfterReconcileHook(opts.afterHooks),
			controllers.WithReconciler(datasetController),
			controllers.WithObject(&v1.Dataset{}),
			controllers.WithScheme(opts.scheme),
			controllers.WithStorage(opts.storage),
		)

		return ctrl, nil
	}
}
