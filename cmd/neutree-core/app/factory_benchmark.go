package app

import (
	"github.com/pkg/errors"

	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/controllers"
)

func NewBenchmarkControllerFactory() ControllerFactory {
	return func(opts *ControllerOptions) (controllers.Controller, error) {
		option := &controllers.BenchmarkControllerOption{
			Storage: opts.config.Storage,
			Gw:      opts.config.Gateway,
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
			controllers.WithObject(&v1.Benchmark{}),
			controllers.WithScheme(opts.scheme),
			controllers.WithStorage(opts.storage),
		)

		return ctrl, nil
	}
}
