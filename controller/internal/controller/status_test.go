package controller

import (
	"context"
	"strings"
	"testing"
	"time"

	flowpipev1 "github.com/hurdad/flow-pipe/gen/go/flowpipe/v1"
	"go.opentelemetry.io/otel"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/tools/cache"

	"github.com/hurdad/flow-pipe/controller/internal/store"
)

// ownedObjects returns one of every object kind a flow owns, labelled as
// the flow's.
func ownedObjects(ns, flow string) []runtime.Object {
	meta := func(name string) metav1.ObjectMeta {
		return metav1.ObjectMeta{Name: name, Namespace: ns, Labels: map[string]string{flowLabelKey: flow}}
	}
	return []runtime.Object{
		&appsv1.Deployment{ObjectMeta: meta(flow + "-runtime")},
		&appsv1.DaemonSet{ObjectMeta: meta(flow + "-runtime")},
		&batchv1.Job{ObjectMeta: meta(flow)},
		&batchv1.CronJob{ObjectMeta: meta(flow)},
		&corev1.ConfigMap{ObjectMeta: meta(flow + "-config")},
	}
}

func waitingPod(name, reason string, started time.Time) *corev1.Pod {
	start := metav1.NewTime(started)
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "ns", Labels: map[string]string{flowLabelKey: "f"},
			CreationTimestamp: start},
		Status: corev1.PodStatus{
			StartTime: &start,
			ContainerStatuses: []corev1.ContainerStatus{{
				Name:  "runtime",
				Image: "runtime:bad",
				State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: reason, Message: "details " + reason}},
				LastTerminationState: corev1.ContainerState{
					Terminated: &corev1.ContainerStateTerminated{ExitCode: 3, Reason: "Error"},
				},
			}},
		},
	}
}

func ownedBy(p *corev1.Pod, kind, name string) *corev1.Pod {
	p.OwnerReferences = []metav1.OwnerReference{{Kind: kind, Name: name}}
	return p
}

func rolledOutDeployment(name string, replicas int32) *appsv1.Deployment {
	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: name, Generation: 2},
		Spec:       appsv1.DeploymentSpec{Replicas: &replicas},
		Status: appsv1.DeploymentStatus{ObservedGeneration: 2, Replicas: replicas, UpdatedReplicas: replicas,
			AvailableReplicas: replicas},
	}
}

func TestObserveDeployment(t *testing.T) {
	now := time.Now()
	grace := time.Minute

	got := observeDeployment(rolledOutDeployment("f-runtime", 3), nil, grace, now)
	if got.state != flowpipev1.FlowState_FLOW_STATE_RUNNING || got.message != "deployment f-runtime is available (3/3 replicas)" {
		t.Fatalf("rolled out: %+v", got)
	}

	// Rollout of the new generation not yet observed.
	d := rolledOutDeployment("f-runtime", 1)
	d.Generation = 3
	if got := observeDeployment(d, nil, grace, now); got.state != flowpipev1.FlowState_FLOW_STATE_DEPLOYING || got.recheck != 0 {
		t.Fatalf("unobserved: %+v", got)
	}

	// Failing pod within the grace: DEPLOYING, look again when it ends.
	d.Spec.Replicas = nil // defaults to 1
	pod := waitingPod("f-runtime-abc", "CrashLoopBackOff", now.Add(-20*time.Second))
	got = observeDeployment(d, []*corev1.Pod{pod}, grace, now)
	if got.state != flowpipev1.FlowState_FLOW_STATE_DEPLOYING || got.recheck <= 0 || got.recheck > 40*time.Second {
		t.Fatalf("within grace: %+v", got)
	}

	// Beyond the grace: FAILED with the reason.
	got = observeDeployment(d, []*corev1.Pod{pod}, grace, now.Add(time.Minute))
	if got.state != flowpipev1.FlowState_FLOW_STATE_FAILED ||
		got.message != "pod f-runtime-abc: container runtime is crash-looping (last exit code 3, Error)" {
		t.Fatalf("crash loop: %+v", got)
	}

	// Progress deadline exceeded.
	d.Status.Conditions = []appsv1.DeploymentCondition{{Type: appsv1.DeploymentProgressing, Status: corev1.ConditionFalse,
		Reason: "ProgressDeadlineExceeded", Message: strings.Repeat("x", 400)}}
	got = observeDeployment(d, nil, grace, now)
	if got.state != flowpipev1.FlowState_FLOW_STATE_FAILED || !strings.Contains(got.message, "progress deadline") ||
		!strings.HasSuffix(got.message, "...") {
		t.Fatalf("deadline: %+v", got)
	}
}

