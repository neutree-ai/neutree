package options

import (
	"github.com/spf13/pflag"
)

// APIOptions describe how workloads on clusters reach neutree-api.
type APIOptions struct {
	ExternalURL string
}

func NewAPIOptions() *APIOptions {
	return &APIOptions{}
}

func (o *APIOptions) AddFlags(fs *pflag.FlagSet) {
	fs.StringVar(&o.ExternalURL, "api-external-url", o.ExternalURL,
		"neutree-api URL that jobs on clusters use; empty disables job artifact uploads, access log datasets and benchmarks")
}
