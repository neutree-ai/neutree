package source

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/neutree-ai/neutree/internal/icp/event"
	"github.com/neutree-ai/neutree/internal/icp/state"
)

func TestStaticConfigSourceRun(t *testing.T) {
	config := state.ConfigSnapshot{Kong: "http://kong:8000", Routes: map[string]state.Route{
		"/workspace/ws/endpoint/ep": {SupportedProtocols: []string{"openai.chat"}},
	}}

	cases := []struct {
		name string
		src  StaticConfigSource
	}{
		{name: "inline", src: StaticConfigSource{Config: config}},
		{name: "file", src: StaticConfigSource{}},
	}

	file := filepath.Join(t.TempDir(), "config.json")
	b, err := json.Marshal(config)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, b, 0o600); err != nil {
		t.Fatal(err)
	}
	cases[1].src.File = file

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var got event.Event
			if err := tc.src.Run(context.Background(), func(_ context.Context, e event.Event) error {
				got = e
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if got.Kind != state.ConfigReplace {
				t.Fatalf("event kind = %q", got.Kind)
			}
			if gotConfig, ok := got.Value.(state.ConfigSnapshot); !ok || gotConfig.Kong != config.Kong || len(gotConfig.Routes) != 1 {
				t.Fatalf("event config = %#v", got.Value)
			}
		})
	}
}

func TestStaticConfigSourceRunReturnsLoadError(t *testing.T) {
	src := StaticConfigSource{File: filepath.Join(t.TempDir(), "missing.json")}
	if err := src.Run(context.Background(), func(context.Context, event.Event) error { return nil }); err == nil {
		t.Fatal("missing config file unexpectedly succeeded")
	}
}
