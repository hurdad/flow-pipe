package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/hurdad/flow-pipe/controller/internal/config"
	"github.com/hurdad/flow-pipe/controller/internal/controller"
	"github.com/hurdad/flow-pipe/controller/internal/kube"
	"github.com/hurdad/flow-pipe/controller/internal/observability"
	"github.com/hurdad/flow-pipe/controller/internal/store"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/leaderelection"
	"k8s.io/client-go/tools/leaderelection/resourcelock"
)

func main() {
	// --------------------------------------------------
	// Load configuration
	// --------------------------------------------------
	cfg := config.Load()

	// --------------------------------------------------
	// Signal-aware context
	// --------------------------------------------------
	ctx, cancel := signal.NotifyContext(
		context.Background(),
		os.Interrupt,
		syscall.SIGTERM,
	)
	err := run(ctx, cfg, defaultDeps())
	cancel()
	if err != nil {
		fmt.Fprintln(os.Stderr, "flow-controller:", err)
		os.Exit(1)
	}
}

// deps are the external systems run connects to, injectable for tests.
type deps struct {
	newStore func(endpoints []string) (store.Store, error)
	newKube  func() (kubernetes.Interface, error)
}

func defaultDeps() deps {
	return deps{
		newStore: func(endpoints []string) (store.Store, error) {
			st, err := store.NewEtcd(endpoints)
			if err != nil {
				return nil, err
			}
			return st, nil
		},
		newKube: func() (kubernetes.Interface, error) {
			c, err := kube.New()
			if err != nil {
				return nil, err
			}
			return c.Clientset, nil
		},
	}
}

// controllerIdentity names this controller instance for leader election.
func controllerIdentity() string {
	if nodeName := os.Getenv("POD_NAME"); nodeName != "" {
		return nodeName
	}
	hostname, err := os.Hostname()
	if err != nil || hostname == "" {
		hostname = "flow-controller-local"
	}
	return fmt.Sprintf("%s-%d", hostname, os.Getpid())
}

// run wires up telemetry, the store, the Kubernetes client and the
// controller, then blocks until ctx is cancelled or the controller fails.
func run(ctx context.Context, cfg config.Config, d deps) error {
	// --------------------------------------------------
	// Initialize OpenTelemetry (traces/metrics/logs)
	// --------------------------------------------------
	shutdownTelemetry, logger, err := observability.Setup(context.Background(), cfg)
	if err != nil {
		return fmt.Errorf("observability setup: %w", err)
	}
	defer func() {
		if err := shutdownTelemetry(context.Background()); err != nil {
			logger.Error(context.Background(), "failed to shutdown telemetry", slog.Any("error", err))
		}
	}()

	// --------------------------------------------------
	// Controller identity (used for HA / ownership)
	// --------------------------------------------------
	nodeName := controllerIdentity()

	// --------------------------------------------------
	// Create etcd-backed store (desired state)
	// --------------------------------------------------
	st, err := d.newStore(cfg.EtcdEndpoints)
	if err != nil {
		logger.Error(context.Background(), "failed to connect to etcd", slog.Any("error", err))
		return fmt.Errorf("connect to etcd: %w", err)
	}
	defer st.Close()

	// --------------------------------------------------
	// Create work queue
	// --------------------------------------------------
	queue := controller.NewMemoryQueue()

	// --------------------------------------------------
	// Create Kubernetes client
	// --------------------------------------------------
	kubeClient, err := d.newKube()
	if err != nil {
		logger.Error(context.Background(), "failed to create kubernetes client", slog.Any("error", err))
		return fmt.Errorf("create kubernetes client: %w", err)
	}

	// --------------------------------------------------
	// Create controller
	// --------------------------------------------------
	ctrl := controller.New(
		st,
		queue,
		nodeName,
		logger,
		kubeClient,
		cfg.RuntimeNamespace,
		cfg.ObservabilityEnabled,
		cfg.OTLPEndpoint,
		cfg.WorkerCount,
		controller.WithRuntimePolicy(runtimePolicy(cfg)),
		controller.WithResyncInterval(cfg.ResyncInterval),
		controller.WithReconcileTimeout(cfg.ReconcileTimeout),
	)
	if len(cfg.RuntimeAllowedImagePrefixes) == 0 {
		logger.Warn(ctx, "no runtime image allow-list configured; flows may run any image",
			slog.String("flag", "-runtime-allowed-image-prefixes"))
	}

	logger.Info(ctx, "flow-controller starting")

	// --------------------------------------------------
	// Run controller (blocks until shutdown)
	// --------------------------------------------------
	if cfg.LeaderElectionEnabled {
		err = runWithLeaderElection(ctx, cfg, nodeName, kubeClient, logger, ctrl)
	} else {
		err = ctrl.Run(ctx)
	}
	if err != nil {
		logger.Error(ctx, "flow-controller exited with error", slog.Any("error", err))
		return err
	}

	logger.Info(ctx, "flow-controller stopped")
	return nil
}

