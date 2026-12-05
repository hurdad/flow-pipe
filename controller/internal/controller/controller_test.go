package controller

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	flowpipev1 "github.com/hurdad/flow-pipe/gen/go/flowpipe/v1"
	"go.opentelemetry.io/otel"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	batchv1 "k8s.io/api/batch/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/hurdad/flow-pipe/controller/internal/observability"
	"github.com/hurdad/flow-pipe/controller/internal/store"
)

// ------------------------------------------------------------
// fake store
// ------------------------------------------------------------

type activeResult struct {
	spec    *flowpipev1.FlowSpec
	version uint64
	err     error
}

type fakeWatch struct {
	ch      chan store.WatchEvent
	stopped chan struct{}
	once    sync.Once
	err     error // reported by Err once ch is closed
}

func (w *fakeWatch) Events() <-chan store.WatchEvent { return w.ch }
func (w *fakeWatch) Stop()                           { w.once.Do(func() { close(w.stopped) }) }
func (w *fakeWatch) Err() error                      { return w.err }

func newFakeWatch() *fakeWatch {
	return &fakeWatch{ch: make(chan store.WatchEvent, 16), stopped: make(chan struct{})}
}

type fakeStore struct {
	mu        sync.Mutex
	flows     []*flowpipev1.Flow
	listErr   error
	active    map[string][]activeResult // consumed in order; last one repeats
	getCalls  map[string]int
	statusErr error
	statuses  map[string]*flowpipev1.FlowStatus
	writes    int // successful UpdateStatus calls

	getStatusErr error
	statusReads  int
	watch        *fakeWatch   // returned by WatchFlows once pending is empty
	pending      []*fakeWatch // returned (in order) by the first WatchFlows calls
	rev          int64        // revision reported by ListFlows
	lists        int
	watchRevs    []int64     // fromRevision of every WatchFlows call
	notify       chan string // receives the flow name after every GetActiveFlow
}

func newFakeStore() *fakeStore {
	return &fakeStore{
		active:   map[string][]activeResult{},
		getCalls: map[string]int{},
		statuses: map[string]*flowpipev1.FlowStatus{},
		watch:    newFakeWatch(),
		notify:   make(chan string, 64),
	}
}

func (s *fakeStore) ListFlows(context.Context) ([]*flowpipev1.Flow, int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lists++
	return s.flows, s.rev, s.listErr
}

func (s *fakeStore) WatchFlows(_ context.Context, fromRevision int64) store.WatchStream {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.watchRevs = append(s.watchRevs, fromRevision)
	if len(s.pending) > 0 {
		w := s.pending[0]
		s.pending = s.pending[1:]
		return w
	}
	return s.watch
}

func (s *fakeStore) listCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lists
}

func (s *fakeStore) watchRevisions() []int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]int64(nil), s.watchRevs...)
}

func (s *fakeStore) GetActiveFlow(_ context.Context, name string) (*flowpipev1.FlowSpec, uint64, error) {
	s.mu.Lock()
	results := s.active[name]
	i := s.getCalls[name]
	s.getCalls[name]++
	s.mu.Unlock()
	defer func() { s.notify <- name }()
	if len(results) == 0 {
		return nil, 0, nil
	}
	if i >= len(results) {
		i = len(results) - 1
	}
	r := results[i]
	return r.spec, r.version, r.err
}

func (s *fakeStore) UpdateStatus(_ context.Context, name string, st *flowpipev1.FlowStatus) error {
	if s.statusErr != nil {
		return s.statusErr
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.statuses[name] = st
	s.writes++
	return nil
}

func (s *fakeStore) GetStatus(_ context.Context, name string) (*flowpipev1.FlowStatus, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.getStatusErr != nil {
		return nil, s.getStatusErr
	}
	s.statusReads++
	return s.statuses[name], nil
}

func (s *fakeStore) Ping(context.Context) error { return nil }

func (s *fakeStore) Close() error { return nil }

func (s *fakeStore) writeCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.writes
}

func (s *fakeStore) status(name string) *flowpipev1.FlowStatus {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.statuses[name]
}

func (s *fakeStore) calls(name string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.getCalls[name]
}

func streamingSpec(name string) *flowpipev1.FlowSpec {
	image := "runtime:test"
	return &flowpipev1.FlowSpec{
		Name:       name,
		Kubernetes: &flowpipev1.KubernetesSettings{Image: &image},
		Execution:  &flowpipev1.Execution{Mode: flowpipev1.ExecutionMode_EXECUTION_MODE_STREAMING},
	}
}