func TestObserveDaemonSet(t *testing.T) {
	now := time.Now()
	ds := &appsv1.DaemonSet{ObjectMeta: metav1.ObjectMeta{Name: "d-runtime", Generation: 1},
		Status: appsv1.DaemonSetStatus{ObservedGeneration: 1}}
	if got := observeDaemonSet(ds, nil, 0, now); got.state != flowpipev1.FlowState_FLOW_STATE_PENDING {
		t.Fatalf("no nodes: %+v", got)
	}

	ds.Status = appsv1.DaemonSetStatus{ObservedGeneration: 1, DesiredNumberScheduled: 2, UpdatedNumberScheduled: 2, NumberAvailable: 2}
	if got := observeDaemonSet(ds, nil, 0, now); got.state != flowpipev1.FlowState_FLOW_STATE_RUNNING ||
		got.message != "daemonset d-runtime is available on 2 nodes" {
		t.Fatalf("available: %+v", got)
	}

	ds.Status.NumberAvailable = 1
	if got := observeDaemonSet(ds, nil, 0, now); got.state != flowpipev1.FlowState_FLOW_STATE_DEPLOYING {
		t.Fatalf("rolling: %+v", got)
	}
	pod := waitingPod("d-runtime-x", "CreateContainerConfigError", now.Add(-time.Hour))
	if got := observeDaemonSet(ds, []*corev1.Pod{pod}, time.Minute, now); got.state != flowpipev1.FlowState_FLOW_STATE_FAILED ||
		got.message != "pod d-runtime-x: container runtime: CreateContainerConfigError: details CreateContainerConfigError" {
		t.Fatalf("config error: %+v", got)
	}
}

func TestObserveJob(t *testing.T) {
	now := time.Now()
	job := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: "j"}}

	if got := observeJob(job, nil, time.Minute, now); got.state != flowpipev1.FlowState_FLOW_STATE_DEPLOYING {
		t.Fatalf("starting: %+v", got)
	}
	ready := int32(1)
	job.Status.Ready = &ready
	if got := observeJob(job, nil, time.Minute, now); got.state != flowpipev1.FlowState_FLOW_STATE_RUNNING {
		t.Fatalf("running: %+v", got)
	}

	// Image pull failures: the message does not depend on which of the two
	// alternating reasons the pod currently shows.
	pull := observeJob(job, []*corev1.Pod{waitingPod("j-1", "ErrImagePull", now.Add(-time.Hour))}, time.Minute, now)
	backoff := observeJob(job, []*corev1.Pod{waitingPod("j-1", "ImagePullBackOff", now.Add(-time.Hour))}, time.Minute, now)
	if pull.state != flowpipev1.FlowState_FLOW_STATE_FAILED || pull.message != backoff.message ||
		pull.message != `pod j-1: container runtime cannot pull image "runtime:bad"` {
		t.Fatalf("image pull: %+v / %+v", pull, backoff)
	}

	job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobFailed, Status: corev1.ConditionTrue,
		Reason: "BackoffLimitExceeded", Message: "Job has reached the specified backoff limit"}}
	if got := observeJob(job, nil, 0, now); got.state != flowpipev1.FlowState_FLOW_STATE_FAILED ||
		got.message != "job j failed: BackoffLimitExceeded: Job has reached the specified backoff limit" {
		t.Fatalf("failed: %+v", got)
	}

	job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}
	if got := observeJob(job, nil, 0, now); got.state != flowpipev1.FlowState_FLOW_STATE_SUCCEEDED {
		t.Fatalf("complete: %+v", got)
	}
}

