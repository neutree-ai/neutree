package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/neutree-ai/neutree/internal/calloutbuiltin"
	"github.com/neutree-ai/neutree/internal/version"
)

func main() {
	address := flag.String("address", ":8090", "HTTP listen address")
	showVersion := flag.Bool("version", false, "print version information and exit")
	flag.Parse()

	if *showVersion {
		fmt.Println(version.Get().String())
		return
	}

	if err := run(*address); err != nil {
		slog.Error("neutree-callout stopped", "error", err)
		os.Exit(1)
	}
}

func run(address string) error {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	listener, err := net.Listen("tcp", address)
	if err != nil {
		return err
	}

	return serve(ctx, listener, &http.Server{Handler: calloutbuiltin.Handler(), ReadHeaderTimeout: 10 * time.Second})
}

func serve(ctx context.Context, listener net.Listener, server *http.Server) error {
	errCh := make(chan error, 1)

	go func() {
		err := server.Serve(listener)
		if errors.Is(err, http.ErrServerClosed) {
			err = nil
		}

		errCh <- err
	}()

	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()

	err := server.Shutdown(shutdownCtx)
	if err != nil {
		_ = server.Close()
	}

	return errors.Join(err, <-errCh)
}