func newTestController(st store.Store, q WorkQueue, kube *fake.Clientset, workers int, opts ...Option) *Controller {
	return New(st, q, "test", observability.Logger{}, kube, "ns", true, "collector:4317", workers, opts...)
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

// ------------------------------------------------------------
// Run / watch / worker / reconcile
// ------------------------------------------------------------

func TestRunSeedsWatchesAndReconciles(t *testing.T) {
	st := newFakeStore()
	st.flows = []*flowpipev1.Flow{{Name: "seeded"}}
	st.active["seeded"] = []activeResult{{spec: streamingSpec("seeded"), version: 1}}
	st.active["added"] = []activeResult{{spec: streamingSpec("added"), version: 2}}
	st.active["updated"] = []activeResult{{spec: streamingSpec("updated"), version: 3}}
	// "deleted" has no active spec: reconcile removes its runtime resources.

	kube := fake.NewSimpleClientset()
	ctrl := newTestController(st, NewMemoryQueue(), kube, 0) // 0 clamps to 1 worker

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- ctrl.Run(ctx) }()

	waitFor(t, "seeded flow status", func() bool { return st.status("seeded") != nil })

	st.watch.ch <- store.WatchEvent{Type: store.WatchAdded, Flow: &flowpipev1.Flow{Name: "added"}}
	st.watch.ch <- store.WatchEvent{Type: store.WatchUpdated, Flow: &flowpipev1.Flow{Name: "updated"}}
	st.watch.ch <- store.WatchEvent{Type: store.WatchDeleted, Flow: &flowpipev1.Flow{Name: "deleted"}}
	st.watch.ch <- store.WatchEvent{Type: store.WatchAdded} // nil flow: ignored
	st.watch.ch <- store.WatchEvent{Type: "UNKNOWN", Flow: &flowpipev1.Flow{Name: "ignored"}}

	waitFor(t, "added/updated status", func() bool {
		return st.status("added") != nil && st.status("updated") != nil
	})
	waitFor(t, "deleted reconcile", func() bool { return st.calls("deleted") > 0 })

	got := st.status("added")
	if got.GetState() != flowpipev1.FlowState_FLOW_STATE_DEPLOYING || got.GetActiveVersion() != 2 || got.GetWorkload() != "added-runtime" {
		t.Fatalf("status for added: %v", got)
	}
	if _, err := kube.AppsV1().Deployments("ns").Get(context.Background(), "updated-runtime", metav1.GetOptions{}); err != nil {
		t.Fatalf("deployment for updated flow: %v", err)
	}
	if st.calls("ignored") != 0 {
		t.Fatal("unknown event type must not enqueue")
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Run did not return after cancel")
	}
	select {
	case <-st.watch.stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("watch stream not stopped")
	}
}

func TestRunReturnsListError(t *testing.T) {
	st := newFakeStore()
	st.listErr = errors.New("etcd down")
	ctrl := newTestController(st, NewMemoryQueue(), fake.NewSimpleClientset(), 2)

	if err := ctrl.Run(context.Background()); !errors.Is(err, st.listErr) {
		t.Fatalf("expected list error, got %v", err)
	}
}

func TestWorkerRetriesFailedReconcile(t *testing.T) {
	st := newFakeStore()
	st.active["flaky"] = []activeResult{
		{err: errors.New("transient")},
		{spec: streamingSpec("flaky"), version: 9},
	}
	q := NewMemoryQueue()
	ctrl := newTestController(st, q, fake.NewSimpleClientset(), 1)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	q.Add("flaky")
	go ctrl.worker(ctx, q)

	waitFor(t, "retry to succeed", func() bool { return st.status("flaky") != nil })
	if st.calls("flaky") < 2 {
		t.Fatalf("expected a retry, got %d calls", st.calls("flaky"))
	}
	if st.status("flaky").GetActiveVersion() != 9 {
		t.Fatalf("status: %v", st.status("flaky"))
	}
}

func TestWorkerIdlesAfterQueueShutdown(t *testing.T) {
	q := NewMemoryQueue()
	q.Shutdown()
	ctrl := newTestController(newFakeStore(), q, fake.NewSimpleClientset(), 1)

	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	done := make(chan struct{})
	go func() { ctrl.worker(ctx, q); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("worker did not exit on context cancel")
	}
}

func TestRunWatchRelistsAndRewatchesWhenStreamCloses(t *testing.T) {
	st := newFakeStore()
	st.rev = 41
	st.flows = []*flowpipev1.Flow{{Name: "relisted"}}
	first := newFakeWatch()
	first.err = errors.New("mvcc: required revision has been compacted")
	close(first.ch)
	st.pending = []*fakeWatch{first}

	q := NewMemoryQueue()
	ctrl := newTestController(st, q, fake.NewSimpleClientset(), 1, WithWatchBackoff(time.Millisecond, 5*time.Millisecond))

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { ctrl.runWatch(ctx, q, 7); close(done) }()

	// First watch starts after the initial listing (rev 7); after it fails
	// the flows are re-listed (rev 41) and watched again from there.
	waitFor(t, "re-watch", func() bool { return len(st.watchRevisions()) >= 2 })
	if got := st.watchRevisions()[:2]; got[0] != 8 || got[1] != 42 {
		t.Fatalf("watch revisions: %v", got)
	}
	if st.listCount() != 1 {
		t.Fatalf("expected one re-list, got %d", st.listCount())
	}
	if q.Len() != 1 {
		t.Fatalf("re-list must enqueue every flow, queue len %d", q.Len())
	}
	select {
	case <-first.stopped:
	default:
		t.Fatal("failed watch not stopped")
	}

	// Events on the new watch are still processed.
	st.watch.ch <- store.WatchEvent{Type: store.WatchAdded, Flow: &flowpipev1.Flow{Name: "new"}}
	waitFor(t, "event after re-watch", func() bool { return q.Len() == 2 })

	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("runWatch did not return on cancel")
	}
}