func TestObserveCronJob(t *testing.T) {
	now := time.Now()
	cj := &batchv1.CronJob{ObjectMeta: metav1.ObjectMeta{Name: "c", UID: "cj-uid"}, Spec: batchv1.CronJobSpec{Schedule: "*/5 * * * *"}}

	if got := observeCronJob(cj, nil, nil, 0, now); got.state != flowpipev1.FlowState_FLOW_STATE_RUNNING ||
		got.message != "cronjob c is scheduled (*/5 * * * *)" {
		t.Fatalf("scheduled: %+v", got)
	}
	suspend := true
	cj.Spec.Suspend = &suspend
	if got := observeCronJob(cj, nil, nil, 0, now); got.message != "cronjob c is suspended" {
		t.Fatalf("suspended: %+v", got)
	}
	cj.Spec.Suspend = nil

	run := func(name string, age time.Duration, cond batchv1.JobConditionType) *batchv1.Job {
		j := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: name, CreationTimestamp: metav1.NewTime(now.Add(-age)),
			OwnerReferences: []metav1.OwnerReference{{Kind: "CronJob", Name: "c", UID: "cj-uid"}}}}
		if cond != "" {
			j.Status.Conditions = []batchv1.JobCondition{{Type: cond, Status: corev1.ConditionTrue, Reason: "R", Message: "M"}}
		}
		return j
	}
	unrelated := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: "other", CreationTimestamp: metav1.NewTime(now)}}

	// The latest run failed: FAILED.
	jobs := []*batchv1.Job{run("c-1", 2*time.Hour, batchv1.JobComplete), run("c-2", time.Hour, batchv1.JobFailed), unrelated}
	if got := observeCronJob(cj, jobs, nil, 0, now); got.state != flowpipev1.FlowState_FLOW_STATE_FAILED ||
		got.message != "cronjob c: the last scheduled run failed (R: M); later runs remain scheduled" {
		t.Fatalf("last failed: %+v", got)
	}

	// A later successful run clears it.
	jobs = append(jobs, run("c-3", time.Minute, batchv1.JobComplete))
	if got := observeCronJob(cj, jobs, nil, 0, now); got.state != flowpipev1.FlowState_FLOW_STATE_RUNNING {
		t.Fatalf("recovered: %+v", got)
	}

	// The current run's pod is failing beyond the grace; ties on creation
	// time are broken by name.
	same := now.Add(-time.Second)
	a, b := run("c-4a", 0, ""), run("c-4b", 0, "")
	a.CreationTimestamp, b.CreationTimestamp = metav1.NewTime(same), metav1.NewTime(same)
	jobs = append(jobs, a, b)
	pods := []*corev1.Pod{ownedBy(waitingPod("c-4b-x", "CrashLoopBackOff", now.Add(-time.Hour)), "Job", "c-4b")}
	if got := observeCronJob(cj, jobs, pods, time.Minute, now); got.state != flowpipev1.FlowState_FLOW_STATE_FAILED ||
		!strings.HasPrefix(got.message, "cronjob c: the current scheduled run is failing: pod c-4b-x") {
		t.Fatalf("current run failing: %+v", got)
	}
	// Within the grace: still RUNNING, with a recheck.
	pods = []*corev1.Pod{ownedBy(waitingPod("c-4b-x", "CrashLoopBackOff", now), "Job", "c-4b")}
	if got := observeCronJob(cj, jobs, pods, time.Minute, now); got.state != flowpipev1.FlowState_FLOW_STATE_RUNNING || got.recheck <= 0 {
		t.Fatalf("current run within grace: %+v", got)
	}
}

