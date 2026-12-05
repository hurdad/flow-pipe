package controller

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	flowpipev1 "github.com/hurdad/flow-pipe/gen/go/flowpipe/v1"
	"go.opentelemetry.io/otel"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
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
}

func (w *fakeWatch) Events() <-chan store.WatchEvent { return w.ch }
func (w *fakeWatch) Stop()                           { w.once.Do(func() { close(w.stopped) }) }

type fakeStore struct {
	mu        sync.Mutex
	flows     []*flowpipev1.Flow
	listErr   error
	active    map[string][]activeResult // consumed in order; last one repeats
	getCalls  map[string]int
	statusErr error
	statuses  map[string]*flowpipev1.FlowStatus
	watch     *fakeWatch
	notify    chan string // receives the flow name after every GetActiveFlow
}

func newFakeStore() *fakeStore {
	return &fakeStore{
		active:   map[string][]activeResult{},
		getCalls: map[string]int{},
		statuses: map[string]*flowpipev1.FlowStatus{},
		watch:    &fakeWatch{ch: make(chan store.WatchEvent, 16), stopped: make(chan struct{})},
		notify:   make(chan string, 64),
	}
}

func (s *fakeStore) ListFlows(context.Context) ([]*flowpipev1.Flow, error) {
	return s.flows, s.listErr
}

func (s *fakeStore) WatchFlows(context.Context) store.WatchStream { return s.watch }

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
	return nil
}

func (s *fakeStore) Close() error { return nil }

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

func newTestController(st store.Store, q WorkQueue, kube *fake.Clientset, workers int) *Controller {
	return New(st, q, "test", observability.Logger{}, kube, "ns", true, "collector:4317", workers)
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
	go ctrl.worker(ctx)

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
	go func() { ctrl.worker(ctx); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("worker did not exit on context cancel")
	}
}

func TestRunWatchStopsWhenStreamCloses(t *testing.T) {
	st := newFakeStore()
	ctrl := newTestController(st, NewMemoryQueue(), fake.NewSimpleClientset(), 1)
	close(st.watch.ch)

	done := make(chan struct{})
	go func() { ctrl.runWatch(context.Background()); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("runWatch did not return when the stream closed")
	}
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
		kube.PrependReactor("delete", "deployments", func(k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, errors.New("api unavailable")
		})
		c := newTestController(newFakeStore(), NewMemoryQueue(), kube, 1)
		if err := c.reconcile(ctx, "gone"); err == nil {
			t.Fatal("expected delete error")
		}
	})

	t.Run("ensure runtime", func(t *testing.T) {
		st := newFakeStore()
		st.active["noimage"] = []activeResult{{spec: &flowpipev1.FlowSpec{Name: "noimage"}, version: 1}}
		c := newTestController(st, NewMemoryQueue(), fake.NewSimpleClientset(), 1)
		if err := c.reconcile(ctx, "noimage"); err == nil {
			t.Fatal("expected missing image error")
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
		if _, err := ensureRuntime(ctx, kube, "ns", spec, "", false, ""); err != nil {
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
	kube = fake.NewSimpleClientset()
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
				_, err = ensureRuntime(ctx, nil, "ns", tc.spec, "", false, "")
			} else {
				_, err = ensureRuntime(ctx, client, "ns", tc.spec, "", false, "")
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
	if name, err := ensureRuntime(ctx, kube, "ns", spec, "", false, ""); err != nil || name != "nomode-runtime" {
		t.Fatalf("nil execution: %q %v", name, err)
	}

	// Unspecified mode: default branch, still a Deployment.
	spec = streamingSpec("unspecified")
	spec.Execution.Mode = flowpipev1.ExecutionMode_EXECUTION_MODE_UNSPECIFIED
	if name, err := ensureRuntime(ctx, kube, "ns", spec, "", false, ""); err != nil || name != "unspecified-runtime" {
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
			if _, err := ensureRuntime(ctx, kube, "ns", tc.spec, "", false, ""); err == nil {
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

	if _, err := ensureRuntime(ctx, kube, "ns", spec, "", false, ""); err != nil {
		t.Fatal(err)
	}
	newImage := "runtime:v2"
	spec.Kubernetes.Image = &newImage
	if _, err := ensureRuntime(ctx, kube, "ns", spec, "", false, ""); err != nil {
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

func TestApplyJobLeavesExistingJobAlone(t *testing.T) {
	ctx := context.Background()
	kube := fake.NewSimpleClientset()
	image := "runtime:v1"
	spec := &flowpipev1.FlowSpec{Name: "job", Kubernetes: &flowpipev1.KubernetesSettings{Image: &image},
		Execution: &flowpipev1.Execution{Mode: flowpipev1.ExecutionMode_EXECUTION_MODE_JOB}}

	if _, err := ensureRuntime(ctx, kube, "ns", spec, "", false, ""); err != nil {
		t.Fatal(err)
	}
	newImage := "runtime:v2"
	spec.Kubernetes.Image = &newImage
	if _, err := ensureRuntime(ctx, kube, "ns", spec, "", false, ""); err != nil {
		t.Fatal(err)
	}
	job, err := kube.BatchV1().Jobs("ns").Get(ctx, "job", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if got := job.Spec.Template.Spec.Containers[0].Image; got != image {
		t.Fatalf("jobs are immutable here; image changed to %q", got)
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

	if _, err := ensureRuntime(ctx, kube, "ns", spec, "", false, ""); err != nil {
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
	if _, err := ensureRuntime(ctx, kube, "ns", spec, "", false, ""); err != nil {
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
	applyKubernetesOptions(nil, &flowpipev1.KubernetesOptions{}) // no panic

	tmpl := runtimePodTemplate("f", "cm", "img", "", "sum", false, "", "", nil, nil, nil)
	tmpl.Labels = nil
	tmpl.Annotations = nil
	applyKubernetesOptions(&tmpl, &flowpipev1.KubernetesOptions{
		PodLabels:        map[string]string{flowLabelKey: "spoofed", "team": "data"},
		PodAnnotations:   map[string]string{runtimeConfigHashKey: "spoofed", "note": "x"},
		ImagePullSecrets: []string{"", "regcred"},
	})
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
	tmpl := runtimePodTemplate("f", "cm", "img", "", "sum", false, "", "", nil, nil, nil)
	tmpl.Annotations = nil
	applyResourceIntent(&tmpl, &flowpipev1.Resources{Profile: &profile})
	if tmpl.Annotations[resourceProfileKey] != "large" {
		t.Fatalf("profile annotation: %v", tmpl.Annotations)
	}
	if tmpl.Spec.Containers[0].Resources.Requests != nil {
		t.Fatal("no cpu/memory intent must not set requests")
	}

	cpu := uint32(2)
	empty := runtimePodTemplate("f", "cm", "img", "", "sum", false, "", "", nil, nil, nil)
	empty.Spec.Containers = nil
	applyResourceIntent(&empty, &flowpipev1.Resources{CpuCores: &cpu}) // no containers: no panic
	if empty.Spec.Containers != nil {
		t.Fatal("containers must stay empty")
	}
}