func TestRunWatchRetriesFailedRelist(t *testing.T) {
	st := newFakeStore()
	st.listErr = errors.New("etcd down")
	first := newFakeWatch()
	close(first.ch) // closed without error: still re-list
	st.pending = []*fakeWatch{first}

	q := NewMemoryQueue()
	ctrl := newTestController(st, q, fake.NewSimpleClientset(), 1, WithWatchBackoff(0, 0))

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { ctrl.runWatch(ctx, q, 0); close(done) }()

	waitFor(t, "repeated re-list attempts", func() bool { return st.listCount() >= 3 })
	if revs := st.watchRevisions(); len(revs) != 1 || revs[0] != 0 {
		t.Fatalf("must not re-watch before a successful re-list: %v", revs)
	}
	st.mu.Lock()
	st.listErr = nil
	st.mu.Unlock()
	waitFor(t, "re-watch after recovery", func() bool { return len(st.watchRevisions()) == 2 })

	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("runWatch did not return on cancel")
	}
}

func TestRunWatchPeriodicResync(t *testing.T) {
	st := newFakeStore()
	st.flows = []*flowpipev1.Flow{{Name: "a"}, {Name: "b"}}
	q := NewMemoryQueue()
	ctrl := newTestController(st, q, fake.NewSimpleClientset(), 1, WithResyncInterval(20*time.Millisecond))

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { ctrl.runWatch(ctx, q, 3); close(done) }()

	waitFor(t, "periodic resyncs", func() bool { return st.listCount() >= 2 })
	if q.Len() != 2 {
		t.Fatalf("resync must enqueue all flows, queue len %d", q.Len())
	}
	if revs := st.watchRevisions(); len(revs) != 1 {
		t.Fatalf("resync must keep the existing watch: %v", revs)
	}
	cancel()
	<-done
}

func TestRunGarbageCollectsOrphans(t *testing.T) {
	ctx := context.Background()
	kube := fake.NewSimpleClientset()
	// Runtime objects for a flow that no longer exists in the store...
	if _, err := ensureRuntime(ctx, kube, "ns", streamingSpec("orphan"), "", false, "", RuntimePolicy{}); err != nil {
		t.Fatal(err)
	}
	// ...and for one that does.
	if _, err := ensureRuntime(ctx, kube, "ns", streamingSpec("kept"), "", false, "", RuntimePolicy{}); err != nil {
		t.Fatal(err)
	}

	st := newFakeStore()
	st.flows = []*flowpipev1.Flow{{Name: "kept"}}
	st.active["kept"] = []activeResult{{spec: streamingSpec("kept"), version: 1}}
	ctrl := newTestController(st, NewMemoryQueue(), kube, 1)

	runCtx, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- ctrl.Run(runCtx) }()

	waitFor(t, "orphan deleted", func() bool {
		_, err := kube.AppsV1().Deployments("ns").Get(ctx, "orphan-runtime", metav1.GetOptions{})
		return apierrors.IsNotFound(err)
	})
	if _, err := kube.CoreV1().ConfigMaps("ns").Get(ctx, "orphan-config", metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatalf("orphan configmap still present: %v", err)
	}
	if _, err := kube.AppsV1().Deployments("ns").Get(ctx, "kept-runtime", metav1.GetOptions{}); err != nil {
		t.Fatalf("live flow's deployment removed: %v", err)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestEnqueueOrphansToleratesListErrors(t *testing.T) {
	kube := fake.NewSimpleClientset()
	if _, err := ensureRuntime(context.Background(), kube, "ns", streamingSpec("orphan"), "", false, "", RuntimePolicy{}); err != nil {
		t.Fatal(err)
	}
	for _, r := range []string{"daemonsets", "jobs", "cronjobs", "configmaps"} {
		kube.PrependReactor("list", r, failOn("list", r))
	}
	q := NewMemoryQueue()
	c := newTestController(newFakeStore(), q, kube, 1)
	c.enqueueOrphans(context.Background(), q, map[string]struct{}{})
	if q.Len() != 1 {
		t.Fatalf("orphan found via deployments must still be enqueued, len %d", q.Len())
	}

	// No Kubernetes client: nothing to collect.
	c.kube = nil
	c.enqueueOrphans(context.Background(), q, nil)
}

// Run must work again after a previous Run returned (leader election calls
// it once per leadership term): each Run gets a fresh queue.
func TestRunAgainAfterCancelStillReconciles(t *testing.T) {
	st := newFakeStore()
	st.flows = []*flowpipev1.Flow{{Name: "f"}}
	st.active["f"] = []activeResult{{spec: streamingSpec("f"), version: 1}}
	st.active["later"] = []activeResult{{spec: streamingSpec("later"), version: 2}}
	ctrl := newTestController(st, NewMemoryQueue(), fake.NewSimpleClientset(), 1)

	runOnce := func(term string, events func()) {
		t.Helper()
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { done <- ctrl.Run(ctx) }()
		events()
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("%s Run: %v", term, err)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("%s Run did not return", term)
		}
	}

	runOnce("first", func() {
		waitFor(t, "first-term reconcile", func() bool { return st.calls("f") >= 1 })
	})
	firstQueue := ctrl.currentQueue()

	st.watch = newFakeWatch()
	runOnce("second", func() {
		waitFor(t, "second-term seed reconcile", func() bool { return st.calls("f") >= 2 })
		st.watch.ch <- store.WatchEvent{Type: store.WatchAdded, Flow: &flowpipev1.Flow{Name: "later"}}
		waitFor(t, "second-term watch reconcile", func() bool { return st.status("later") != nil })
	})
	if ctrl.currentQueue() == firstQueue {
		t.Fatal("second Run must use a fresh queue")
	}
}

