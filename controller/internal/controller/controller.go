package controller

import (
	"context"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/metric/noop"
	"go.opentelemetry.io/otel/trace"

	"github.com/hurdad/flow-pipe/controller/internal/observability"
	"github.com/hurdad/flow-pipe/controller/internal/store"
	flowpipev1 "github.com/hurdad/flow-pipe/gen/go/flowpipe/v1"
	"k8s.io/client-go/kubernetes"
)

// Controller is the core reconciliation engine.
// It is intentionally small and stateless.
type Controller struct {
	store  store.Store
	prefix string
	kube   kubernetes.Interface

	// queue is replaced by a fresh one for every Run after the first: Run
	// shuts its queue down on exit, and a shut-down queue never hands out
	// work again (e.g. after a leader-election lease is lost and regained).
	queueMu sync.Mutex
	queue   WorkQueue
	runs    int

	policy           RuntimePolicy
	resyncInterval   time.Duration
	reconcileTimeout time.Duration
	watchBackoffMin  time.Duration
	watchBackoffMax  time.Duration
	podFailureGrace  time.Duration

	// runtimeCache is set while the runtime informers of the current Run
	// are synced (nil otherwise: reads go to the API).
	runtimeCache atomic.Pointer[runtimeCache]

	// flowStates is the last derived state of every flow reconciled in the
	// current Run, reported by the flow_controller_flows gauge.
	statesMu   sync.Mutex
	flowStates map[string]flowpipev1.FlowState

	runtimeNamespace     string
	observabilityEnabled bool
	otelEndpoint         string
	workerCount          int

	logger observability.Logger
	tracer trace.Tracer

	reconcileSuccess metric.Int64Counter
	reconcileFailure metric.Int64Counter
	watchEvents      metric.Int64Counter
	queueDepth       metric.Int64ObservableGauge
	queueLagSeconds  metric.Float64Histogram
	flowsByState     metric.Int64ObservableGauge
}

// Default tunables; see the corresponding Option.
const (
	DefaultResyncInterval   = 10 * time.Minute
	DefaultReconcileTimeout = 60 * time.Second
	defaultWatchBackoffMin  = 500 * time.Millisecond
	defaultWatchBackoffMax  = 30 * time.Second
)

// Option customises a Controller.
type Option func(*Controller)

// WithRuntimePolicy restricts what flow specs may request (see RuntimePolicy).
func WithRuntimePolicy(p RuntimePolicy) Option {
	return func(c *Controller) { c.policy = p }
}

// WithResyncInterval sets how often every flow is re-enqueued and orphaned
// runtime objects are collected, independent of watch events. <= 0 disables.
func WithResyncInterval(d time.Duration) Option {
	return func(c *Controller) { c.resyncInterval = d }
}

// WithReconcileTimeout bounds a single reconcile. <= 0 disables the bound.
func WithReconcileTimeout(d time.Duration) Option {
	return func(c *Controller) { c.reconcileTimeout = d }
}

// WithWatchBackoff sets the delay range between watch restarts.
func WithWatchBackoff(minDelay, maxDelay time.Duration) Option {
	return func(c *Controller) {
		c.watchBackoffMin = minDelay
		c.watchBackoffMax = maxDelay
	}
}

// WithPodFailureGrace sets how long a runtime pod may be in a failing
// waiting state (CrashLoopBackOff, ImagePullBackOff, ...) before the flow is
// reported FAILED. <= 0 reports it immediately.
func WithPodFailureGrace(d time.Duration) Option {
	return func(c *Controller) { c.podFailureGrace = d }
}

// New creates a new controller instance.
//
// store: desired-state store (etcd-backed, abstracted)
// queue: work queue for reconciliation keys
// prefix: etcd path prefix to monitor
func New(
	store store.Store,
	queue WorkQueue,
	prefix string,
	logger observability.Logger,
	kube kubernetes.Interface,
	runtimeNamespace string,
	observabilityEnabled bool,
	otelEndpoint string,
	workerCount int,
	opts ...Option,
) *Controller {
	meter := otelMeter()

	reconcileSuccess, _ := meter.Int64Counter(
		"flow_controller_reconcile_success_total",
		metric.WithDescription("number of successful reconcile executions"),
	)
	reconcileFailure, _ := meter.Int64Counter(
		"flow_controller_reconcile_failure_total",
		metric.WithDescription("number of failed reconcile executions"),
	)
	watchEvents, _ := meter.Int64Counter(
		"flow_controller_watch_events_total",
		metric.WithDescription("number of watch events received"),
	)
	queueDepth, _ := meter.Int64ObservableGauge(
		"flow_controller_queue_depth",
		metric.WithDescription("number of items waiting in the controller work queue"),
	)
	queueLagSeconds, _ := meter.Float64Histogram(
		"flow_controller_queue_lag_seconds",
		metric.WithDescription("time spent waiting in the controller work queue in seconds"),
	)
	flowsByState, _ := meter.Int64ObservableGauge(
		"flow_controller_flows",
		metric.WithDescription("number of flows by derived state (attribute state), as last reconciled by the leader"),
	)

	c := &Controller{
		store:                store,
		queue:                queue,
		prefix:               prefix,
		kube:                 kube,
		runtimeNamespace:     runtimeNamespace,
		observabilityEnabled: observabilityEnabled,
		otelEndpoint:         otelEndpoint,
		workerCount:          workerCount,
		logger:               logger,
		tracer:               observability.Tracer("github.com/hurdad/flow-pipe/controller"),
		reconcileSuccess:     reconcileSuccess,
		reconcileFailure:     reconcileFailure,
		watchEvents:          watchEvents,
		queueDepth:           queueDepth,
		queueLagSeconds:      queueLagSeconds,
		flowsByState:         flowsByState,
		flowStates:           map[string]flowpipev1.FlowState{},
		podFailureGrace:      DefaultPodFailureGrace,
		resyncInterval:       DefaultResyncInterval,
		reconcileTimeout:     DefaultReconcileTimeout,
		watchBackoffMin:      defaultWatchBackoffMin,
		watchBackoffMax:      defaultWatchBackoffMax,
	}
	for _, opt := range opts {
		opt(c)
	}
	// Guard against a busy re-list loop.
	if c.watchBackoffMin <= 0 {
		c.watchBackoffMin = time.Millisecond
	}
	if c.watchBackoffMax < c.watchBackoffMin {
		c.watchBackoffMax = c.watchBackoffMin
	}

	if _, err := meter.RegisterCallback(
		func(ctx context.Context, observer metric.Observer) error {
			observer.ObserveInt64(queueDepth, int64(c.currentQueue().Len()))
			for state, n := range c.stateCounts() {
				observer.ObserveInt64(flowsByState, n, metric.WithAttributes(attribute.String("state", state.String())))
			}
			return nil
		},
		queueDepth,
		flowsByState,
	); err != nil {
		logger.Error(context.Background(), "failed to register controller metric callbacks", slog.Any("error", err))
	}

	return c
}