func TestPodFailureSkipsHealthyAndDeletingPods(t *testing.T) {
	now := time.Now()
	deleting := waitingPod("a", "CrashLoopBackOff", now.Add(-time.Hour))
	deleting.DeletionTimestamp = &metav1.Time{Time: now}
	healthy := waitingPod("b", "ContainerCreating", now.Add(-time.Hour))
	noStart := waitingPod("c", "InvalidImageName", now.Add(-time.Hour))
	noStart.Status.StartTime = nil
	noStart.Status.InitContainerStatuses, noStart.Status.ContainerStatuses = noStart.Status.ContainerStatuses, nil

	msg, recheck := podFailure([]*corev1.Pod{noStart, healthy, deleting}, time.Minute, now)
	if msg != "pod c: container runtime: InvalidImageName: details InvalidImageName" || recheck != 0 {
		t.Fatalf("got %q %v", msg, recheck)
	}
	if msg, _ := podFailure([]*corev1.Pod{healthy, deleting}, time.Minute, now); msg != "" {
		t.Fatalf("healthy/deleting pods must not fail the flow: %q", msg)
	}
	// Two pods within the grace: recheck at the earliest end.
	p1 := waitingPod("p1", "CrashLoopBackOff", now.Add(-50*time.Second))
	p2 := waitingPod("p2", "CrashLoopBackOff", now.Add(-10*time.Second))
	if _, recheck := podFailure([]*corev1.Pod{p2, p1}, time.Minute, now); recheck != 10*time.Second {
		t.Fatalf("recheck: %v", recheck)
	}
	// CrashLoopBackOff without a recorded termination.
	p3 := waitingPod("p3", "CrashLoopBackOff", now.Add(-time.Hour))
	p3.Status.ContainerStatuses[0].LastTerminationState = corev1.ContainerState{}
	if msg, _ := podFailure([]*corev1.Pod{p3}, time.Minute, now); msg != "pod p3: container runtime is crash-looping" {
		t.Fatalf("got %q", msg)
	}
}

func TestObserveUnknownObjectAndListErrors(t *testing.T) {
	c := newTestController(newFakeStore(), NewMemoryQueue(), fake.NewSimpleClientset(), 1)
	got, err := c.observe(context.Background(), "f", runtimeResult{kind: kindDeployment, name: "f-runtime"})
	if err != nil || got.state != flowpipev1.FlowState_FLOW_STATE_DEPLOYING || got.message != "deployment f-runtime applied" {
		t.Fatalf("unknown object: %+v %v", got, err)
	}

	kube := fake.NewSimpleClientset()
	kube.PrependReactor("list", "pods", failOn("list", "pods"))
	kube.PrependReactor("list", "jobs", failOn("list", "jobs"))
	c = newTestController(newFakeStore(), NewMemoryQueue(), kube, 1)
	for _, obj := range []any{&appsv1.Deployment{}, &appsv1.DaemonSet{}, &batchv1.Job{}, &batchv1.CronJob{}} {
		if _, err := c.observe(context.Background(), "f", runtimeResult{object: obj}); err == nil {
			t.Fatalf("%T: expected list error", obj)
		}
	}
	// CronJob: jobs listed fine, pods fail.
	kube = fake.NewSimpleClientset()
	kube.PrependReactor("list", "pods", failOn("list", "pods"))
	c = newTestController(newFakeStore(), NewMemoryQueue(), kube, 1)
	if _, err := c.observe(context.Background(), "f", runtimeResult{object: &batchv1.CronJob{}}); err == nil {
		t.Fatal("cronjob: expected pod list error")
	}

	// Reconcile surfaces the observation error.
	st := newFakeStore()
	st.active["f"] = []activeResult{{spec: streamingSpec("f"), version: 1}}
	kube = fake.NewSimpleClientset()
	kube.PrependReactor("list", "pods", failOn("list", "pods"))
	c = newTestController(st, NewMemoryQueue(), kube, 1)
	if err := c.reconcile(context.Background(), "f"); err == nil {
		t.Fatal("reconcile: expected observation error")
	}
}

