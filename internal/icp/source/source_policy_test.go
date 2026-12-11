package source

import (
	"context"
	"github.com/neutree-ai/neutree/internal/icp/state"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/neutree-ai/neutree/internal/icp/event"
)

func TestStaticConfigSourceReloadsPolicyFile(t *testing.T) {
	file := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(file, []byte(`{"kong":"http://kong","policies":{"global":{"request":[{"id":"p","url":"https://policy.example"}]}}}`), 0600); err != nil {
		t.Fatal(err)
	}
	reload := make(chan os.Signal, 1)
	source := StaticConfigSource{File: file, Reload: reload}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	got := make(chan event.Event, 2)
	done := make(chan error, 1)
	go func() { done <- source.Run(ctx, func(_ context.Context, e event.Event) error { got <- e; return nil }) }()
	select {
	case <-got:
	case <-time.After(time.Second):
		t.Fatal("initial config not emitted")
	}
	if err := os.WriteFile(file, []byte(`{"kong":"http://kong","policies":{"global":{"request":[{"id":"q","url":"https://policy.example"}]}}}`), 0600); err != nil {
		t.Fatal(err)
	}
	reload <- syscall.SIGHUP
	select {
	case e := <-got:
		var store state.Store
		if err := store.Apply(e); err != nil || store.Config().Policies["global"].Request[0].ID != "q" {
			t.Fatal("reloaded policy not published", err)
		}
	case <-time.After(time.Second):
		t.Fatal("reload config not emitted")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("source did not stop")
	}
}
