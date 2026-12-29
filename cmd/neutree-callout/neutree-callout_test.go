package main

import (
	"context"
	"io"
	"net"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestServeDrainsActiveRequest(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	draining := make(chan struct{})
	release := make(chan struct{})
	var finished atomic.Bool
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.(http.Flusher).Flush()
		select {
		case <-release:
			io.WriteString(w, "complete")
			finished.Store(true)
		case <-r.Context().Done():
		}
	})}
	server.RegisterOnShutdown(func() { close(draining) })
	defer server.Close()
	done := make(chan error, 1)
	go func() {
		err := serve(ctx, listener, server)
		if !finished.Load() {
			t.Error("serve returned before the handler finished writing")
		}
		done <- err
	}()

	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Get("http://" + listener.Addr().String())
	require.NoError(t, err)
	defer resp.Body.Close()
	cancel()
	select {
	case <-draining:
	case err := <-done:
		t.Fatalf("serve returned with an active request: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("shutdown did not start")
	}
	close(release)
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Equal(t, "complete", string(body))
	require.NoError(t, <-done)
}
