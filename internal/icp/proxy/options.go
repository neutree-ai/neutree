package proxy

import (
	"flag"
	"fmt"
	"io"
	"log/slog"
	"math"
	"os"
	"time"
)

type OptionBinder interface {
	BindFlags(*flag.FlagSet)
	Validate() error
}

type Options struct {
	ShowVersion                      bool
	LogLevel                         slog.Level
	MaxJSONRequestBytes              int64
	MaxJSONResponseBytes             int64
	MultipartPrefixLimit             int64
	MultipartSpillThreshold          int
	MultipartSpillSlots              int
	MultipartModelTimeout            time.Duration
	PostgRESTURL, PostgRESTTokenFile string
	TraceBodyLimit                   int
	Host, ConfigFile, Kong, Vector   string
	Port                             int
	VectorQueueSize, VectorWorkers   int
	VectorQueueMaxBytes              int64
	Connect, Dial, Total, KeepAlive  time.Duration
	ShutdownDrainTimeout             time.Duration
	VectorTimeout                    time.Duration
	VectorDrainTimeout               time.Duration
}

func ParseOptions(args []string, extras ...OptionBinder) (Options, error) {
	var o Options
	var connect, dial, total, keepAlive, multipartTimeout, shutdownDrain, vectorTimeout, vectorDrain float64
	f := flag.NewFlagSet("neutree-gateway", flag.ContinueOnError)
	f.SetOutput(io.Discard)
	f.BoolVar(&o.ShowVersion, "version", false, "print version information and exit")
	f.TextVar(&o.LogLevel, "log-level", slog.LevelInfo, "lowest level to log: debug, info, warn or error")
	f.StringVar(&o.Host, "host", "0.0.0.0", "listen host")
	f.IntVar(&o.Port, "port", 8000, "listen port")
	f.Float64Var(&connect, "connect-timeout-seconds", 10, "pool and connection acquisition")
	f.Float64Var(&dial, "sock-connect-timeout-seconds", 10, "socket dial")
	f.Float64Var(&total, "total-timeout-seconds", 0, "overall request timeout (0 disables)")
	f.Float64Var(&keepAlive, "sse-keepalive-seconds", 15, "front proxy SSE heartbeat interval (default 15s; 0 disables)")
	f.Float64Var(&shutdownDrain, "shutdown-drain-timeout-seconds", 120, "graceful shutdown drain timeout for in-flight requests")
	f.Int64Var(&o.MaxJSONRequestBytes, "max-json-request-bytes", 64<<20, "maximum buffered JSON request body bytes (0 disables)")
	f.Int64Var(&o.MaxJSONResponseBytes, "max-json-response-bytes", 0, "maximum buffered JSON response body bytes (0 disables)")
	f.Int64Var(&o.MultipartPrefixLimit, "multipart-prefix-limit-bytes", 64<<20, "maximum bytes to scan for the multipart model")
	f.IntVar(&o.MultipartSpillThreshold, "multipart-spill-threshold-bytes", sniffBytes, "in-memory multipart prefix bytes before spilling to disk")
	f.IntVar(&o.MultipartSpillSlots, "multipart-spill-slots", 16, "maximum concurrent multipart prefix files")
	f.Float64Var(&multipartTimeout, "multipart-model-timeout-seconds", 60, "time limit in seconds for finding the multipart model")
	f.IntVar(&o.TraceBodyLimit, "trace-body-limit-bytes", defaultTraceBodyLimit, "maximum bytes captured per request/response trace body (0 disables)")
	f.StringVar(&o.Kong, "kong-url", "http://kong:8000", "Kong URL")
	f.StringVar(&o.Vector, "vector-url", "http://vector:30122", "usage and trace destination")
	f.StringVar(&o.PostgRESTURL, "postgrest-url", os.Getenv("NEUTREE_GATEWAY_POSTGREST_URL"), "PostgREST base URL for live configuration")
	f.StringVar(&o.PostgRESTTokenFile, "postgrest-token-file", os.Getenv("NEUTREE_GATEWAY_POSTGREST_TOKEN_FILE"), "file containing the gateway reader JWT")
	f.IntVar(&o.VectorQueueSize, "vector-queue-size", 2048, "maximum queued audit records")
	f.Int64Var(&o.VectorQueueMaxBytes, "vector-queue-max-bytes", defaultVectorQueueMaxBytes, "maximum queued trace body bytes before stripping bodies")
	f.IntVar(&o.VectorWorkers, "vector-workers", defaultVectorWorkers, "concurrent Vector delivery workers")
	f.Float64Var(&vectorTimeout, "vector-timeout-seconds", 3, "per-request timeout for Vector delivery")
	f.Float64Var(&vectorDrain, "vector-drain-timeout-seconds", 5, "shutdown timeout for flushing queued Vector records")
	f.StringVar(&o.ConfigFile, "config", "", "optional route config JSON")

	for _, extra := range extras {
		if extra != nil {
			extra.BindFlags(f)
		}
	}

	if err := f.Parse(args); err != nil {
		return o, err
	}

	if o.ShowVersion {
		return o, nil
	}

	if (o.PostgRESTURL == "") != (o.PostgRESTTokenFile == "") {
		return o, fmt.Errorf("postgrest-url and postgrest-token-file must be supplied together")
	}

	if f.NArg() > 0 {
		return o, fmt.Errorf("unexpected argument %q", f.Arg(0))
	}

	if o.MaxJSONRequestBytes < 0 || o.MaxJSONResponseBytes < 0 || o.TraceBodyLimit < 0 {
		return o, fmt.Errorf("JSON and trace body limits must be non-negative")
	}

	if o.MultipartPrefixLimit <= 0 || o.MultipartSpillThreshold <= 0 || o.MultipartSpillSlots <= 0 || multipartTimeout <= 0 {
		return o, fmt.Errorf("multipart limits and timeout must be positive")
	}

	if o.VectorQueueSize <= 0 || o.VectorQueueMaxBytes <= 0 || o.VectorWorkers <= 0 || vectorTimeout <= 0 {
		return o, fmt.Errorf("Vector queue limits, workers, and timeout must be positive")
	}

	if o.Port < 0 || o.Port > 65535 {
		return o, fmt.Errorf("port is invalid")
	}

	for _, v := range []float64{connect, dial, total, keepAlive, multipartTimeout, shutdownDrain, vectorTimeout, vectorDrain} {
		if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 || v > 604800 {
			return o, fmt.Errorf("invalid timeout %v", v)
		}
	}

	o.Connect = time.Duration(connect * 1e9)
	o.Dial = time.Duration(dial * 1e9)
	o.Total = time.Duration(total * 1e9)
	o.KeepAlive = time.Duration(keepAlive * 1e9)
	o.MultipartModelTimeout = time.Duration(multipartTimeout * 1e9)
	o.ShutdownDrainTimeout = time.Duration(shutdownDrain * 1e9)
	o.VectorTimeout = time.Duration(vectorTimeout * 1e9)
	o.VectorDrainTimeout = time.Duration(vectorDrain * 1e9)

	for _, extra := range extras {
		if extra != nil {
			if err := extra.Validate(); err != nil {
				return o, err
			}
		}
	}

	return o, nil
}
