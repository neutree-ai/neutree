package source

import (
	"context"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/neutree-ai/neutree/internal/icp/event"
	"github.com/neutree-ai/neutree/internal/icp/state"
)

func TestStaticConfigSourceReloadsPolicyFile(t *testing.T) {
	file := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(file, []byte(`{"kong":"http://kong","policies":{"global":{"request":[{"id":"p","url":"https://policy.example"}]}}}`), 0600); err != nil {
		t.Fatal(err)
	}
	reload := make(chan os.Signal, 1)
	var store state.Store
	results := make(chan string, 3)
	source := StaticConfigSource{File: file, Reload: reload, OnReject: func() { results <- "rejected" }}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- source.Run(ctx, func(_ context.Context, e event.Event) error {
			if err := store.Apply(e); err != nil {
				return err
			}
			results <- "published"
			return nil
		})
	}()
	expect := func(result, policy string) {
		t.Helper()
		select {
		case got := <-results:
			if got != result || store.Config() == nil || store.Config().Policies["global"].Request[0].ID != policy {
				t.Fatalf("got %s with snapshot %+v, want %s with policy %s", got, store.Config(), result, policy)
			}
		case err := <-done:
			t.Fatalf("source exited early: %v", err)
		case <-time.After(time.Second):
			t.Fatalf("timed out waiting for %s", result)
		}
	}
	expect("published", "p")
	old := store.Config()
	if err := os.WriteFile(file, []byte(`{"policies":`), 0600); err != nil {
		t.Fatal(err)
	}
	reload <- syscall.SIGHUP
	expect("rejected", "p")
	if store.Config() != old {
		t.Fatal("invalid reload replaced the active snapshot")
	}
	if err := os.WriteFile(file, []byte(`{"kong":"http://kong","policies":{"global":{"request":[{"id":"q","url":"https://policy.example"}]}}}`), 0600); err != nil {
		t.Fatal(err)
	}
	reload <- syscall.SIGHUP
	expect("published", "q")
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("source did not stop")
	}
}
