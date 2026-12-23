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
	if o.Connect != 10*time.Second || o.First != 30*time.Second || o.Dial != 10*time.Second || o.Idle != 120*time.Second || o.KeepAlive != 15*time.Second || o.Total != 0 {
		t.Fatalf("unexpected defaults: %+v", o)
	}
}

func TestParseOptionsOverrides(t *testing.T) {
	o, err := ParseOptions([]string{"--total-timeout-seconds=2", "--sse-keepalive-seconds=0", "--port=9000"})
	if err != nil {
		t.Fatal(err)
	}
	if o.Port != 9000 || o.Total != 2*time.Second || o.KeepAlive != 0 {
		t.Fatalf("unexpected options: %+v", o)
	}
}

func TestParseOptionsRejectsInvalidValues(t *testing.T) {
	for _, args := range [][]string{{"--port=-1"}, {"--vector-queue-size=0"}, {"--multipart-prefix-limit-bytes=0"}, {"--total-timeout-seconds=nan"}} {
		if _, err := ParseOptions(args); err == nil {
			t.Errorf("accepted invalid options %v", args)
		}
	}
}