func TestReconcileTimeout(t *testing.T) {
	st := newFakeStore()
	st.active["slow"] = []activeResult{{spec: streamingSpec("slow"), version: 1}}
	kube := fake.NewSimpleClientset()
	var sawDeadline bool
	var mu sync.Mutex
	c := newTestController(st, NewMemoryQueue(), kube, 1, WithReconcileTimeout(50*time.Millisecond))
	// Observe the deadline through the store context.
	c.store = deadlineStore{fakeStore: st, saw: func(ok bool) { mu.Lock(); sawDeadline = ok; mu.Unlock() }}
	if _, err := c.reconcileWithTimeout(context.Background(), "slow"); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	got := sawDeadline
	mu.Unlock()
	if !got {
		t.Fatal("reconcile context must carry a deadline")
	}

	// Disabled: no deadline.
	c.reconcileTimeout = 0
	if _, err := c.reconcileWithTimeout(context.Background(), "slow"); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	got = sawDeadline
	mu.Unlock()
	if got {
		t.Fatal("timeout 0 must not set a deadline")
	}
}

type deadlineStore struct {
	*fakeStore
	saw func(bool)
}

func (d deadlineStore) GetActiveFlow(ctx context.Context, name string) (*flowpipev1.FlowSpec, uint64, error) {
	_, ok := ctx.Deadline()
	d.saw(ok)
	return d.fakeStore.GetActiveFlow(ctx, name)
}

func TestReconcileErrors(t *testing.T) {
	ctx := context.Background()

	t.Run("store get", func(t *testing.T) {
		st := newFakeStore()
		st.active["x"] = []activeResult{{err: errors.New("boom")}}
		c := newTestController(st, NewMemoryQueue(), fake.NewSimpleClientset(), 1)
		if err := c.reconcile(ctx, "x"); err == nil {
			t.Fatal("expected error")
		}
	})

	t.Run("delete runtime", func(t *testing.T) {
		kube := fake.NewSimpleClientset()
		kube.PrependReactor("get", "deployments", func(k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, errors.New("api unavailable")
		})
		c := newTestController(newFakeStore(), NewMemoryQueue(), kube, 1)
		if err := c.reconcile(ctx, "gone"); err == nil {
			t.Fatal("expected delete error")
		}
	})

	t.Run("ensure runtime", func(t *testing.T) {
		st := newFakeStore()
		st.active["s"] = []activeResult{{spec: streamingSpec("s"), version: 1}}
		kube := fake.NewSimpleClientset()
		kube.PrependReactor("create", "deployments", failOn("create", "deployments"))
		c := newTestController(st, NewMemoryQueue(), kube, 1)
		if err := c.reconcile(ctx, "s"); err == nil {
			t.Fatal("expected create error")
		}
	})

	t.Run("missing image without default sets FAILED", func(t *testing.T) {
		st := newFakeStore()
		st.active["noimage"] = []activeResult{{spec: &flowpipev1.FlowSpec{Name: "noimage"}, version: 1}}
		c := newTestController(st, NewMemoryQueue(), fake.NewSimpleClientset(), 1)
		if err := c.reconcile(ctx, "noimage"); err != nil {
			t.Fatalf("missing image must not be retried: %v", err)
		}
		got := st.status("noimage")
		if got.GetState() != flowpipev1.FlowState_FLOW_STATE_FAILED || !strings.Contains(got.GetMessage(), "runtime image is required") {
			t.Fatalf("status: %v", got)
		}
	})

	t.Run("policy rejection sets FAILED status without retry", func(t *testing.T) {
		st := newFakeStore()
		st.active["bad"] = []activeResult{{spec: streamingSpec("bad"), version: 4}}
		kube := fake.NewSimpleClientset()
		c := newTestController(st, NewMemoryQueue(), kube, 1,
			WithRuntimePolicy(RuntimePolicy{AllowedImagePrefixes: []string{"ghcr.io/acme/"}}))
		if err := c.reconcile(ctx, "bad"); err != nil {
			t.Fatalf("policy rejection must not be retried: %v", err)
		}
		got := st.status("bad")
		if got.GetState() != flowpipev1.FlowState_FLOW_STATE_FAILED || got.GetActiveVersion() != 4 || got.GetMessage() == "" {
			t.Fatalf("status: %v", got)
		}
		if _, err := kube.AppsV1().Deployments("ns").Get(ctx, "bad-runtime", metav1.GetOptions{}); !apierrors.IsNotFound(err) {
			t.Fatalf("rejected flow must not get a deployment: %v", err)
		}
	})

	t.Run("status write for deleted flow is retried", func(t *testing.T) {
		st := newFakeStore()
		st.active["racing"] = []activeResult{{spec: streamingSpec("racing"), version: 1}}
		st.statusErr = store.ErrFlowNotFound
		c := newTestController(st, NewMemoryQueue(), fake.NewSimpleClientset(), 1)
		if err := c.reconcile(ctx, "racing"); !errors.Is(err, store.ErrFlowNotFound) {
			t.Fatalf("expected ErrFlowNotFound, got %v", err)
		}
	})

	t.Run("update status", func(t *testing.T) {
		st := newFakeStore()
		st.active["s"] = []activeResult{{spec: streamingSpec("s"), version: 1}}
		st.statusErr = errors.New("write failed")
		c := newTestController(st, NewMemoryQueue(), fake.NewSimpleClientset(), 1)
		if err := c.reconcile(ctx, "s"); !errors.Is(err, st.statusErr) {
			t.Fatalf("expected status error, got %v", err)
		}
	})
}

