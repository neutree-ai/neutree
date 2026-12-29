package options

import (
	"github.com/spf13/pflag"
)

type ControllerOptions struct {
	Workers              int
	EnableBuiltinEngines bool
}

func NewControllerOptions() *ControllerOptions {
	return &ControllerOptions{
		Workers:              10,
		EnableBuiltinEngines: true,
	}
}

func (o *ControllerOptions) AddFlags(fs *pflag.FlagSet) {
	fs.IntVar(&o.Workers, "controller-workers", o.Workers, "controller workers")
	fs.BoolVar(&o.EnableBuiltinEngines, "enable-builtin-engines", o.EnableBuiltinEngines,
		"automatically create and update built-in engines in every workspace")
}

func (o *ControllerOptions) Validate() error {
	return nil
}
