package app

import (
	"context"
	"net"
	"net/http"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/neutree-ai/neutree/cmd/neutree-api/app/config"
	"github.com/neutree-ai/neutree/internal/lifecycle"
)

const (
	testHost            = "127.0.0.1"
	testStartTimeout    = 10 * time.Second
	testShutdownTimeout = 10 * time.Second
)

func newTestAPIApp(t *testing.T, port int) *App {
	t.Helper()

	return NewApp(&config.APIConfig{
		GinEngine:    gin.New(),
		ServerConfig: &config.ServerConfig{Host: testHost, Port: port},
	})
}

func freePort(t *testing.T) int {
	t.Helper()

	listener, err := net.Listen("tcp", net.JoinHostPort(testHost, "0"))
	if err != nil {
		t.Fatalf("allocate probe port: %v", err)
	}

	port := listener.Addr().(*net.TCPAddr).Port
	if err := listener.Close(); err != nil {
		t.Fatalf("close probe listener: %v", err)
	}

	return port
}

func startTestApp(t *testing.T, app *App, addr string) (context.CancelFunc, <-chan error) {
	t.Helper()

	ctx, cancel := context.WithCancel(context.Background())

	done := make(chan error, 1)
	go func() {
		done <- app.Run(ctx)
	}()

	waitForListener(t, addr, testStartTimeout)

	return cancel, done
}

func waitForListener(t *testing.T, addr string, timeout time.Duration) {
	t.Helper()

	deadline := time.Now().Add(timeout)
	for {
		conn, err := net.DialTimeout("tcp", addr, 200*time.Millisecond)
		if err == nil {
			_ = conn.Close()

			return
		}

		if time.Now().After(deadline) {
			t.Fatalf("listener %s not connectable within %v: %v", addr, timeout, err)
		}

		time.Sleep(25 * time.Millisecond)
	}
}

func waitRunReturned(t *testing.T, done <-chan error, timeout time.Duration) {
	t.Helper()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("App.Run() error = %v", err)
		}
	case <-time.After(timeout):
		t.Fatalf("App.Run() did not return within %v", timeout)
	}
}

func waitPortRebindable(t *testing.T, addr string, timeout time.Duration) {
	t.Helper()

	deadline := time.Now().Add(timeout)
	for {
		listener, err := net.Listen("tcp", addr)
		if err == nil {
			_ = listener.Close()

			return
		}

		if time.Now().After(deadline) {
			t.Fatalf("port %s still occupied within %v: %v", addr, timeout, err)
		}

		time.Sleep(25 * time.Millisecond)
	}
}

func TestAppRunReleasesListenerOnContextCancel(t *testing.T) {
	port := freePort(t)
	addr := net.JoinHostPort(testHost, strconv.Itoa(port))
	app := newTestAPIApp(t, port)

	cancel, done := startTestApp(t, app, addr)
	cancel()

	waitRunReturned(t, done, testShutdownTimeout)
	waitPortRebindable(t, addr, 5*time.Second)
}

func TestAppRunRepeatedStartStopReleasesListener(t *testing.T) {
	port := freePort(t)
	addr := net.JoinHostPort(testHost, strconv.Itoa(port))

	for range 2 {
		app := newTestAPIApp(t, port)

		cancel, done := startTestApp(t, app, addr)
		cancel()

		waitRunReturned(t, done, testShutdownTimeout)
		waitPortRebindable(t, addr, 5*time.Second)
	}
}

func TestAppRunServesRequestsBeforeCancel(t *testing.T) {
	port := freePort(t)
	addr := net.JoinHostPort(testHost, strconv.Itoa(port))
	app := newTestAPIApp(t, port)
	app.config.GinEngine.GET("/healthz", func(c *gin.Context) {
		c.String(http.StatusOK, "ok")
	})

	cancel, done := startTestApp(t, app, addr)
	defer cancel()

	resp, err := http.Get("http://" + addr + "/healthz")
	if err != nil {
		t.Fatalf("GET /healthz: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /healthz status = %d, want %d", resp.StatusCode, http.StatusOK)
	}

	cancel()

	waitRunReturned(t, done, testShutdownTimeout)
	waitPortRebindable(t, addr, 5*time.Second)
}