func TestQueueDepthMetricCallback(t *testing.T) {
	prev := otel.GetMeterProvider()
	reader := sdkmetric.NewManualReader()
	otel.SetMeterProvider(sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)))
	t.Cleanup(func() { otel.SetMeterProvider(prev) })

	q := NewMemoryQueue()
	q.Add("a")
	q.Add("b")
	newTestController(newFakeStore(), q, fake.NewSimpleClientset(), 1)

	var rm metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &rm); err != nil {
		t.Fatal(err)
	}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != "flow_controller_queue_depth" {
				continue
			}
			g := m.Data.(metricdata.Gauge[int64])
			if len(g.DataPoints) != 1 || g.DataPoints[0].Value != 2 {
				t.Fatalf("queue depth points: %+v", g.DataPoints)
			}
			return
		}
	}
	t.Fatal("queue depth metric not reported")
}

// ------------------------------------------------------------
// MemoryQueue
// ------------------------------------------------------------

func TestMemoryQueue(t *testing.T) {
	q := NewMemoryQueue()
	q.Add("a")
	if q.Len() != 1 {
		t.Fatalf("len: %d", q.Len())
	}
	time.Sleep(2 * time.Millisecond)
	key, lag, ok := q.Get()
	if !ok || key != "a" || lag <= 0 {
		t.Fatalf("get: %q %v %v", key, lag, ok)
	}

	// Retry re-enqueues with rate limiting and marks a new enqueue time.
	q.Retry("a")
	key, lag, ok = q.Get()
	if !ok || key != "a" || lag <= 0 {
		t.Fatalf("get after retry: %q %v %v", key, lag, ok)
	}
	q.Forget("a")

	// An item that bypassed Add has no recorded enqueue time: lag is 0.
	q.q.Add("raw")
	key, lag, ok = q.Get()
	if !ok || key != "raw" || lag != 0 {
		t.Fatalf("raw get: %q %v %v", key, lag, ok)
	}
	q.Forget("raw")

	q.Shutdown()
	if _, _, ok := q.Get(); ok {
		t.Fatal("Get after Shutdown must report shutdown")
	}
}

// ------------------------------------------------------------
// runtime.go branches not covered by runtime_test.go
// ------------------------------------------------------------

func failOn(verb, resource string) k8stesting.ReactionFunc {
	return func(a k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewInternalError(errors.New(verb + " " + resource + " failed"))
	}
}

func TestDeleteRuntimeResources(t *testing.T) {
	ctx := context.Background()

	if err := deleteRuntimeResources(ctx, nil, "ns", "f"); err == nil {
		t.Fatal("nil client must fail")
	}
	if err := deleteRuntimeResources(ctx, fake.NewSimpleClientset(), "ns", ""); err == nil {
		t.Fatal("empty flow name must fail")
	}

	// Nothing exists: NotFound is not an error.
	if err := deleteRuntimeResources(ctx, fake.NewSimpleClientset(), "ns", "f"); err != nil {
		t.Fatalf("delete of absent resources: %v", err)
	}

	// Everything exists: all removed.
	kube := fake.NewSimpleClientset()
	for _, spec := range []*flowpipev1.FlowSpec{streamingSpec("f")} {
		if _, err := ensureRuntime(ctx, kube, "ns", spec, "", false, "", RuntimePolicy{}); err != nil {
			t.Fatal(err)
		}
	}
	if err := deleteRuntimeResources(ctx, kube, "ns", "f"); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if _, err := kube.AppsV1().Deployments("ns").Get(ctx, "f-runtime", metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatalf("deployment still present: %v", err)
	}
	if _, err := kube.CoreV1().ConfigMaps("ns").Get(ctx, "f-config", metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatalf("configmap still present: %v", err)
	}

	// Every delete fails: all five errors are joined.
	kube = fake.NewSimpleClientset(ownedObjects("ns", "f")...)
	for _, r := range []string{"deployments", "daemonsets", "jobs", "cronjobs", "configmaps"} {
		kube.PrependReactor("delete", r, failOn("delete", r))
	}
	err := deleteRuntimeResources(ctx, kube, "ns", "f")
	if err == nil {
		t.Fatal("expected joined error")
	}
	if n := len(err.(interface{ Unwrap() []error }).Unwrap()); n != 5 {
		t.Fatalf("expected 5 joined errors, got %d: %v", n, err)
	}
}

func TestEnsureRuntimeValidation(t *testing.T) {
	ctx := context.Background()
	kube := fake.NewSimpleClientset()

	cases := map[string]struct {
		client *fake.Clientset
		spec   *flowpipev1.FlowSpec
	}{
		"nil client": {nil, streamingSpec("a")},
		"nil spec":   {kube, nil},
		"no name":    {kube, &flowpipev1.FlowSpec{}},
		"no image":   {kube, &flowpipev1.FlowSpec{Name: "a"}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			var client = tc.client
			var err error
			if client == nil {
				_, err = ensureRuntime(ctx, nil, "ns", tc.spec, "", false, "", RuntimePolicy{})
			} else {
				_, err = ensureRuntime(ctx, client, "ns", tc.spec, "", false, "", RuntimePolicy{})
			}
			if err == nil {
				t.Fatal("expected error")
			}
		})
	}
}

