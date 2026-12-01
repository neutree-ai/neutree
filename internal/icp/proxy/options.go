package proxy

import (
	"flag"
	"fmt"
	"io"
	"math"
	"time"
)

const (
	Front         = "front-proxy"
	Cluster       = "cluster-router"
	backendDirect = "direct"
)

type Options struct {
	MultipartPrefixLimit                                                  int64
	MultipartSpillSlots                                                   int
	MultipartModelTimeout                                                 time.Duration
	PGDSN, BackendMode                                                    string
	Mode, Host, Namespace, Selector, SessionKey, ConfigFile, Kong, Vector string
	Port, Connections, VectorQueueSize                                    int
	Connect, Dial, First, Idle, Total, KeepAlive                          time.Duration
}

func (o Options) Direct() bool {
	return o.Mode == Front && o.BackendMode == backendDirect
}

type OptionBinder interface {
	BindFlags(*flag.FlagSet)
	Validate() error
}

func ParseOptions(args []string, extras ...OptionBinder) (Options, error) {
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
	f.StringVar(&o.BackendMode, "backend-mode", "kong", "front proxy backend: kong or direct")
	f.StringVar(&o.Kong, "kong-url", "http://kong:8000", "Kong URL")
	f.StringVar(&o.Vector, "vector-url", "http://vector:30122", "usage and trace destination")
	f.StringVar(&o.PGDSN, "pg-dsn", "", "optional PostgreSQL DSN for live configuration")
	f.StringVar(&o.ConfigFile, "config", "", "optional route config JSON")

	f.IntVar(&o.VectorQueueSize, "vector-queue-size", 1024, "maximum queued audit records")

	for _, extra := range extras {
		if extra != nil {
			extra.BindFlags(f)
		}
	}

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

	if err := o.validateCore(sd, multipartTimeout); err != nil {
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

	for _, extra := range extras {
		if extra != nil {
			if err := extra.Validate(); err != nil {
				return o, err
			}
		}
	}

	return o, nil
}

func (o Options) validateCore(sd string, multipartTimeout float64) error {
	if o.BackendMode != "kong" && !o.Direct() {
		return fmt.Errorf("invalid backend mode %q for %s", o.BackendMode, o.Mode)
	}

	switch o.Mode {
	case Front, Cluster:
	default:
		return fmt.Errorf("unknown mode %q", o.Mode)
	}

	if sd != "" && sd != "k8s" {
		return fmt.Errorf("unknown discovery %q", sd)
	}

	if o.MultipartPrefixLimit <= 0 || o.MultipartSpillSlots <= 0 || multipartTimeout <= 0 {
		return fmt.Errorf("multipart limits and timeout must be positive")
	}

	if o.Port < 0 || o.Port > 65535 || o.Connections < 0 || o.Connections > 65535 {
		return fmt.Errorf("port and connection limit must be in [0, 65535]")
	}

	if o.VectorQueueSize <= 0 {
		return fmt.Errorf("audit queue limit must be positive")
	}

	return nil
}
