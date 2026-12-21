package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/spf13/pflag"
	"k8s.io/klog/v2"

	"github.com/neutree-ai/neutree/cmd/neutree-api/app"
	"github.com/neutree-ai/neutree/cmd/neutree-api/app/options"
	"github.com/neutree-ai/neutree/internal/version"
)

func main() {
	// Check for version flag first
	if len(os.Args) > 1 && (os.Args[1] == "version" || os.Args[1] == "--version") {
		info := version.Get()
		fmt.Println(info.String())
		os.Exit(0)
	}

	klog.InitFlags(nil)
	defer klog.Flush()

	// Initialize options
	opts := options.NewOptions()

	// Add flags from options
	opts.AddFlags(pflag.CommandLine)

	pflag.CommandLine.AddGoFlagSet(flag.CommandLine)
	pflag.Parse()

	// Validate options
	if err := opts.Validate(); err != nil {
		klog.Fatalf("Options validation failed: %s", err.Error())
	}

	// Convert options to configuration
	config, err := opts.Config()
	if err != nil {
		klog.Fatalf("Failed to create configuration: %s", err.Error())
	}

	// Create and build application
	builder := app.NewBuilder().WithConfig(config)

	application, err := builder.Build()
	if err != nil {
		klog.Fatalf("Failed to build application: %s", err.Error())
	}

	// Run application. SIGTERM, as sent by Kubernetes and Docker, shuts the
	// server down gracefully; without this the process would exit at once.
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	if err := application.Run(ctx); err != nil {
		klog.Fatalf("Failed to run application: %s", err.Error())
	}
}