func TestEnsureRuntimeDefaultsToDeployment(t *testing.T) {
	ctx := context.Background()
	kube := fake.NewSimpleClientset()

	// No Execution at all: streaming default.
	spec := streamingSpec("nomode")
	spec.Execution = nil
	if name, err := ensureRuntime(ctx, kube, "ns", spec, "", false, "", RuntimePolicy{}); err != nil || name != "nomode-runtime" {
		t.Fatalf("nil execution: %q %v", name, err)
	}

	// Unspecified mode: default branch, still a Deployment.
	spec = streamingSpec("unspecified")
	spec.Execution.Mode = flowpipev1.ExecutionMode_EXECUTION_MODE_UNSPECIFIED
	if name, err := ensureRuntime(ctx, kube, "ns", spec, "", false, "", RuntimePolicy{}); err != nil || name != "unspecified-runtime" {
		t.Fatalf("unspecified: %q %v", name, err)
	}
	if _, err := kube.AppsV1().Deployments("ns").Get(ctx, "unspecified-runtime", metav1.GetOptions{}); err != nil {
		t.Fatal(err)
	}
}

func TestApplyGetErrorsPropagate(t *testing.T) {
	ctx := context.Background()
	image := "runtime:test"

	daemonSpec := streamingSpec("d")
	daemonSpec.KubernetesOptions = &flowpipev1.KubernetesOptions{StreamingWorkloadKind: flowpipev1.StreamingWorkloadKind_STREAMING_WORKLOAD_KIND_DAEMONSET}
	jobSpec := &flowpipev1.FlowSpec{Name: "j", Kubernetes: &flowpipev1.KubernetesSettings{Image: &image},
		Execution: &flowpipev1.Execution{Mode: flowpipev1.ExecutionMode_EXECUTION_MODE_JOB}}
	cronSpec := &flowpipev1.FlowSpec{Name: "c", Kubernetes: &flowpipev1.KubernetesSettings{Image: &image},
		Execution:         &flowpipev1.Execution{Mode: flowpipev1.ExecutionMode_EXECUTION_MODE_JOB},
		KubernetesOptions: &flowpipev1.KubernetesOptions{Cron: &flowpipev1.KubernetesCronOptions{Schedule: "* * * * *"}}}

	cases := []struct {
		resource string
		spec     *flowpipev1.FlowSpec
	}{
		{"configmaps", streamingSpec("cm")},
		{"deployments", streamingSpec("dep")},
		{"daemonsets", daemonSpec},
		{"jobs", jobSpec},
		{"cronjobs", cronSpec},
	}
	for _, tc := range cases {
		t.Run(tc.resource, func(t *testing.T) {
			kube := fake.NewSimpleClientset()
			kube.PrependReactor("get", tc.resource, failOn("get", tc.resource))
			if _, err := ensureRuntime(ctx, kube, "ns", tc.spec, "", false, "", RuntimePolicy{}); err == nil {
				t.Fatal("expected get error to propagate")
			}
		})
	}
}

func TestApplyDaemonSetUpdatesExisting(t *testing.T) {
	ctx := context.Background()
	kube := fake.NewSimpleClientset()
	spec := streamingSpec("ds")
	spec.KubernetesOptions = &flowpipev1.KubernetesOptions{StreamingWorkloadKind: flowpipev1.StreamingWorkloadKind_STREAMING_WORKLOAD_KIND_DAEMONSET}

	if _, err := ensureRuntime(ctx, kube, "ns", spec, "", false, "", RuntimePolicy{}); err != nil {
		t.Fatal(err)
	}
	newImage := "runtime:v2"
	spec.Kubernetes.Image = &newImage
	if _, err := ensureRuntime(ctx, kube, "ns", spec, "", false, "", RuntimePolicy{}); err != nil {
		t.Fatal(err)
	}
	ds, err := kube.AppsV1().DaemonSets("ns").Get(ctx, "ds-runtime", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if got := ds.Spec.Template.Spec.Containers[0].Image; got != newImage {
		t.Fatalf("daemonset image not updated: %q", got)
	}
}

func TestApplyJobRecreatesOnlyWhenSpecChanges(t *testing.T) {
	ctx := context.Background()
	kube := fake.NewSimpleClientset()
	image := "runtime:v1"
	spec := &flowpipev1.FlowSpec{Name: "job", Kubernetes: &flowpipev1.KubernetesSettings{Image: &image},
		Execution: &flowpipev1.Execution{Mode: flowpipev1.ExecutionMode_EXECUTION_MODE_JOB}}

	if _, err := ensureRuntime(ctx, kube, "ns", spec, "", false, "", RuntimePolicy{}); err != nil {
		t.Fatal(err)
	}
	countDeletes := func() int {
		n := 0
		for _, a := range kube.Actions() {
			if a.GetVerb() == "delete" && a.GetResource().Resource == "jobs" {
				if d, ok := a.(k8stesting.DeleteAction); ok && d.GetName() == "job" {
					n++
				}
			}
		}
		return n
	}

	// Unchanged spec: the Job (possibly completed) is left alone.
	if _, err := ensureRuntime(ctx, kube, "ns", spec, "", false, "", RuntimePolicy{}); err != nil {
		t.Fatal(err)
	}
	if n := countDeletes(); n != 0 {
		t.Fatalf("unchanged job must not be deleted, got %d deletes", n)
	}

	// Changed spec: deleted (foreground propagation: the Job only goes away
	// once its pods are gone) and recreated once it is gone.
	newImage := "runtime:v2"
	spec.Kubernetes.Image = &newImage
	if _, err := ensureRuntime(ctx, kube, "ns", spec, "", false, "", RuntimePolicy{}); err != nil {
		t.Fatal(err)
	}
	job, err := kube.BatchV1().Jobs("ns").Get(ctx, "job", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if got := job.Spec.Template.Spec.Containers[0].Image; got != newImage {
		t.Fatalf("job not recreated with new image, got %q", got)
	}
	if n := countDeletes(); n != 1 {
		t.Fatalf("expected one job delete, got %d", n)
	}
	for _, a := range kube.Actions() {
		if d, ok := a.(k8stesting.DeleteActionImpl); ok && d.GetResource().Resource == "jobs" {
			if p := d.DeleteOptions.PropagationPolicy; p == nil || *p != metav1.DeletePropagationForeground {
				t.Fatalf("job delete must use foreground propagation: %v", p)
			}
		}
	}
}

func TestApplyJobErrors(t *testing.T) {
	ctx := context.Background()
	image := "runtime:v1"
	newSpec := func(img string) *flowpipev1.FlowSpec {
		return &flowpipev1.FlowSpec{Name: "job", Kubernetes: &flowpipev1.KubernetesSettings{Image: &img},
			Execution: &flowpipev1.Execution{Mode: flowpipev1.ExecutionMode_EXECUTION_MODE_JOB}}
	}

	t.Run("terminating", func(t *testing.T) {
		now := metav1.Now()
		kube := fake.NewSimpleClientset(&batchv1.Job{ObjectMeta: metav1.ObjectMeta{
			Name: "job", Namespace: "ns", DeletionTimestamp: &now, Finalizers: []string{"x"},
			Labels: map[string]string{flowLabelKey: "job"}}})
		_, err := ensureRuntime(ctx, kube, "ns", newSpec(image), "", false, "", RuntimePolicy{})
		var waiting *requeueError
		if !errors.As(err, &waiting) || waiting.after <= 0 {
			t.Fatalf("terminating job must be requeued, got %v", err)
		}
	})

	for _, verb := range []string{"delete", "create", "get"} {
		t.Run(verb, func(t *testing.T) {
			kube := fake.NewSimpleClientset(&batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: "job", Namespace: "ns",
				Labels: map[string]string{flowLabelKey: "job"}}})
			kube.PrependReactor(verb, "jobs", failOn(verb, "jobs"))
			if _, err := ensureRuntime(ctx, kube, "ns", newSpec(image), "", false, "", RuntimePolicy{}); err == nil {
				t.Fatalf("%s failure must propagate", verb)
			}
		})
	}
}

