package options

import (
	"net/url"
	"strings"

	"github.com/pkg/errors"
	"github.com/spf13/pflag"
)

type AlertOptions struct {
	ConsoleExternalURL string
	WebhookDenyCIDRs   []string
	WebhookAllowCIDRs  []string
}

func NewAlertOptions() *AlertOptions {
	return &AlertOptions{}
}

func (o *AlertOptions) AddFlags(fs *pflag.FlagSet) {
	fs.StringVar(&o.ConsoleExternalURL, "console-external-url", o.ConsoleExternalURL,
		"URL users open the console at; alert webhook messages link to it. Empty leaves the links out")
	fs.StringSliceVar(&o.WebhookDenyCIDRs, "alert-webhook-deny-cidrs", o.WebhookDenyCIDRs,
		"CIDRs alert webhooks may not connect to, in addition to loopback, link-local, unspecified and multicast addresses")
	fs.StringSliceVar(&o.WebhookAllowCIDRs, "alert-webhook-allow-cidrs", o.WebhookAllowCIDRs,
		"CIDRs alert webhooks may connect to although denied by default, e.g. 127.0.0.0/8 for a local test receiver")
}

func (o *AlertOptions) Validate() error {
	if o.ConsoleExternalURL == "" {
		return nil
	}

	u, err := url.Parse(o.ConsoleExternalURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.RawQuery != "" || u.Fragment != "" {
		return errors.Errorf("invalid --console-external-url %q: must be an http or https URL without query or fragment", o.ConsoleExternalURL)
	}

	o.ConsoleExternalURL = strings.TrimRight(o.ConsoleExternalURL, "/")

	return nil
}