// Status is only written when it changes.
func TestReconcileWritesStatusOnlyOnChange(t *testing.T) {
	ctx := context.Background()
	st := newFakeStore()
	st.active["f"] = []activeResult{{spec: streamingSpec("f"), version: 1}}
	kube := fake.NewSimpleClientset()
	c := newTestController(st, NewMemoryQueue(), kube, 1)

	for i := 0; i < 3; i++ {
		if err := c.reconcile(ctx, "f"); err != nil {
			t.Fatal(err)
		}
	}
	if n := st.writeCount(); n != 1 {
		t.Fatalf("unchanged status must be written once, got %d writes", n)
	}
	if st.status("f").GetLastUpdated() == nil {
		t.Fatal("written status must carry a timestamp")
	}

	// The deployment becomes available: one more write.
	d, _ := kube.AppsV1().Deployments("ns").Get(ctx, "f-runtime", metav1.GetOptions{})
	d.Status = appsv1.DeploymentStatus{Replicas: 1, UpdatedReplicas: 1, AvailableReplicas: 1}
	if _, err := kube.AppsV1().Deployments("ns").UpdateStatus(ctx, d, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := c.reconcile(ctx, "f"); err != nil {
		t.Fatal(err)
	}
	if n := st.writeCount(); n != 2 || st.status("f").GetState() != flowpipev1.FlowState_FLOW_STATE_RUNNING {
		t.Fatalf("writes=%d status=%v", n, st.status("f"))
	}

	// A failing status read falls back to writing.
	st.getStatusErr = context.DeadlineExceeded
	if err := c.reconcile(ctx, "f"); err != nil {
		t.Fatal(err)
	}
	if n := st.writeCount(); n != 3 {
		t.Fatalf("status read error must fall back to a write, got %d writes", n)
	}
}

// End to end through Run: informer events on the workload and its pods
// drive the flow status, and the per-state gauge follows.
func TestRunTracksWorkloadStatusThroughInformers(t *testing.T) {
	prev := otel.GetMeterProvider()
	reader := sdkmetric.NewManualReader()
	otel.SetMeterProvider(sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)))
	t.Cleanup(func() { otel.SetMeterProvider(prev) })

	ctx := context.Background()
	st := newFakeStore()
	st.flows = []*flowpipev1.Flow{{Name: "f"}}
	st.active["f"] = []activeResult{{spec: streamingSpec("f"), version: 1}}
	kube := fake.NewSimpleClientset()
	c := newTestController(st, NewMemoryQueue(), kube, 1, WithPodFailureGrace(time.Hour))

	runCtx, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- c.Run(runCtx) }()
	defer func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("Run: %v", err)
		}
		if c.runtimeCache.Load() != nil {
			t.Error("runtime cache must be cleared when Run returns")
		}
	}()

	state := func() flowpipev1.FlowState { return st.status("f").GetState() }
	waitFor(t, "DEPLOYING", func() bool { return state() == flowpipev1.FlowState_FLOW_STATE_DEPLOYING })
	waitFor(t, "informer cache", func() bool { return c.runtimeCache.Load() != nil })

	// The Deployment rolls out: the informer enqueues the flow.
	d, err := kube.AppsV1().Deployments("ns").Get(ctx, "f-runtime", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	d.Status = appsv1.DeploymentStatus{Replicas: 1, UpdatedReplicas: 1, AvailableReplicas: 1}
	if _, err := kube.AppsV1().Deployments("ns").UpdateStatus(ctx, d, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "RUNNING", func() bool { return state() == flowpipev1.FlowState_FLOW_STATE_RUNNING })

	gauge := func(want string) int64 {
		var rm metricdata.ResourceMetrics
		if err := reader.Collect(ctx, &rm); err != nil {
			t.Fatal(err)
		}
		for _, sm := range rm.ScopeMetrics {
			for _, m := range sm.Metrics {
				if m.Name != "flow_controller_flows" {
					continue
				}
				for _, dp := range m.Data.(metricdata.Gauge[int64]).DataPoints {
					if v, _ := dp.Attributes.Value("state"); v.AsString() == want {
						return dp.Value
					}
				}
			}
		}
		return -1
	}
	if got := gauge("FLOW_STATE_RUNNING"); got != 1 {
		t.Fatalf("running gauge: %d", got)
	}
	if got := gauge("FLOW_STATE_FAILED"); got != 0 {
		t.Fatalf("failed gauge: %d", got)
	}

	// It loses availability and a pod crash-loops (past the grace): FAILED,
	// read from the informer cache.
	d, _ = kube.AppsV1().Deployments("ns").Get(ctx, "f-runtime", metav1.GetOptions{})
	d.Status.AvailableReplicas = 0
	if _, err := kube.AppsV1().Deployments("ns").UpdateStatus(ctx, d, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := kube.CoreV1().Pods("ns").Create(ctx, waitingPod("f-runtime-1", "CrashLoopBackOff", time.Now().Add(-2*time.Hour)),
		metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "FAILED", func() bool { return state() == flowpipev1.FlowState_FLOW_STATE_FAILED })
	if msg := st.status("f").GetMessage(); !strings.Contains(msg, "crash-looping") {
		t.Fatalf("message: %q", msg)
	}

	// The flow is deleted: its objects go and it leaves the gauge.
	st.mu.Lock()
	st.active["f"] = nil
	st.mu.Unlock()
	st.watch.ch <- store.WatchEvent{Type: store.WatchDeleted, Flow: &flowpipev1.Flow{Name: "f"}}
	waitFor(t, "deployment deleted", func() bool {
		_, err := kube.AppsV1().Deployments("ns").Get(ctx, "f-runtime", metav1.GetOptions{})
		return err != nil
	})
	waitFor(t, "gauge cleared", func() bool { return gauge("FLOW_STATE_FAILED") == 0 })
}

// A failing pod still within the grace is looked at again when it ends,
// without another event.
func TestWorkerRequeuesAfterPodFailureGrace(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	st := newFakeStore()
	st.active["f"] = []activeResult{{spec: streamingSpec("f"), version: 1}}
	kube := fake.NewSimpleClientset(waitingPod("f-runtime-1", "ImagePullBackOff", time.Now()))
	q := NewMemoryQueue()
	c := newTestController(st, q, kube, 1, WithPodFailureGrace(300*time.Millisecond))

	q.Add("f")
	go c.worker(ctx, q)
	waitFor(t, "FAILED after the grace", func() bool {
		return st.status("f").GetState() == flowpipev1.FlowState_FLOW_STATE_FAILED
	})
	if st.calls("f") < 2 {
		t.Fatalf("expected a requeued reconcile, got %d", st.calls("f"))
	}
}

func TestStatusRelevantChange(t *testing.T) {
	base := func() *appsv1.Deployment {
		return &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "d", ResourceVersion: "1", Generation: 1,
			Labels: map[string]string{flowLabelKey: "f"}}}
	}
	changed := func(mut func(*appsv1.Deployment)) bool {
		n := base()
		n.ResourceVersion = "2"
		mut(n)
		return statusRelevantChange(base(), n)
	}

	if statusRelevantChange(base(), base()) {
		t.Fatal("resync (same resourceVersion) is not a change")
	}
	if changed(func(d *appsv1.Deployment) {
		d.ManagedFields = []metav1.ManagedFieldsEntry{{Manager: "flow-controller"}}
	}) {
		t.Fatal("metadata-only update must be ignored")
	}
	for name, mut := range map[string]func(*appsv1.Deployment){
		"generation": func(d *appsv1.Deployment) { d.Generation = 2 },
		"status":     func(d *appsv1.Deployment) { d.Status.AvailableReplicas = 1 },
		"labels":     func(d *appsv1.Deployment) { d.Labels = nil },
		"deletion":   func(d *appsv1.Deployment) { d.DeletionTimestamp = &metav1.Time{} },
	} {
		if !changed(mut) {
			t.Fatalf("%s change must enqueue", name)
		}
	}

	// Every watched kind compares its status.
	rv := func(v string) metav1.ObjectMeta { return metav1.ObjectMeta{ResourceVersion: v} }
	pairs := [][2]any{
		{&appsv1.DaemonSet{ObjectMeta: rv("1")}, &appsv1.DaemonSet{ObjectMeta: rv("2"), Status: appsv1.DaemonSetStatus{NumberReady: 1}}},
		{&batchv1.Job{ObjectMeta: rv("1")}, &batchv1.Job{ObjectMeta: rv("2"), Status: batchv1.JobStatus{Active: 1}}},
		{&batchv1.CronJob{ObjectMeta: rv("1")}, &batchv1.CronJob{ObjectMeta: rv("2"), Status: batchv1.CronJobStatus{LastScheduleTime: &metav1.Time{}}}},
		{&corev1.Pod{ObjectMeta: rv("1")}, &corev1.Pod{ObjectMeta: rv("2"), Status: corev1.PodStatus{Phase: corev1.PodRunning}}},
		{&corev1.ConfigMap{ObjectMeta: rv("1")}, &corev1.ConfigMap{ObjectMeta: rv("2")}}, // unknown kind: enqueue
	}
	for _, p := range pairs {
		if !statusRelevantChange(p[0], p[1]) {
			t.Fatalf("%T status change must enqueue", p[0])
		}
	}
	if !statusRelevantChange("not an object", "x") {
		t.Fatal("non-object updates are passed through")
	}
}

