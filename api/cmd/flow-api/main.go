package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/hurdad/flow-pipe/api/internal/config"
	"github.com/hurdad/flow-pipe/api/internal/observability"
	"github.com/hurdad/flow-pipe/api/internal/server"
	"github.com/hurdad/flow-pipe/api/internal/store"
)

func main() {
	// --------------------------------------------------
	// Load configuration
	// --------------------------------------------------
	cfg := config.Load()

	// --------------------------------------------------
	// Context + signal handling
	// --------------------------------------------------
	ctx, cancel := signal.NotifyContext(
		context.Background(),
		os.Interrupt,
		syscall.SIGTERM,
	)

	err := run(ctx, cfg)
	cancel()
	if err != nil {
		os.Exit(1)
	}
}

// run wires telemetry, the etcd store and the API server, and serves until ctx
// is cancelled. Failures are logged here; the returned error only decides the
// exit code.
func run(ctx context.Context, cfg config.Config) error {
	// --------------------------------------------------
	// Initialize OpenTelemetry (traces/metrics/logs)
	// --------------------------------------------------
	shutdownTelemetry, logger, err := observability.Setup(context.Background(), cfg)
	if err != nil {
		return fmt.Errorf("telemetry setup: %w", err)
	}
	defer func() {
		if err := shutdownTelemetry(context.Background()); err != nil {
			logger.Error(context.Background(), "failed to shutdown telemetry", slog.Any("error", err))
		}
	}()

	// --------------------------------------------------
	// Create etcd store
	// --------------------------------------------------
	st, err := store.NewEtcd(cfg.EtcdEndpoints)
	if err != nil {
		logger.Error(ctx, "failed to connect to etcd", slog.Any("error", err))
		return err
	}
	defer st.Close()
	st.SetMaxFlowVersions(cfg.MaxFlowVersions)

	// --------------------------------------------------
	// Create API server (gRPC + HTTP)
	// --------------------------------------------------
	srv, err := server.New(cfg, st)
	if err != nil {
		logger.Error(ctx, "failed to create server", slog.Any("error", err))
		return err
	}

	logger.Info(ctx, "flow-api starting")

	// --------------------------------------------------
	// Run server (blocks until shutdown)
	// --------------------------------------------------
	if err := srv.Run(ctx); err != nil {
		logger.Error(ctx, "flow-api exited with error", slog.Any("error", err))
		return err
	}

	logger.Info(ctx, "flow-api stopped")
	return nil
}