// setFlowState records name's derived state for the flows gauge.
func (c *Controller) setFlowState(name string, state flowpipev1.FlowState) {
	c.statesMu.Lock()
	defer c.statesMu.Unlock()
	c.flowStates[name] = state
}

// forgetFlowState drops a deleted flow from the flows gauge.
func (c *Controller) forgetFlowState(name string) {
	c.statesMu.Lock()
	defer c.statesMu.Unlock()
	delete(c.flowStates, name)
}

// stateCounts returns the number of flows in every state (zero included,
// so a gauge drops to 0 when its last flow leaves the state).
func (c *Controller) stateCounts() map[flowpipev1.FlowState]int64 {
	counts := make(map[flowpipev1.FlowState]int64, len(flowpipev1.FlowState_name))
	for v := range flowpipev1.FlowState_name {
		counts[flowpipev1.FlowState(v)] = 0
	}
	c.statesMu.Lock()
	defer c.statesMu.Unlock()
	for _, state := range c.flowStates {
		counts[state]++
	}
	return counts
}

// currentQueue returns the queue of the current (or last) Run.
func (c *Controller) currentQueue() WorkQueue {
	c.queueMu.Lock()
	defer c.queueMu.Unlock()
	return c.queue
}

// beginRun returns the queue for a new Run, replacing the previous Run's
// (shut down) queue with a fresh one.
func (c *Controller) beginRun() WorkQueue {
	c.queueMu.Lock()
	defer c.queueMu.Unlock()
	if c.runs > 0 {
		c.queue = NewMemoryQueue()
	}
	c.runs++

	// A new term starts from scratch: the previous term's view may be stale.
	c.resetFlowStates()
	return c.queue
}

// resetFlowStates empties the flows gauge (a new term, or a standby that
// must not keep reporting the last term's flows).
func (c *Controller) resetFlowStates() {
	c.statesMu.Lock()
	defer c.statesMu.Unlock()
	c.flowStates = map[string]flowpipev1.FlowState{}
}

// Run starts the controller event loop and blocks until context cancellation.
//
// Run may be called again after it returns (e.g. on every leader-election
// term); each call works on a fresh queue. Concurrent calls are not
// supported.
func (c *Controller) Run(ctx context.Context) error {
	workers := c.workerCount
	if workers < 1 {
		workers = 1
	}

	queue := c.beginRun()
	// Stop accepting new work whenever Run returns.
	defer queue.Shutdown()

	c.logger.Info(ctx, "controller starting", slog.Int("workers", workers))

	// ------------------------------------------------------------
	// Seed existing flows and collect orphans
	// ------------------------------------------------------------
	rev, err := c.resync(ctx, queue)
	if err != nil {
		return err
	}

	var wg sync.WaitGroup

	// ------------------------------------------------------------
	// Watch runtime workloads and pods: their changes update flow status.
	// ------------------------------------------------------------
	waitInformers := c.startRuntimeInformers(ctx, queue)

	// ------------------------------------------------------------
	// Start watch loop: watches from the listing revision, re-lists
	// and re-watches on failure, and resyncs periodically.
	// ------------------------------------------------------------
	wg.Add(1)
	go func() {
		defer wg.Done()
		c.logger.Info(ctx, "watch started")
		c.runWatch(ctx, queue, rev)
		c.logger.Info(ctx, "watch stopped")
	}()

	// ------------------------------------------------------------
	// Start workers
	// ------------------------------------------------------------
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			c.logger.Info(ctx, "worker started", slog.Int("id", id))
			c.worker(ctx, queue)
			c.logger.Info(ctx, "worker stopped", slog.Int("id", id))
		}(i)
	}

	// ------------------------------------------------------------
	// Block until shutdown
	// ------------------------------------------------------------
	<-ctx.Done()
	c.logger.Info(ctx, "controller shutdown requested")

	// Unblock workers waiting in Get, then wait for them and the watch.
	queue.Shutdown()
	wg.Wait()
	waitInformers()
	c.resetFlowStates()

	c.logger.Info(ctx, "controller stopped")
	return nil
}

func otelMeter() metric.Meter {
	provider := otel.GetMeterProvider()
	if provider == nil {
		return noop.NewMeterProvider().Meter("github.com/hurdad/flow-pipe/controller")
	}

	return provider.Meter("github.com/hurdad/flow-pipe/controller")
}