func TestEnqueueOwner(t *testing.T) {
	q := NewMemoryQueue()
	c := newTestController(newFakeStore(), q, fake.NewSimpleClientset(), 1)
	c.enqueueOwner(context.Background(), q, "not an object")
	c.enqueueOwner(context.Background(), q, &corev1.Pod{})
	if q.Len() != 0 {
		t.Fatal("unlabelled objects must not enqueue")
	}
	c.enqueueOwner(context.Background(), q, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{flowLabelKey: "f"}}})
	if key, _, ok := q.Get(); !ok || key != "f" {
		t.Fatalf("got %q %v", key, ok)
	}

	// Without a Kubernetes client there are no informers.
	c.kube = nil
	c.startRuntimeInformers(context.Background(), q)()
}

// Informers that never sync (e.g. missing RBAC) leave reads on the API and
// still stop cleanly.
func TestRuntimeInformersWithoutSync(t *testing.T) {
	kube := fake.NewSimpleClientset()
	kube.PrependReactor("list", "pods", failOn("list", "pods"))
	q := NewMemoryQueue()
	c := newTestController(newFakeStore(), q, kube, 1)
	ctx, cancel := context.WithCancel(context.Background())
	wait := c.startRuntimeInformers(ctx, q)
	time.Sleep(100 * time.Millisecond)
	if c.runtimeCache.Load() != nil {
		t.Fatal("cache must not be used before it synced")
	}
	cancel()
	wait()
}

