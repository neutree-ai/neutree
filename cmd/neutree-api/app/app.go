package app

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"k8s.io/klog/v2"

	"github.com/neutree-ai/neutree/cmd/neutree-api/app/config"
	"github.com/neutree-ai/neutree/internal/routes/gatewaypolicies"
)

const (
	// serverShutdownTimeout bounds how long Run waits for in-flight requests,
	// and for work registered with the config's Stopper, to end after context
	// cancellation before returning; the OS reclaims the listener once the
	// server is shut down.
	serverShutdownTimeout = 5 * time.Second

	// readHeaderTimeout bounds how long the server waits for a request header
	// before dropping the connection, guarding against slowloris-style
	// clients. Kept independent of the shutdown budget so that raising one
	// never silently weakens the other.
	readHeaderTimeout = 5 * time.Second
)

var (
	gatewayPolicyReconcileBackoffMin = 2 * time.Second
	gatewayPolicyReconcileBackoffMax = 30 * time.Second
)

// App represents the main API application
type App struct {
	config *config.APIConfig
}

// NewApp creates a new API application instance
func NewApp(c *config.APIConfig) *App {
	return &App{
		config: c,
	}
}

// Run starts the API application
func (a *App) Run(ctx context.Context) error {
	klog.Infof("Starting Neutree API Application")

	// Start API server
	serverAddr := fmt.Sprintf("%s:%d", a.config.ServerConfig.Host, a.config.ServerConfig.Port)
	klog.Infof("Starting API server on %s", serverAddr)

	server := &http.Server{
		Addr:              serverAddr,
		Handler:           a.config.GinEngine,
		ReadHeaderTimeout: readHeaderTimeout,
	}

	errCh := make(chan error, 1)
	go func() {
		if err := server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
			return
		}

		errCh <- nil
	}()

	if a.config.Storage != nil {
		go a.reconcileGatewayPolicies(ctx)
	}

	select {
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), serverShutdownTimeout)
		defer cancel()

		// Stopped first, so long requests such as uploads end and let go of what
		// they hold while the server drains, instead of being cut off at exit.
		stopper := a.config.Stopper
		if stopper != nil {
			stopper.Stop()
		}

		if err := server.Shutdown(shutdownCtx); err != nil {
			return fmt.Errorf("shutdown API server: %w", err)
		}

		if stopper != nil {
			if err := stopper.Wait(shutdownCtx); err != nil {
				return fmt.Errorf("wait for background work: %w", err)
			}
		}

		return <-errCh
	case err := <-errCh:
		return err
	}
}

//nolint:wsl
func (a *App) reconcileGatewayPolicies(ctx context.Context) {
	backoff := gatewayPolicyReconcileBackoffMin
	for {
		if err := gatewaypolicies.Reconcile(a.config.Storage, a.config.CalloutBuiltinBaseURL); err == nil {
			klog.Infof("Gateway policies reconciled")
			return
		} else {
			klog.Warningf("Reconcile gateway policies failed, retrying in %v: %v", backoff, err)
		}

		timer := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}

		backoff = min(backoff*2, gatewayPolicyReconcileBackoffMax)
	}
}