func TestAppRunShutdownTimeoutReleasesListenerWithInFlightRequest(t *testing.T) {
	port := freePort(t)
	addr := net.JoinHostPort(testHost, strconv.Itoa(port))
	app := newTestAPIApp(t, port)

	started := make(chan struct{})
	release := make(chan struct{})
	app.config.GinEngine.GET("/slow", func(c *gin.Context) {
		close(started)
		<-release
		c.String(http.StatusOK, "done")
	})

	cancel, done := startTestApp(t, app, addr)

	go func() {
		resp, err := http.Get("http://" + addr + "/slow")
		if err == nil {
			_ = resp.Body.Close()
		}
	}()

	<-started // the request is now in-flight inside the handler

	cancel()

	select {
	case err := <-done:
		if err == nil {
			t.Fatal("App.Run() error = nil, want shutdown timeout error")
		}
	case <-time.After(testShutdownTimeout + 2*time.Second):
		t.Fatalf("App.Run() did not return within %v", testShutdownTimeout+2*time.Second)
	}

	close(release)
	waitPortRebindable(t, addr, 5*time.Second)
}

func TestAppRunReturnsErrorWhenPortOccupied(t *testing.T) {
	port := freePort(t)
	addr := net.JoinHostPort(testHost, strconv.Itoa(port))
	app := newTestAPIApp(t, port)

	listener, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatalf("occupy port: %v", err)
	}
	defer listener.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan error, 1)
	go func() {
		done <- app.Run(ctx)
	}()

	select {
	case err := <-done:
		if err == nil {
			t.Fatal("App.Run() error = nil, want bind error")
		}
	case <-time.After(testStartTimeout):
		t.Fatalf("App.Run() did not return the bind error within %v", testStartTimeout)
	}
}

func TestAppRunPreCancelledContextReleasesListener(t *testing.T) {
	port := freePort(t)
	addr := net.JoinHostPort(testHost, strconv.Itoa(port))
	app := newTestAPIApp(t, port)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	done := make(chan error, 1)
	go func() {
		done <- app.Run(ctx)
	}()

	waitRunReturned(t, done, testShutdownTimeout)
	waitPortRebindable(t, addr, 5*time.Second)
}

// The stopper is stopped before the server drains, so a request that ends on
// it does not hold up the shutdown, and Run waits for work registered with it.
func TestAppRunStopsAndWaitsForStopperWork(t *testing.T) {
	port := freePort(t)
	addr := net.JoinHostPort(testHost, strconv.Itoa(port))
	app := newTestAPIApp(t, port)
	stopper := lifecycle.NewStopper()
	app.config.Stopper = stopper

	started := make(chan struct{})
	app.config.GinEngine.GET("/upload", func(c *gin.Context) {
		close(started)
		<-stopper.Context().Done()
		c.String(http.StatusServiceUnavailable, "stopping")
	})

	done, ok := stopper.Add()
	if !ok {
		t.Fatal("stopper refused work before stopping")
	}

	var finished atomic.Bool

	go func() {
		<-stopper.Context().Done()
		time.Sleep(200 * time.Millisecond)
		finished.Store(true)
		done()
	}()

	cancel, runDone := startTestApp(t, app, addr)

	go func() {
		if resp, err := http.Get("http://" + addr + "/upload"); err == nil {
			_ = resp.Body.Close()
		}
	}()

	<-started
	cancel()

	waitRunReturned(t, runDone, serverShutdownTimeout)

	if !finished.Load() {
		t.Fatal("App.Run() returned before the stopper's work ended")
	}
}
