package proxy

import (
	"log/slog"
	"testing"
	"time"
)

func TestParseOptionsDefaults(t *testing.T) {
	o, err := ParseOptions(nil)
	if err != nil {
		t.Fatal(err)
	}
	if o.Connect != 10*time.Second || o.Dial != 10*time.Second || o.KeepAlive != 15*time.Second || o.Total != 0 ||
		o.MultipartPrefixLimit != 64<<20 || o.MultipartSpillThreshold != 256<<10 || o.MultipartSpillSlots != 16 ||
		o.MultipartModelTimeout != 60*time.Second || o.ShutdownDrainTimeout != 120*time.Second ||
		o.MaxJSONRequestBytes != 64<<20 || o.MaxJSONResponseBytes != 0 || o.TraceBodyLimit != 2<<20 ||
		o.VectorQueueSize != 2048 || o.VectorQueueMaxBytes != 64<<20 || o.VectorWorkers != 8 ||
		o.VectorTimeout != 3*time.Second || o.VectorDrainTimeout != 5*time.Second || o.LogLevel != slog.LevelInfo {
		t.Fatalf("unexpected defaults: %+v", o)
	}
}

func TestParseOptionsVersionSkipsPostgRESTValidation(t *testing.T) {
	t.Setenv("NEUTREE_GATEWAY_POSTGREST_URL", "http://postgrest:6432")
	t.Setenv("NEUTREE_GATEWAY_POSTGREST_TOKEN_FILE", "")

	o, err := ParseOptions([]string{"--version"})
	if err != nil {
		t.Fatal(err)
	}

	if !o.ShowVersion {
		t.Fatal("--version was not recorded")
	}
}

func TestParseOptionsOverrides(t *testing.T) {
	o, err := ParseOptions([]string{
		"--total-timeout-seconds=2", "--sse-keepalive-seconds=0", "--port=9000",
		"--shutdown-drain-timeout-seconds=45", "--max-json-request-bytes=0", "--max-json-response-bytes=1024",
		"--multipart-spill-threshold-bytes=1048576", "--trace-body-limit-bytes=0", "--vector-queue-size=512",
		"--vector-queue-max-bytes=2097152", "--vector-workers=4", "--vector-timeout-seconds=1.5", "--vector-drain-timeout-seconds=10", "--log-level=debug",
	})
	if err != nil {
		t.Fatal(err)
	}
	if o.Port != 9000 || o.Total != 2*time.Second || o.KeepAlive != 0 ||
		o.ShutdownDrainTimeout != 45*time.Second || o.MaxJSONRequestBytes != 0 || o.MaxJSONResponseBytes != 1024 ||
		o.MultipartSpillThreshold != 1<<20 || o.TraceBodyLimit != 0 || o.VectorQueueSize != 512 ||
		o.VectorQueueMaxBytes != 2<<20 || o.VectorWorkers != 4 ||
		o.VectorTimeout != 1500*time.Millisecond || o.VectorDrainTimeout != 10*time.Second || o.LogLevel != slog.LevelDebug {
		t.Fatalf("unexpected options: %+v", o)
	}
}

func TestParseOptionsRejectsInvalidValues(t *testing.T) {
	for _, args := range [][]string{
		{"--port=-1"}, {"--multipart-prefix-limit-bytes=0"}, {"--multipart-spill-threshold-bytes=0"},
		{"--total-timeout-seconds=nan"}, {"--shutdown-drain-timeout-seconds=-1"}, {"--max-json-request-bytes=-1"},
		{"--max-json-response-bytes=-1"}, {"--trace-body-limit-bytes=-1"}, {"--vector-queue-size=0"},
		{"--vector-queue-max-bytes=0"}, {"--vector-workers=0"}, {"--vector-timeout-seconds=0"}, {"--vector-drain-timeout-seconds=-1"}, {"--log-level=nope"},
	} {
		if _, err := ParseOptions(args); err == nil {
			t.Errorf("accepted invalid options %v", args)
		}
	}
}
