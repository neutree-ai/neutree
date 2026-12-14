package callout

import (
	"flag"
	"fmt"
	"io"
	"strings"
	"sync/atomic"

	"github.com/neutree-ai/neutree/internal/icp/proxy"
)

type Options struct {
	SecretDir, AllowCIDRs, DenyCIDRs, AllowHTTPHosts string
	MaxInflightTotal, MaxStreams                     int
}

func (o *Options) BindFlags(f *flag.FlagSet) {
	f.StringVar(&o.SecretDir, "callout-secret-dir", "", "directory containing callout credentials")
	f.StringVar(&o.AllowCIDRs, "callout-allow-cidrs", "", "CIDRs allowed for callout DNS destinations")
	f.StringVar(&o.DenyCIDRs, "callout-deny-cidrs", "", "CIDRs denied for callout DNS destinations")
	f.StringVar(&o.AllowHTTPHosts, "callout-allow-http-hosts", "", "hosts allowed to use plaintext callout HTTP")
	f.IntVar(&o.MaxInflightTotal, "callout-max-inflight-total", 128, "gateway-wide callout concurrency")
	f.IntVar(&o.MaxStreams, "callout-max-inspected-streams", 256, "maximum active callout streams")
}

func (o *Options) Validate() error {
	network := o.network()
	if err := network.Validate(); err != nil {
		return err
	}

	if o.MaxInflightTotal <= 0 || o.MaxInflightTotal > 4096 {
		return fmt.Errorf("invalid callout concurrency")
	}

	if o.MaxStreams <= 0 {
		return fmt.Errorf("invalid callout stream limit")
	}

	return nil
}

func (o Options) network() NetworkOptions {
	return NetworkOptions{
		AllowCIDRs:       splitCSV(o.AllowCIDRs),
		DenyCIDRs:        splitCSV(o.DenyCIDRs),
		AllowHTTPHosts:   splitCSV(o.AllowHTTPHosts),
		MaxInflightTotal: o.MaxInflightTotal,
	}
}

func splitCSV(value string) []string {
	if value == "" {
		return nil
	}

	parts := strings.Split(value, ",")
	out := make([]string, 0, len(parts))

	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}

	return out
}

type Metrics struct {
	Requests, Errors, ConfigRejected atomic.Uint64
	Inflight, InspectedStreams       func() int
}

func (m *Metrics) WriteMetrics(w io.Writer) {
	fmt.Fprintf(w, "# TYPE neutree_callout_inspected_streams gauge\nneutree_callout_inspected_streams %d\n", value(m.InspectedStreams))
	fmt.Fprintf(w, "# TYPE neutree_callout_inflight gauge\nneutree_callout_inflight %d\n", value(m.Inflight))
	fmt.Fprintf(w, "# TYPE neutree_callout_requests_total counter\nneutree_callout_requests_total %d\n", m.Requests.Load())
	fmt.Fprintf(w, "# TYPE neutree_callout_errors_total counter\nneutree_callout_errors_total %d\n", m.Errors.Load())
	fmt.Fprintf(w, "# TYPE neutree_callout_config_rejected_total counter\nneutree_callout_config_rejected_total %d\n", m.ConfigRejected.Load())
}

func value(fn func() int) int {
	if fn == nil {
		return 0
	}

	return fn()
}

type Plugin struct {
	runtime *Runtime
	metrics *Metrics
}

func New(o Options) *Plugin {
	r := NewRuntime(o.network())
	r.SetSecretDir(o.SecretDir)
	r.SetMaxStreams(o.MaxStreams)

	m := &Metrics{
		Inflight:         r.Inflight,
		InspectedStreams: r.Streams,
	}

	return &Plugin{runtime: r, metrics: m}
}

func (p *Plugin) Factory() proxy.Plugin {
	return func(rc *proxy.RequestContext) any { return p.Hooks(rc) }
}

func (p *Plugin) Hooks(rc *proxy.RequestContext) []any {
	if rc.Config == nil || rc.RouteKey == "" || len(rc.Config.Policies) == 0 {
		return nil
	}

	return newHooks(rc.Config, p.runtime, rc, p.metrics)
}

func (p *Plugin) WriteMetrics(w io.Writer) { p.metrics.WriteMetrics(w) }
func (p *Plugin) RecordConfigRejected()    { p.metrics.ConfigRejected.Add(1) }
