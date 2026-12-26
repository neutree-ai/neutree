package main

import (
	"context"
	"flag"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/neutree-ai/neutree/internal/calloutbuiltin"
)

func main() {
	address := flag.String("address", ":8090", "HTTP listen address")
	flag.Parse()

	if err := run(*address); err != nil {
		slog.Error("neutree-callout stopped", "error", err)
		os.Exit(1)
	}
}

func run(address string) error {
	server := &http.Server{Addr: address, Handler: calloutbuiltin.Handler(), ReadHeaderTimeout: 10 * time.Second}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)

	defer stop()

	go func() {
		<-ctx.Done()

		_ = server.Shutdown(context.Background())
	}()

	if err := server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		return err
	}

	return nil
}
