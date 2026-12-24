package proxy

import (
	"testing"
	"time"
)

func TestParseOptionsDefaults(t *testing.T) {
	o, err := ParseOptions(nil)
	if err != nil {
		t.Fatal(err)
	}
	if o.Connect != 10*time.Second || o.Dial != 10*time.Second || o.KeepAlive != 15*time.Second || o.Total != 0 ||
		o.MaxJSONRequestBytes != 64<<20 || o.MaxJSONResponseBytes != 0 || o.TraceBodyLimit != 2<<20 {
		t.Fatalf("unexpected defaults: %+v", o)
	}
}

func TestParseOptionsOverrides(t *testing.T) {
	o, err := ParseOptions([]string{
		"--total-timeout-seconds=2", "--sse-keepalive-seconds=0",
		"--max-json-request-bytes=0", "--max-json-response-bytes=1024", "--trace-body-limit-bytes=0",
	})
	if err != nil {
		t.Fatal(err)
	}
	if o.Total != 2*time.Second || o.KeepAlive != 0 || o.MaxJSONRequestBytes != 0 || o.MaxJSONResponseBytes != 1024 || o.TraceBodyLimit != 0 {
		t.Fatalf("unexpected options: %+v", o)
	}
}

func TestParseOptionsRejectsInvalidValues(t *testing.T) {
	for _, args := range [][]string{
		{"--total-timeout-seconds=nan"}, {"--max-json-request-bytes=-1"},
		{"--max-json-response-bytes=-1"}, {"--trace-body-limit-bytes=-1"},
	} {
		if _, err := ParseOptions(args); err == nil {
			t.Errorf("accepted invalid options %v", args)
		}
	}
}
