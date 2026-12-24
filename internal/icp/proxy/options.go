package proxy

import (
	"flag"
	"fmt"
	"io"
	"math"
	"time"
)

type Options struct {
	MaxJSONRequestBytes  int64
	MaxJSONResponseBytes int64
	TraceBodyLimit       int
	Connect, Dial        time.Duration
	Total, KeepAlive     time.Duration
}

func ParseOptions(args []string) (Options, error) {
	var o Options
	var connect, dial, total, keepAlive float64
	f := flag.NewFlagSet("neutree-gateway", flag.ContinueOnError)
	f.SetOutput(io.Discard)
	f.Float64Var(&connect, "connect-timeout-seconds", 10, "pool and connection acquisition")
	f.Float64Var(&dial, "sock-connect-timeout-seconds", 10, "socket dial")
	f.Float64Var(&total, "total-timeout-seconds", 0, "overall request timeout (0 disables)")
	f.Float64Var(&keepAlive, "sse-keepalive-seconds", 15, "front proxy SSE heartbeat interval (default 15s; 0 disables)")
	f.Int64Var(&o.MaxJSONRequestBytes, "max-json-request-bytes", 64<<20, "maximum buffered JSON request body bytes (0 disables)")
	f.Int64Var(&o.MaxJSONResponseBytes, "max-json-response-bytes", 0, "maximum buffered JSON response body bytes (0 disables)")
	f.IntVar(&o.TraceBodyLimit, "trace-body-limit-bytes", defaultTraceBodyLimit, "maximum bytes captured per request/response trace body (0 disables)")

	if err := f.Parse(args); err != nil {
		return o, err
	}

	if f.NArg() > 0 {
		return o, fmt.Errorf("unexpected argument %q", f.Arg(0))
	}

	if o.MaxJSONRequestBytes < 0 || o.MaxJSONResponseBytes < 0 || o.TraceBodyLimit < 0 {
		return o, fmt.Errorf("JSON and trace body limits must be non-negative")
	}

	for _, v := range []float64{connect, dial, total, keepAlive} {
		if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 || v > 604800 {
			return o, fmt.Errorf("invalid timeout %v", v)
		}
	}

	o.Connect = time.Duration(connect * 1e9)
	o.Dial = time.Duration(dial * 1e9)
	o.Total = time.Duration(total * 1e9)
	o.KeepAlive = time.Duration(keepAlive * 1e9)

	return o, nil
}