// runtimePolicy maps the runtime allow-list settings onto the controller's
// RuntimePolicy.
func runtimePolicy(cfg config.Config) controller.RuntimePolicy {
	return controller.RuntimePolicy{
		AllowedServiceAccounts:  cfg.RuntimeAllowedServiceAccounts,
		DefaultServiceAccount:   cfg.RuntimeDefaultServiceAccount,
		AllowedImagePrefixes:    cfg.RuntimeAllowedImagePrefixes,
		AllowedImagePullSecrets: cfg.RuntimeAllowedImagePullSecrets,
		AllowedRuntimeClasses:   cfg.RuntimeAllowedRuntimeClasses,
	}
}

// runWithLeaderElection runs ctrl only while this instance holds the lease.
// Every leadership term calls ctrl.Run again; the controller starts each Run
// with a fresh work queue, so it keeps reconciling after a lost lease is
// regained.
func runWithLeaderElection(
	ctx context.Context,
	cfg config.Config,
	nodeName string,
	kubeClient kubernetes.Interface,
	logger observability.Logger,
	ctrl *controller.Controller,
) error {
	lock := &resourcelock.LeaseLock{
		LeaseMeta: metav1.ObjectMeta{
			Name:      cfg.LeaderElectionName,
			Namespace: cfg.LeaderElectionNamespace,
		},
		Client: kubeClient.CoordinationV1(),
		LockConfig: resourcelock.ResourceLockConfig{
			Identity: nodeName,
		},
	}

	errCh := make(chan error, 1)
	stoppedCh := make(chan struct{}, 1)

	leaderConfig := leaderelection.LeaderElectionConfig{
		Lock:            lock,
		LeaseDuration:   cfg.LeaderElectionLeaseDuration,
		RenewDeadline:   cfg.LeaderElectionRenewDeadline,
		RetryPeriod:     cfg.LeaderElectionRetryPeriod,
		ReleaseOnCancel: true,
		Callbacks: leaderelection.LeaderCallbacks{
			OnStartedLeading: func(leaderCtx context.Context) {
				logger.Info(leaderCtx, "leader election acquired", slog.String("identity", nodeName))
				if err := ctrl.Run(leaderCtx); err != nil {
					select {
					case errCh <- err:
					default:
					}
				}
			},
			OnStoppedLeading: func() {
				logger.Warn(ctx, "leader election lost", slog.String("identity", nodeName))
				select {
				case stoppedCh <- struct{}{}:
				default:
				}
			},
			OnNewLeader: func(identity string) {
				if identity == nodeName {
					return
				}
				logger.Info(ctx, "leader election new leader observed", slog.String("identity", identity))
			},
		},
	}

	leaderElector, err := leaderelection.NewLeaderElector(leaderConfig)
	if err != nil {
		return err
	}

	for {
		runDone := make(chan struct{})
		go func() {
			leaderElector.Run(ctx)
			close(runDone)
		}()

		select {
		case <-ctx.Done():
			return nil
		case err := <-errCh:
			return err
		case <-stoppedCh:
			<-runDone
			if ctx.Err() != nil {
				return nil
			}
			logger.Info(ctx, "restarting leader election", slog.String("identity", nodeName))
		}
	}
}