func TestEnsureRuntimeRemovesWorkloadsOfPreviousMode(t *testing.T) {
	ctx := context.Background()
	kube := fake.NewSimpleClientset()
	spec := streamingSpec("switch")

	exists := func(kind string) bool {
		var err error
		switch kind {
		case "deployment":
			_, err = kube.AppsV1().Deployments("ns").Get(ctx, "switch-runtime", metav1.GetOptions{})
		case "daemonset":
			_, err = kube.AppsV1().DaemonSets("ns").Get(ctx, "switch-runtime", metav1.GetOptions{})
		case "job":
			_, err = kube.BatchV1().Jobs("ns").Get(ctx, "switch", metav1.GetOptions{})
		case "cronjob":
			_, err = kube.BatchV1().CronJobs("ns").Get(ctx, "switch", metav1.GetOptions{})
		}
		return err == nil
	}
	only := func(want string) {
		t.Helper()
		for _, kind := range []string{"deployment", "daemonset", "job", "cronjob"} {
			if exists(kind) != (kind == want) {
				t.Fatalf("after switching to %s: %s exists=%v", want, kind, exists(kind))
			}
		}
	}
	apply := func() {
		t.Helper()
		if _, err := ensureRuntime(ctx, kube, "ns", spec, "", false, "", RuntimePolicy{}); err != nil {
			t.Fatal(err)
		}
	}

	apply()
	only("deployment")

	spec.KubernetesOptions = &flowpipev1.KubernetesOptions{StreamingWorkloadKind: flowpipev1.StreamingWorkloadKind_STREAMING_WORKLOAD_KIND_DAEMONSET}
	apply()
	only("daemonset")

	spec.Execution.Mode = flowpipev1.ExecutionMode_EXECUTION_MODE_JOB
	apply()
	only("job")

	spec.KubernetesOptions.Cron = &flowpipev1.KubernetesCronOptions{Schedule: "* * * * *"}
	apply()
	only("cronjob")

	spec.Execution.Mode = flowpipev1.ExecutionMode_EXECUTION_MODE_STREAMING
	spec.KubernetesOptions = nil
	apply()
	only("deployment")

	// A failing lookup of a stale kind is reported.
	kube.PrependReactor("get", "cronjobs", failOn("get", "cronjobs"))
	if _, err := ensureRuntime(ctx, kube, "ns", spec, "", false, "", RuntimePolicy{}); err == nil {
		t.Fatal("expected stale workload delete error")
	}
}