// The handler enqueues on add, relevant updates and deletes, including
// deletes delivered as tombstones.
func TestRuntimeEventHandler(t *testing.T) {
	q := NewMemoryQueue()
	c := newTestController(newFakeStore(), q, fake.NewSimpleClientset(), 1)
	h := c.runtimeEventHandler(context.Background(), q)
	pod := func(flow, rv string) *corev1.Pod {
		return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{ResourceVersion: rv, Labels: map[string]string{flowLabelKey: flow}}}
	}
	next := func(want string) {
		t.Helper()
		key, _, ok := q.Get()
		if !ok || key != want {
			t.Fatalf("got %q %v, want %q", key, ok, want)
		}
		q.Forget(key)
	}

	h.OnAdd(pod("a", "1"), true)
	next("a")
	h.OnUpdate(pod("b", "1"), pod("b", "1")) // resync: ignored
	if q.Len() != 0 {
		t.Fatal("resync must not enqueue")
	}
	changed := pod("b", "2")
	changed.Status.Phase = corev1.PodFailed
	h.OnUpdate(pod("b", "1"), changed)
	next("b")
	h.OnDelete(pod("c", "3"))
	next("c")
	h.OnDelete(cache.DeletedFinalStateUnknown{Obj: pod("d", "4")})
	next("d")
}

func TestMemoryQueueAddAfter(t *testing.T) {
	q := NewMemoryQueue()
	q.AddAfter("x", 20*time.Millisecond)
	start := time.Now()
	key, lag, ok := q.Get()
	if !ok || key != "x" || time.Since(start) < 15*time.Millisecond {
		t.Fatalf("got %q ok=%v after %v", key, ok, time.Since(start))
	}
	if lag > time.Second {
		t.Fatalf("lag must be measured from when the item became due: %v", lag)
	}
	q.Forget("x")
	q.Shutdown()
}
