package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"sync"
	"syscall"
	"time"

	"github.com/neutree-ai/neutree/internal/icp/event"
	"github.com/neutree-ai/neutree/internal/icp/proxy"
	"github.com/neutree-ai/neutree/internal/icp/source"
	"github.com/neutree-ai/neutree/internal/icp/state"
)

func run(args []string) error {
	opts, err := proxy.ParseOptions(args)
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()

	background, cancel := context.WithCancel(context.Background())
	var workers sync.WaitGroup

	defer func() { cancel(); workers.Wait() }()

	store := &state.Store{}
	rt := state.NewRuntime(opts.Connections)
	app := proxy.NewServer(opts, store, rt)
	initial := make(chan error, 1)
	start := func(src event.Source, emit event.Emit) {
		workers.Add(1)

		go func() {
			defer workers.Done()

			if err := src.Run(background, emit); err != nil && background.Err() == nil {
				select {
				case initial <- fmt.Errorf("%s: %w", src.Name(), err):
				case <-background.Done():
				}
			}
		}()
	}

	start(configSource(opts), func(ctx context.Context, e event.Event) error {
		first := store.Config() == nil
		if err := store.Apply(e); err != nil {
			if first {
				return err
			}

			slog.Error("rejecting configuration", "rev", e.Rev, "kind", e.Kind, "key", e.Key, "error", err)

			return nil
		}

		if first {
			select {
			case initial <- nil:
			case <-ctx.Done():
				return ctx.Err()
			}
		}

		return nil
	})

	if opts.Mode == proxy.Cluster {
		client, err := source.NewInCluster()
		if err != nil {
			return err
		}

		pods := &source.K8sPodSource{Pods: client.Pods(opts.Namespace), Selector: opts.Selector}
		apply := func(_ context.Context, e event.Event) error {
			rt.Apply(e)
			return nil
		}
		app.DiscoveryReady = pods.Ready.Load

		if opts.RouteSelector != "" {
			rt.EnableServiceRoutes()

			services := &source.K8sServiceSource{Services: client.Services(opts.Namespace), Selector: opts.RouteSelector, Pickers: app.Pickers}
			app.DiscoveryReady = func() bool { return pods.Ready.Load() && services.Ready.Load() }

			start(services, apply)
		}

		start(pods, apply)
		workers.Add(1)

		go func() { defer workers.Done(); rt.Run(background) }()
	}

	select {
	case <-ctx.Done():
		return nil
	case err := <-initial:
		if err != nil {
			return err
		}
	}

	listener, err := net.Listen("tcp", net.JoinHostPort(opts.Host, strconv.Itoa(opts.Port)))
	if err != nil {
		return err
	}

	if opts.Mode == proxy.Front {
		app.Sink = proxy.NewVectorSink(opts.Vector, 64)
	}

	return serve(ctx, listener, app)
}

func configSource(opts proxy.Options) event.Source {
	base := source.StaticConfigSource{File: opts.ConfigFile, Config: state.ConfigSnapshot{Kong: opts.Kong}}
	if opts.PGDSN != "" {
		return source.PGDeltaSource{DSN: opts.PGDSN, Base: base}
	}

	return base
}

func serve(ctx context.Context, listener net.Listener, app *proxy.Server) error {
	reqCtx, cancelRequests := context.WithCancel(context.Background())
	defer cancelRequests()
	// Close can return before an interrupted handler publishes its final trace.
	var handlers sync.RWMutex
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handlers.RLock()
		defer handlers.RUnlock()
		app.ServeHTTP(w, r)
	})
	server := http.Server{Handler: handler, ReadHeaderTimeout: 10 * time.Second, BaseContext: func(net.Listener) context.Context { return reqCtx }}
	done := make(chan error, 1)

	go func() { done <- server.Serve(listener) }()
	select {
	case err := <-done:
		if !errors.Is(err, http.ErrServerClosed) {
			return err
		}
	case <-ctx.Done():
	}
	app.Draining.Store(true)
	// Keep readiness observable on the listener before Shutdown closes it.
	time.Sleep(time.Second)

	drain, finish := context.WithTimeout(context.Background(), 30*time.Second)
	defer finish()

	if err := server.Shutdown(drain); err != nil {
		cancelRequests()

		_ = server.Close()
	}

	handlers.Lock()
	defer handlers.Unlock()

	if app.Sink != nil {
		flush, end := context.WithTimeout(context.Background(), 5*time.Second)
		defer end()

		if err := app.Sink.Drain(flush); err != nil {
			return fmt.Errorf("draining Vector: %w", err)
		}
	}

	return nil
}

func main() {
	if err := run(os.Args[1:]); err != nil {
		slog.Error("gateway stopped", "error", err)
		os.Exit(1)
	}
}
