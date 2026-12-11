package proxy

import (
	"flag"
	"fmt"
	"io"
	"math"
	"time"

	"github.com/neutree-ai/neutree/internal/icp/callout"
)

const (
	Front   = "front-proxy"
	Cluster = "cluster-router"
)

type Options struct {
	MultipartPrefixLimit                                                                    int64
	MultipartSpillSlots                                                                     int
	MultipartModelTimeout                                                                   time.Duration
	PGDSN                                                                                   string
	Mode, Host, Namespace, Selector, SessionKey, ConfigFile, Kong, Vector, CalloutSecretDir string
	CalloutAllowCIDRs, CalloutDenyCIDRs, CalloutAllowHTTPHosts                              string
	CalloutMaxInflightTotal, CalloutMaxStreams, VectorQueueSize                             int
	Port, Connections                                                                       int
	Connect, Dial, First, Idle, Total, KeepAlive                                            time.Duration
}

func ParseOptions(args []string) (Options, error) {
	var o Options
	var sd string
	var connect, dial, read, total, keepAlive, multipartTimeout float64
	f := flag.NewFlagSet("neutree-gateway", flag.ContinueOnError)
	f.SetOutput(io.Discard)
	f.StringVar(&o.Mode, "mode", Front, "gateway mode")
	f.StringVar(&o.Host, "host", "0.0.0.0", "listen host")
	f.IntVar(&o.Port, "port", 8000, "listen port")
	f.StringVar(&sd, "service-discovery", "", "service discovery")
	f.StringVar(&o.Namespace, "k8s-namespace", "default", "Pod namespace")
	f.StringVar(&o.Selector, "k8s-label-selector", "app=inference", "Pod selector")
	f.StringVar(&o.SessionKey, "session-key", "session_id", "affinity field")
	f.IntVar(&o.Connections, "max-connections-per-backend", 100, "backend connection slots")
	f.Float64Var(&connect, "connect-timeout-seconds", 60, "pool and connection acquisition")
	f.Float64Var(&dial, "sock-connect-timeout-seconds", 10, "socket dial")
	f.Float64Var(&read, "sock-read-timeout-seconds", 600, "socket idle")
	f.Float64Var(&total, "total-timeout-seconds", 0, "overall request timeout (0 disables)")
	f.Float64Var(&keepAlive, "sse-keepalive-seconds", 0, "front proxy SSE heartbeat interval (default 15s; 0 disables)")
	f.Int64Var(&o.MultipartPrefixLimit, "multipart-prefix-limit-bytes", 64<<20, "maximum bytes to scan for the multipart model")
	f.IntVar(&o.MultipartSpillSlots, "multipart-spill-slots", 16, "maximum concurrent multipart prefix files")
	f.Float64Var(&multipartTimeout, "multipart-model-timeout-seconds", 60, "time limit in seconds for finding the multipart model")
	f.StringVar(&o.Kong, "kong-url", "http://kong:8000", "Kong URL")
	f.StringVar(&o.Vector, "vector-url", "http://vector:30122", "usage and trace destination")
	f.StringVar(&o.PGDSN, "pg-dsn", "", "optional PostgreSQL DSN for live configuration")
	f.StringVar(&o.ConfigFile, "config", "", "optional route config JSON")
	f.StringVar(&o.CalloutSecretDir, "callout-secret-dir", "", "directory containing callout credentials")
	f.StringVar(&o.CalloutAllowCIDRs, "callout-allow-cidrs", "", "CIDRs allowed for callout DNS destinations")
	f.StringVar(&o.CalloutDenyCIDRs, "callout-deny-cidrs", "", "CIDRs denied for callout DNS destinations")
	f.StringVar(&o.CalloutAllowHTTPHosts, "callout-allow-http-hosts", "", "hosts allowed to use plaintext callout HTTP")
	f.IntVar(&o.CalloutMaxInflightTotal, "callout-max-inflight-total", 128, "gateway-wide callout concurrency")

	f.IntVar(&o.CalloutMaxStreams, "callout-max-inspected-streams", 256, "maximum active callout streams")
	f.IntVar(&o.VectorQueueSize, "vector-queue-size", 1024, "maximum queued audit records")

	if err := f.Parse(args); err != nil {
		return o, err
	}

	set := map[string]bool{}

	f.Visit(func(fl *flag.Flag) { set[fl.Name] = true })

	if !set["mode"] && (sd == "k8s" || set["k8s-namespace"]) {
		o.Mode = Cluster
	}

	if f.NArg() > 0 {
		return o, fmt.Errorf("unexpected argument %q", f.Arg(0))
	}

	switch o.Mode {
	case Front, Cluster:
	default:
		return o, fmt.Errorf("unknown mode %q", o.Mode)
	}

	if sd != "" && sd != "k8s" {
		return o, fmt.Errorf("unknown discovery %q", sd)
	}

	if o.MultipartPrefixLimit <= 0 || o.MultipartSpillSlots <= 0 || multipartTimeout <= 0 {
		return o, fmt.Errorf("multipart limits and timeout must be positive")
	}

	if o.Port < 0 || o.Port > 65535 || o.Connections < 0 || o.Connections > 65535 {
		return o, fmt.Errorf("port and connection limit must be in [0, 65535]")
	}

	if err := o.validateCallout(); err != nil {
		return o, err
	}

	if o.Mode == Front {
		if !set["connect-timeout-seconds"] {
			connect = 10
		}

		if !set["sock-read-timeout-seconds"] {
			read = 120
		}

		if !set["sse-keepalive-seconds"] {
			keepAlive = 15
		}
	}

	for _, v := range []float64{connect, dial, read, total, keepAlive, multipartTimeout} {
		if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 || v > 604800 {
			return o, fmt.Errorf("invalid timeout %v", v)
		}
	}

	o.Connect = time.Duration(connect * 1e9)
	o.Dial = time.Duration(dial * 1e9)
	o.Idle = time.Duration(read * 1e9)
	o.Total = time.Duration(total * 1e9)
	o.KeepAlive = time.Duration(keepAlive * 1e9)
	o.MultipartModelTimeout = time.Duration(multipartTimeout * 1e9)
	o.First = o.Idle

	if o.Mode == Front {
		o.First = 30 * time.Second
	}

	return o, nil
}

func (o Options) calloutNetwork() callout.NetworkOptions {
	return callout.NetworkOptions{
		AllowCIDRs: splitCSV(o.CalloutAllowCIDRs), DenyCIDRs: splitCSV(o.CalloutDenyCIDRs),
		AllowHTTPHosts: splitCSV(o.CalloutAllowHTTPHosts), MaxInflightTotal: o.CalloutMaxInflightTotal,
	}
}

func (o Options) validateCallout() error {
	if err := o.calloutNetwork().Validate(); err != nil {
		return err
	}

	if o.CalloutMaxStreams <= 0 || o.VectorQueueSize <= 0 {
		return fmt.Errorf("stream and audit queue limits must be positive")
	}

	if o.CalloutMaxInflightTotal <= 0 || o.CalloutMaxInflightTotal > 4096 {
		return fmt.Errorf("invalid callout concurrency")
	}

	return nil
}