func TestApplyCronJobOptionsAndUpdate(t *testing.T) {
	ctx := context.Background()
	kube := fake.NewSimpleClientset()
	image := "runtime:v1"
	tz := "UTC"
	suspend := true
	deadline := int64(30)
	okLimit, failLimit := int32(2), int32(1)
	spec := &flowpipev1.FlowSpec{
		Name:       "cron",
		Kubernetes: &flowpipev1.KubernetesSettings{Image: &image},
		Execution:  &flowpipev1.Execution{Mode: flowpipev1.ExecutionMode_EXECUTION_MODE_JOB},
		KubernetesOptions: &flowpipev1.KubernetesOptions{Cron: &flowpipev1.KubernetesCronOptions{
			Schedule:                   "*/5 * * * *",
			TimeZone:                   &tz,
			Suspend:                    &suspend,
			StartingDeadlineSeconds:    &deadline,
			SuccessfulJobsHistoryLimit: &okLimit,
			FailedJobsHistoryLimit:     &failLimit,
			ConcurrencyPolicy:          flowpipev1.CronConcurrencyPolicy_CRON_CONCURRENCY_POLICY_FORBID,
		}},
	}

	if _, err := ensureRuntime(ctx, kube, "ns", spec, "", false, "", RuntimePolicy{}); err != nil {
		t.Fatal(err)
	}
	cj, err := kube.BatchV1().CronJobs("ns").Get(ctx, "cron", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	s := cj.Spec
	if *s.TimeZone != tz || !*s.Suspend || *s.StartingDeadlineSeconds != deadline ||
		*s.SuccessfulJobsHistoryLimit != okLimit || *s.FailedJobsHistoryLimit != failLimit ||
		s.ConcurrencyPolicy != "Forbid" {
		t.Fatalf("cron options not applied: %+v", s)
	}

	spec.KubernetesOptions.Cron.Schedule = "0 * * * *"
	if _, err := ensureRuntime(ctx, kube, "ns", spec, "", false, "", RuntimePolicy{}); err != nil {
		t.Fatal(err)
	}
	cj, _ = kube.BatchV1().CronJobs("ns").Get(ctx, "cron", metav1.GetOptions{})
	if cj.Spec.Schedule != "0 * * * *" {
		t.Fatalf("cronjob schedule not updated: %q", cj.Spec.Schedule)
	}
}

func TestCronConcurrencyPolicyFromSpec(t *testing.T) {
	cases := map[flowpipev1.CronConcurrencyPolicy]string{
		flowpipev1.CronConcurrencyPolicy_CRON_CONCURRENCY_POLICY_FORBID:      "Forbid",
		flowpipev1.CronConcurrencyPolicy_CRON_CONCURRENCY_POLICY_REPLACE:     "Replace",
		flowpipev1.CronConcurrencyPolicy_CRON_CONCURRENCY_POLICY_ALLOW:       "Allow",
		flowpipev1.CronConcurrencyPolicy_CRON_CONCURRENCY_POLICY_UNSPECIFIED: "Allow",
	}
	for in, want := range cases {
		if got := string(cronConcurrencyPolicyFromSpec(in)); got != want {
			t.Fatalf("%v: got %q want %q", in, got, want)
		}
	}
}

func TestApplyKubernetesOptionsEdgeCases(t *testing.T) {
	applyKubernetesOptions(nil, &flowpipev1.KubernetesOptions{}, RuntimePolicy{}) // no panic

	tmpl := runtimePodTemplate(podTemplateParams{flowName: "f", configMapName: "cm", image: "img", configChecksum: "sum"})
	tmpl.Labels = nil
	tmpl.Annotations = nil
	applyKubernetesOptions(&tmpl, &flowpipev1.KubernetesOptions{
		PodLabels:        map[string]string{flowLabelKey: "spoofed", "team": "data"},
		PodAnnotations:   map[string]string{runtimeConfigHashKey: "spoofed", "note": "x"},
		ImagePullSecrets: []string{"", "regcred"},
	}, RuntimePolicy{AllowedImagePullSecrets: []string{"regcred"}})
	if _, ok := tmpl.Labels[flowLabelKey]; ok || tmpl.Labels["team"] != "data" {
		t.Fatalf("labels: %v", tmpl.Labels)
	}
	if _, ok := tmpl.Annotations[runtimeConfigHashKey]; ok || tmpl.Annotations["note"] != "x" {
		t.Fatalf("annotations: %v", tmpl.Annotations)
	}
	if len(tmpl.Spec.ImagePullSecrets) != 1 || tmpl.Spec.ImagePullSecrets[0].Name != "regcred" {
		t.Fatalf("pull secrets: %v", tmpl.Spec.ImagePullSecrets)
	}
}

func TestApplyResourceIntentEdgeCases(t *testing.T) {
	applyResourceIntent(nil, &flowpipev1.Resources{}) // no panic

	profile := "large"
	tmpl := runtimePodTemplate(podTemplateParams{flowName: "f", configMapName: "cm", image: "img", configChecksum: "sum"})
	tmpl.Annotations = nil
	applyResourceIntent(&tmpl, &flowpipev1.Resources{Profile: &profile})
	if tmpl.Annotations[resourceProfileKey] != "large" {
		t.Fatalf("profile annotation: %v", tmpl.Annotations)
	}
	if tmpl.Spec.Containers[0].Resources.Requests != nil {
		t.Fatal("no cpu/memory intent must not set requests")
	}

	cpu := uint32(2)
	empty := runtimePodTemplate(podTemplateParams{flowName: "f", configMapName: "cm", image: "img", configChecksum: "sum"})
	empty.Spec.Containers = nil
	applyResourceIntent(&empty, &flowpipev1.Resources{CpuCores: &cpu}) // no containers: no panic
	if empty.Spec.Containers != nil {
		t.Fatal("containers must stay empty")
	}
}
