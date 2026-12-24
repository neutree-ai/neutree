package app

import (
	"github.com/pkg/errors"

	"github.com/neutree-ai/neutree/controllers"
)

func NewDatasetControllerFactory() ControllerFactory {
	return func(opts *ControllerOptions) (controllers.Controller, error) {
		option := &controllers.DatasetControllerOption{
			Storage:      opts.config.Storage,
			ImageService: opts.config.ImageService,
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
			controllers.WithObjectReader(controllers.NewDatasetReader(opts.storage, opts.scheme)),
		)

		return ctrl, nil
	}
}
