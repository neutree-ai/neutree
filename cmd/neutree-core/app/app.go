package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/klog/v2"

	"github.com/neutree-ai/neutree/cmd/neutree-core/app/config"
	"github.com/neutree-ai/neutree/controllers"
	"github.com/neutree-ai/neutree/internal/alert"
	"github.com/neutree-ai/neutree/internal/cron"
	"github.com/neutree-ai/neutree/internal/leader"
	"github.com/neutree-ai/neutree/internal/lease"
)

const (
	// serverShutdownTimeout bounds how long Run waits for in-flight requests
	// to drain after context cancellation before returning; the OS reclaims
	// the listener once the server is shut down.
	serverShutdownTimeout = 5 * time.Second

	// readHeaderTimeout bounds how long the server waits for a request header
	// before dropping the connection, guarding against slowloris-style
	// clients. Kept independent of the shutdown budget so that raising one
	// never silently weakens the other.
	readHeaderTimeout = 5 * time.Second

	// leaderStopTimeout bounds how long Run waits, from the start of the
	// shutdown, for the elector to give up the lease and for the leader work
	// to stop, alertStopTimeout included. It stays inside Docker Compose's
	// default 10s stop grace period.
	leaderStopTimeout = 9 * time.Second

	// alertStopTimeout bounds the wait for the alert outbox to record the
	// deliveries the shutdown cut short.
	alertStopTimeout = 8 * time.Second
)

// App represents the main application
type App struct {
	config      *config.CoreConfig
	controllers map[string]controllers.Controller
}

// NewApp creates a new application instance
func NewApp(c *config.CoreConfig, controllers map[string]controllers.Controller) *App {
	return &App{
		config:      c,
		controllers: controllers,
	}
}

// Run serves the core HTTP API on every replica and runs the background work
// (gateway init, controllers, crons, collect config sync) only on the leader.
func (a *App) Run(ctx context.Context) error {
	klog.Infof("Starting Neutree Core Application")

	if gw, ok := a.config.Gateway.(io.Closer); ok {
		defer func() {
			if err := gw.Close(); err != nil {
				klog.Errorf("closing gateway: %v", err)
			}
		}()
	}

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	coreServerListenAddr := fmt.Sprintf("%s:%d",
		a.config.ServerConfig.Host,
		a.config.ServerConfig.Port)
	klog.Infof("Starting core server on %s", coreServerListenAddr)

	server := &http.Server{
		Addr:              coreServerListenAddr,
		Handler:           a.config.GinEngine,
		ReadHeaderTimeout: readHeaderTimeout,
	}

	serverErr := make(chan error, 1)
	go func() {
		if err := server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			serverErr <- err
			return
		}

		serverErr <- nil
	}()

	leaderErr := make(chan error, 1)
	electorDone := make(chan struct{})

	go func() {
		defer close(electorDone)

		err := a.elector().Run(ctx, func(leaderCtx context.Context) {
			a.runLeaderWork(leaderCtx)
		})
		if err != nil {
			trySend(leaderErr, fmt.Errorf("leader election: %w", err))
		}
	}()

	var (
		runErr        error
		serverStopped bool
	)

	select {
	case <-ctx.Done():
	case runErr = <-serverErr:
		serverStopped = true
	case runErr = <-leaderErr:
	}

	// Cancelling lets the elector release the lease while the server drains.
	cancel()

	leaderStopped := time.After(leaderStopTimeout)

	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), serverShutdownTimeout)
	defer shutdownCancel()

	if err := server.Shutdown(shutdownCtx); err != nil && runErr == nil {
		runErr = fmt.Errorf("shutdown core server: %w", err)
	} else if !serverStopped {
		if err := <-serverErr; err != nil && runErr == nil {
			runErr = err
		}
	}

	select {
	case <-electorDone:
	case <-leaderStopped:
		klog.Warningf("Leader election and leader work did not stop within %v", leaderStopTimeout)
	}

	return runErr
}

func (a *App) elector() leader.Elector {
	if a.config.LeaderElector == nil {
		return leader.AlwaysLeader{}
	}

	return a.config.LeaderElector
}

var (
	gatewayInitBackoffMin = 2 * time.Second
	gatewayInitBackoffMax = 30 * time.Second

	leaseCleanupInterval = 10 * time.Minute
	// Expired Leases are kept this long, so a key that is taken again soon
	// reuses its object.
	leaseCleanupAge = time.Hour
)

// runLeaderWork runs everything that must run on exactly one replica until
// ctx ends, then waits a bounded time for the alert outbox to stop.
func (a *App) runLeaderWork(ctx context.Context) {
	klog.Infof("Starting leader-only background work")

	// Endpoint probes authenticate as the gateway's probe consumer, so they wait for it.
	gatewayReady := make(chan struct{})

	if a.config.Gateway != nil {
		// A new leader often takes over while the gateway is also recovering;
		// exiting here would hand the lease around without anyone making progress.
		go func() {
			if a.initGatewayWithRetry(ctx) {
				close(gatewayReady)
			}
		}()
	} else {
		close(gatewayReady)
	}

	go a.config.ObsCollectConfigManager.Start(ctx)

	go cron.StartCrons(ctx, a.config.Storage) //nolint:errcheck

	var alertRules []alert.Rule
	if a.config.NewAlertRules != nil {
		alertRules = a.config.NewAlertRules(gatewayReady)
	}

	alertStopped := alert.Start(ctx, a.config.Storage, a.config.AlertOptions, alertRules...)

	if a.config.LeaseCleaner != nil {
		go wait.UntilWithContext(ctx, func(ctx context.Context) {
			cleanupLeases(ctx, a.config.LeaseCleaner)
		}, leaseCleanupInterval)
	}

	for name, ctrl := range a.controllers {
		go func(name string, ctrl controllers.Controller) {
			klog.Infof("Starting controller: %s", name)
			ctrl.Start(ctx)
		}(name, ctrl)
	}

	<-ctx.Done()

	select {
	case <-alertStopped:
	case <-time.After(alertStopTimeout):
		klog.Warningf("Alert outbox did not stop within %v", alertStopTimeout)
	}
}

func trySend(ch chan<- error, err error) {
	select {
	case ch <- err:
	default:
	}
}

// initGatewayWithRetry keeps calling Gateway.Init until it succeeds or the
// leader context ends, and reports whether it succeeded. Init is idempotent (get-or-create).
func (a *App) initGatewayWithRetry(ctx context.Context) bool {
	backoff := gatewayInitBackoffMin

	for {
		err := a.config.Gateway.Init()
		if err == nil {
			klog.Infof("Gateway initialized")
			return true
		}

		klog.Warningf("Init gateway failed, retrying in %v: %v", backoff, err)

		select {
		case <-ctx.Done():
			return false
		case <-time.After(backoff):
		}

		backoff = min(backoff*2, gatewayInitBackoffMax)
	}
}

// cleanupLeases deletes Leases expired for longer than leaseCleanupAge. Expiry
// is judged from what c has observed, so a new leader deletes nothing on its
// first call.
func cleanupLeases(ctx context.Context, c *lease.Kubernetes) {
	deleted, err := c.CleanupExpired(ctx, leaseCleanupAge)
	if err != nil && ctx.Err() == nil {
		klog.Warningf("Failed to clean up expired leases after deleting %d: %v", deleted, err)
	} else if deleted > 0 {
		klog.Infof("Deleted %d expired leases", deleted)
	}
}
