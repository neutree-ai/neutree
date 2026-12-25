package options

import (
	"github.com/spf13/pflag"
)

type GatewayOptions struct {
	PGDSN             string
	Type              string
	ProxyUrl          string
	InternalProxyUrl  string
	AdminUrl          string
	LogRemoteWriteUrl string
}

func NewGatewayOptions() *GatewayOptions {
	return &GatewayOptions{
		Type:              "none",
		ProxyUrl:          "",
		AdminUrl:          "",
		LogRemoteWriteUrl: "",
	}
}

func (o *GatewayOptions) AddFlags(fs *pflag.FlagSet) {
	fs.StringVar(&o.PGDSN, "gateway-pg-dsn", "", "optional PostgreSQL DSN for inference gateway configuration")
	fs.StringVar(&o.Type, "gateway-type", o.Type, "gateway type")
	fs.StringVar(&o.ProxyUrl, "gateway-proxy-url", o.ProxyUrl, "gateway proxy url")
	fs.StringVar(&o.InternalProxyUrl, "gateway-internal-proxy-url", o.InternalProxyUrl,
		"gateway proxy url as reachable from neutree-core, used by alert probes; the endpoint probe alert rule is off without it")
	fs.StringVar(&o.AdminUrl, "gateway-admin-url", o.AdminUrl, "gateway admin url")
	fs.StringVar(&o.LogRemoteWriteUrl, "gateway-log-remote-write-url", o.LogRemoteWriteUrl, "log remote write url")
}

func (o *GatewayOptions) Validate() error {
	return nil
}
