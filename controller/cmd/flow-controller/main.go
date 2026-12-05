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
	"sync"
	"syscall"
	"time"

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
	// Health endpoints (liveness / readiness)
	// --------------------------------------------------
	if cfg.HealthAddr != "" {
		stopHealth, err := serveHealth(cfg.HealthAddr, st, logger)
		if err != nil {
			return fmt.Errorf("health endpoint: %w", err)
		}
		defer stopHealth()
	}

	// --------------------------------------------------
	// Runtime policy
	// --------------------------------------------------
	policy, err := runtimePolicy(ctx, cfg, logger)
	if err != nil {
		return err
	}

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
		controller.WithRuntimePolicy(policy),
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

// runtimePolicy maps the runtime settings onto the controller's
// RuntimePolicy. Image prefixes are normalized to end at a name boundary
// (see controller.NormalizeImagePrefixes); every changed prefix is logged.
func runtimePolicy(ctx context.Context, cfg config.Config, logger observability.Logger) (controller.RuntimePolicy, error) {
	tmpSizeLimit, err := controller.ParseTmpSizeLimit(cfg.RuntimeTmpSizeLimit)
	if err != nil {
		return controller.RuntimePolicy{}, err
	}
	prefixes, changed := controller.NormalizeImagePrefixes(cfg.RuntimeAllowedImagePrefixes)
	for _, prefix := range changed {
		logger.Warn(ctx, "runtime image prefix normalized to end at a path boundary",
			slog.String("prefix", prefix), slog.String("normalized", prefix+"/"))
	}
	return controller.RuntimePolicy{
		AllowedServiceAccounts:  cfg.RuntimeAllowedServiceAccounts,
		DefaultServiceAccount:   cfg.RuntimeDefaultServiceAccount,
		AllowedImagePrefixes:    prefixes,
		AllowedImagePullSecrets: cfg.RuntimeAllowedImagePullSecrets,
		AllowedRuntimeClasses:   cfg.RuntimeAllowedRuntimeClasses,
		DefaultImage:            cfg.RuntimeDefaultImage,
		ReservedLabelKeys:       cfg.RuntimeReservedLabelKeys,
		DeniedEnvPrefixes:       cfg.RuntimeDeniedEnvPrefixes,
		TmpSizeLimit:            tmpSizeLimit,
		TerminationGracePeriod:  cfg.RuntimeTerminationGracePeriod,
	}, nil
}

// readinessTimeout bounds the store check behind /readyz.
const readinessTimeout = time.Second

// pinger is the part of the store readiness needs.
type pinger interface {
	Ping(ctx context.Context) error
}

// healthHandler serves GET /healthz (200 while the process serves HTTP) and
// GET /readyz (200 when the store answers within readinessTimeout). Leader
// and standby instances are both ready: a standby must be able to take
// over, which only needs the store.
func healthHandler(st pinger) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("ok\n"))
	})
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), readinessTimeout)
		defer cancel()
		if err := st.Ping(ctx); err != nil {
			http.Error(w, "store unreachable", http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte("ok\n"))
	})
	return mux
}

// serveHealth serves healthHandler on addr until the returned stop
// function is called.
func serveHealth(addr string, st pinger, logger observability.Logger) (stop func(), err error) {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, err
	}
	srv := &http.Server{
		Handler:           healthHandler(st),
		ReadHeaderTimeout: 5 * time.Second,
		WriteTimeout:      5 * time.Second,
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Error(context.Background(), "health endpoint stopped", slog.Any("error", err))
		}
	}()
	logger.Info(context.Background(), "health endpoint listening", slog.String("addr", ln.Addr().String()))
	return func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
		<-done
	}, nil
}

// termRunner runs one controller Run per leadership term and never lets two
// overlap: a term that starts while the previous term's Run is still
// draining (its context is cancelled, but workers finish their reconcile)
// waits for it, so two Runs never reconcile concurrently in one process.
type termRunner struct {
	mu  sync.Mutex
	run func(context.Context) error
}

// runTerm runs one term. It returns nil if the term ended (ctx cancelled)
// before or while Run was running; only errors of a live term are
// reported.
func (t *termRunner) runTerm(ctx context.Context) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if ctx.Err() != nil {
		return nil // lost the lease while the previous term drained
	}
	if err := t.run(ctx); err != nil && ctx.Err() == nil {
		return err
	}
	return nil
}

// wait blocks until no term is running.
func (t *termRunner) wait() {
	t.mu.Lock()
	defer t.mu.Unlock()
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
	terms := &termRunner{run: ctrl.Run}

	leaderConfig := leaderelection.LeaderElectionConfig{
		Lock:            lock,
		LeaseDuration:   cfg.LeaderElectionLeaseDuration,
		RenewDeadline:   cfg.LeaderElectionRenewDeadline,
		RetryPeriod:     cfg.LeaderElectionRetryPeriod,
		ReleaseOnCancel: true,
		Callbacks: leaderelection.LeaderCallbacks{
			OnStartedLeading: func(leaderCtx context.Context) {
				logger.Info(leaderCtx, "leader election acquired", slog.String("identity", nodeName))
				if err := terms.runTerm(leaderCtx); err != nil {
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
			// Let the last term's Run finish before the store is closed.
			terms.wait()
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
