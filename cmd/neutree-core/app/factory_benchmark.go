package app

import (
	"github.com/pkg/errors"

	"github.com/neutree-ai/neutree/controllers"
)

func NewBenchmarkControllerFactory() ControllerFactory {
	return func(opts *ControllerOptions) (controllers.Controller, error) {
		option := &controllers.BenchmarkControllerOption{
			Storage:      opts.config.Storage,
			ImageService: opts.config.ImageService,
			Gw:           opts.config.Gateway,
		}
		if cfg := opts.config.JobControllerConfig; cfg != nil {
			option.JwtSecret = cfg.JwtSecret
			option.APIExternalURL = cfg.APIExternalURL
		}

		benchmarkController, err := controllers.NewBenchmarkController(option)
		if err != nil {
			return nil, errors.Wrapf(err, "failed to create benchmark controller")
		}

		ctrl := controllers.NewController(opts.name,
			controllers.WithWorkers(opts.config.ControllerConfig.Workers),
			controllers.WithBeforeReconcileHook(opts.beforeHooks),
			controllers.WithAfterReconcileHook(opts.afterHooks),
			controllers.WithReconciler(benchmarkController),
			controllers.WithObjectReader(controllers.NewBenchmarkReader(opts.storage, opts.scheme)),
		)

		return ctrl, nil
	}
}
