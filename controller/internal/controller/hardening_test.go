package controller

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	flowpipev1 "github.com/hurdad/flow-pipe/gen/go/flowpipe/v1"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

func jobSpec(name, image string) *flowpipev1.FlowSpec {
	return &flowpipev1.FlowSpec{Name: name, Kubernetes: &flowpipev1.KubernetesSettings{Image: &image},
		Execution: &flowpipev1.Execution{Mode: flowpipev1.ExecutionMode_EXECUTION_MODE_JOB}}
}

func invalidOn(verb, resource string) k8stesting.ReactionFunc {
	return func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewInvalid(schema.GroupKind{Group: "apps", Kind: "Deployment"}, "x",
			field.ErrorList{field.Invalid(field.NewPath("spec"), "bad", verb+" "+resource+" rejected")})
	}
}

// ------------------------------------------------------------
// 2. terminal errors keep the previous version running
// ------------------------------------------------------------

func TestInvalidUpdateKeepsPreviousVersionRunning(t *testing.T) {
	ctx := context.Background()
	st := newFakeStore()
	kube := fake.NewSimpleClientset()
	c := newTestController(st, NewMemoryQueue(), kube, 1)

	v1 := streamingSpec("f")
	st.active["f"] = []activeResult{{spec: v1, version: 1}}
	if err := c.reconcile(ctx, "f"); err != nil {
		t.Fatal(err)
	}
	cm1, _ := kube.CoreV1().ConfigMaps("ns").Get(ctx, "f-config", metav1.GetOptions{})

	// Version 2 is refused by the API as invalid.
	v2 := streamingSpec("f")
	v2.Env = map[string]string{"NEW": "1"}
	st.mu.Lock()
	st.active["f"] = []activeResult{{spec: v2, version: 2}}
	st.mu.Unlock()
	kube.PrependReactor("update", "deployments", invalidOn("update", "deployments"))
	if err := c.reconcile(ctx, "f"); err != nil {
		t.Fatalf("an invalid object must not be retried: %v", err)
	}

	got := st.status("f")
	if got.GetState() != flowpipev1.FlowState_FLOW_STATE_FAILED || got.GetActiveVersion() != 2 || got.GetWorkload() != "f-runtime" {
		t.Fatalf("status: %v", got)
	}
	if msg := got.GetMessage(); !strings.HasPrefix(msg, "version 2 rejected by the Kubernetes API: ") ||
		!strings.HasSuffix(msg, "; version 1 is still running (deployment f-runtime)") {
		t.Fatalf("message: %q", msg)
	}
	// The previous version keeps its config.
	cm, _ := kube.CoreV1().ConfigMaps("ns").Get(ctx, "f-config", metav1.GetOptions{})
	if cm.Data[runtimeConfigKey] != cm1.Data[runtimeConfigKey] {
		t.Fatal("configmap must be restored to the running version's config")
	}
}

func TestInvalidCreateWithoutPreviousVersion(t *testing.T) {
	ctx := context.Background()
	st := newFakeStore()
	st.active["f"] = []activeResult{{spec: streamingSpec("f"), version: 1}}
	kube := fake.NewSimpleClientset()
	kube.PrependReactor("create", "deployments", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewBadRequest("malformed")
	})
	c := newTestController(st, NewMemoryQueue(), kube, 1)
	if err := c.reconcile(ctx, "f"); err != nil {
		t.Fatal(err)
	}
	if msg := st.status("f").GetMessage(); msg != "version 1 rejected by the Kubernetes API: malformed; no previous version is running" {
		t.Fatalf("message: %q", msg)
	}
	// The ConfigMap created for the rejected version is removed again.
	if _, err := kube.CoreV1().ConfigMaps("ns").Get(ctx, "f-config", metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatalf("configmap must be removed: %v", err)
	}
}

func TestRestoreFailureIsRetried(t *testing.T) {
	ctx := context.Background()
	kube := fake.NewSimpleClientset()
	if _, err := ensureRuntime(ctx, kube, "ns", streamingSpec("f"), "", false, "", RuntimePolicy{}); err != nil {
		t.Fatal(err)
	}
	spec := streamingSpec("f")
	spec.Env = map[string]string{"X": "1"}
	kube.PrependReactor("update", "deployments", invalidOn("update", "deployments"))
	calls := 0
	kube.PrependReactor("get", "configmaps", func(k8stesting.Action) (bool, runtime.Object, error) {
		calls++
		if calls > 1 { // the restore's read
			return true, nil, errors.New("apiserver unavailable")
		}
		return false, nil, nil
	})
	_, err := ensureRuntime(ctx, kube, "ns", spec, "", false, "", RuntimePolicy{})
	if err == nil || isTerminal(err) || !strings.Contains(err.Error(), "restore configmap") {
		t.Fatalf("a failed restore must be retried, got %v", err)
	}

	// Restoring a ConfigMap this reconcile created: delete failures too.
	kube = fake.NewSimpleClientset()
	kube.PrependReactor("create", "deployments", invalidOn("create", "deployments"))
	kube.PrependReactor("delete", "configmaps", failOn("delete", "configmaps"))
	if _, err := ensureRuntime(ctx, kube, "ns", streamingSpec("g"), "", false, "", RuntimePolicy{}); err == nil || isTerminal(err) {
		t.Fatalf("expected retryable restore error, got %v", err)
	}
}

func TestPolicyRejectionReportsRunningVersion(t *testing.T) {
	ctx := context.Background()
	st := newFakeStore()
	kube := fake.NewSimpleClientset()
	c := newTestController(st, NewMemoryQueue(), kube, 1)

	st.active["f"] = []activeResult{{spec: streamingSpec("f"), version: 3}}
	if err := c.reconcile(ctx, "f"); err != nil {
		t.Fatal(err)
	}

	bad := streamingSpec("f")
	image := "docker.io/evil/miner"
	bad.Kubernetes.Image = &image
	st.mu.Lock()
	st.active["f"] = []activeResult{{spec: bad, version: 4}}
	st.mu.Unlock()
	c.policy = RuntimePolicy{AllowedImagePrefixes: []string{"runtime:"}}
	if err := c.reconcile(ctx, "f"); err != nil {
		t.Fatal(err)
	}
	want := `version 4 rejected by runtime policy: image "docker.io/evil/miner" does not match any allowed image prefix; version 3 is still running (deployment f-runtime)`
	if got := st.status("f").GetMessage(); got != want {
		t.Fatalf("message:\n got %q\nwant %q", got, want)
	}
	if d, _ := kube.AppsV1().Deployments("ns").Get(ctx, "f-runtime", metav1.GetOptions{}); d.Spec.Template.Spec.Containers[0].Image != "runtime:test" {
		t.Fatal("the running version must be left alone")
	}

	// A workload without a recorded version (created by an older controller).
	kube2 := fake.NewSimpleClientset(&batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: "f", Namespace: "ns",
		Labels: map[string]string{flowLabelKey: "f"}}})
	c.kube = kube2
	if err := c.reconcile(ctx, "f"); err != nil {
		t.Fatal(err)
	}
	if got := st.status("f").GetMessage(); !strings.HasSuffix(got, "; the previously deployed job f is still running (version unknown)") {
		t.Fatalf("message: %q", got)
	}
}

func TestIsTerminal(t *testing.T) {
	for _, err := range []error{
		&PolicyError{Flow: "f", Reason: "r"},
		apierrors.NewBadRequest("x"),
		errors.Join(errors.New("wrapped"), apierrors.NewInvalid(schema.GroupKind{Kind: "Job"}, "j", nil)),
	} {
		if !isTerminal(err) {
			t.Fatalf("%v must be terminal", err)
		}
	}
	for _, err := range []error{errors.New("x"), apierrors.NewInternalError(errors.New("x")), apierrors.NewConflict(schema.GroupResource{}, "x", nil)} {
		if isTerminal(err) {
			t.Fatalf("%v must be retried", err)
		}
	}
}

// ------------------------------------------------------------
// 3. default runtime image
// ------------------------------------------------------------

func TestDefaultRuntimeImage(t *testing.T) {
	ctx := context.Background()
	kube := fake.NewSimpleClientset()
	spec := &flowpipev1.FlowSpec{Name: "f"}

	policy := RuntimePolicy{DefaultImage: "ghcr.io/acme/runtime:1", AllowedImagePrefixes: []string{"ghcr.io/acme/"}}
	if _, err := ensureRuntime(ctx, kube, "ns", spec, "", false, "", policy); err != nil {
		t.Fatal(err)
	}
	if got := getDeployment(t, kube, "f-runtime").Spec.Containers[0].Image; got != "ghcr.io/acme/runtime:1" {
		t.Fatalf("image: %q", got)
	}

	// The default is still subject to the allow-list.
	policy.AllowedImagePrefixes = []string{"registry.local/"}
	_, err := ensureRuntime(ctx, kube, "ns", spec, "", false, "", policy)
	var pe *PolicyError
	if !errors.As(err, &pe) || !strings.Contains(pe.Reason, "ghcr.io/acme/runtime:1") {
		t.Fatalf("expected allow-list rejection, got %v", err)
	}

	// The spec's own image wins.
	image := "registry.local/own:2"
	spec.Kubernetes = &flowpipev1.KubernetesSettings{Image: &image}
	if _, err := ensureRuntime(ctx, kube, "ns", spec, "", false, "", policy); err != nil {
		t.Fatal(err)
	}

	// Neither: rejected.
	_, err = ensureRuntime(ctx, kube, "ns", &flowpipev1.FlowSpec{Name: "g"}, "", false, "", RuntimePolicy{})
	if !errors.As(err, &pe) || !strings.Contains(pe.Error(), "runtime image is required") {
		t.Fatalf("expected missing image rejection, got %v", err)
	}
}

// ------------------------------------------------------------
// 4. ownership
// ------------------------------------------------------------

func TestForeignObjectsAreNeverTouched(t *testing.T) {
	ctx := context.Background()
	foreign := func(name string) metav1.ObjectMeta {
		return metav1.ObjectMeta{Name: name, Namespace: "ns", Labels: map[string]string{"app": "someone-else"}}
	}
	daemon := streamingSpec("f")
	daemon.KubernetesOptions = &flowpipev1.KubernetesOptions{StreamingWorkloadKind: flowpipev1.StreamingWorkloadKind_STREAMING_WORKLOAD_KIND_DAEMONSET}
	cron := jobSpec("f", "runtime:test")
	cron.KubernetesOptions = &flowpipev1.KubernetesOptions{Cron: &flowpipev1.KubernetesCronOptions{Schedule: "* * * * *"}}

	cases := []struct {
		name     string
		resource string
		obj      runtime.Object
		spec     *flowpipev1.FlowSpec
		want     string
	}{
		{"configmap", "configmaps", &corev1.ConfigMap{ObjectMeta: foreign("f-config")}, streamingSpec("f"), `configmap "f-config"`},
		{"deployment", "deployments", &appsv1.Deployment{ObjectMeta: foreign("f-runtime")}, streamingSpec("f"), `deployment "f-runtime"`},
		{"daemonset", "daemonsets", &appsv1.DaemonSet{ObjectMeta: foreign("f-runtime")}, daemon, `daemonset "f-runtime"`},
		{"job", "jobs", &batchv1.Job{ObjectMeta: foreign("f")}, jobSpec("f", "runtime:test"), `job "f"`},
		{"cronjob", "cronjobs", &batchv1.CronJob{ObjectMeta: foreign("f")}, cron, `cronjob "f"`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			kube := fake.NewSimpleClientset(tc.obj)
			_, err := ensureRuntime(ctx, kube, "ns", tc.spec, "", false, "", RuntimePolicy{})
			var pe *PolicyError
			if !errors.As(err, &pe) || !strings.Contains(pe.Reason, tc.want+" exists and is not managed by flow-pipe") {
				t.Fatalf("expected ownership rejection, got %v", err)
			}
			for _, a := range kube.Actions() {
				if (a.GetVerb() == "update" || a.GetVerb() == "delete") && a.GetResource().Resource == tc.resource {
					t.Fatalf("foreign object modified: %v", a)
				}
			}
		})
	}

	// Garbage collection and mode switches leave foreign objects alone.
	var objs []runtime.Object
	for _, tc := range cases {
		objs = append(objs, tc.obj)
	}
	kube := fake.NewSimpleClientset(objs...)
	if err := deleteRuntimeResources(ctx, kube, "ns", "f"); err != nil {
		t.Fatal(err)
	}
	for _, a := range kube.Actions() {
		if a.GetVerb() == "delete" {
			t.Fatalf("foreign object deleted: %v", a)
		}
	}
	// Objects labelled for another flow are foreign too.
	objs = ownedObjects("ns", "x")
	for _, o := range objs {
		o.(metav1.Object).SetLabels(map[string]string{flowLabelKey: "y"})
	}
	other := fake.NewSimpleClientset(objs...)
	if err := deleteRuntimeResources(ctx, other, "ns", "x"); err != nil {
		t.Fatal(err)
	}
	if n := len(other.Actions()); n != 5 { // five Gets, no delete
		t.Fatalf("expected only lookups, got %v", other.Actions())
	}
}

func TestDeleteUsesUIDPrecondition(t *testing.T) {
	ctx := context.Background()
	dep := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "f-runtime", Namespace: "ns", UID: "uid-1",
		Labels: map[string]string{flowLabelKey: "f"}}}
	kube := fake.NewSimpleClientset(dep)
	if err := deleteRuntimeResources(ctx, kube, "ns", "f"); err != nil {
		t.Fatal(err)
	}
	for _, a := range kube.Actions() {
		if d, ok := a.(k8stesting.DeleteActionImpl); ok && d.GetResource().Resource == "deployments" {
			if p := d.DeleteOptions.Preconditions; p == nil || p.UID == nil || *p.UID != "uid-1" {
				t.Fatalf("delete must be conditional on the checked object: %+v", d.DeleteOptions)
			}
			return
		}
	}
	t.Fatal("deployment not deleted")
}

// ------------------------------------------------------------
// 6. image allow-list boundaries
// ------------------------------------------------------------

func TestImagePrefixBoundary(t *testing.T) {
	normalized, changed := NormalizeImagePrefixes([]string{"ghcr.io/hurdad", "ghcr.io/acme/", "*", "registry:5000", "repo@", "x.io/r:"})
	want := []string{"ghcr.io/hurdad/", "ghcr.io/acme/", "*", "registry:5000/", "repo@", "x.io/r:"}
	if strings.Join(normalized, ",") != strings.Join(want, ",") {
		t.Fatalf("normalized: %q", normalized)
	}
	if strings.Join(changed, ",") != "ghcr.io/hurdad,registry:5000" {
		t.Fatalf("changed: %q", changed)
	}

	for _, prefixes := range [][]string{{"ghcr.io/hurdad"}, normalized[:1]} {
		p := RuntimePolicy{AllowedImagePrefixes: prefixes}
		if !p.imageAllowed("ghcr.io/hurdad/flow-pipe-runtime:main") {
			t.Fatalf("%q must allow its namespace", prefixes)
		}
		for _, evil := range []string{"ghcr.io/hurdad.evil.com/miner:1", "ghcr.io/hurdadx/miner", "ghcr.io/hurdad"} {
			if p.imageAllowed(evil) {
				t.Fatalf("%q must not allow %q", prefixes, evil)
			}
		}
	}
	// A prefix ending in ':' allows tags of one repository.
	p := RuntimePolicy{AllowedImagePrefixes: []string{"x.io/r:"}}
	if !p.imageAllowed("x.io/r:1") || p.imageAllowed("x.io/r2:1") {
		t.Fatal("tag prefix")
	}
}

// ------------------------------------------------------------
// 7. reserved labels, 8. env deny-list
// ------------------------------------------------------------

func TestReservedLabelKeys(t *testing.T) {
	options := &flowpipev1.KubernetesOptions{PodLabels: map[string]string{
		"app":                    "flow-pipe-controller",
		"app.kubernetes.io/name": "flow-pipe",
		"team":                   "data",
		"tier":                   "x",
		"acme.io/cost-center":    "y",
		"application":            "kept",
	}}
	p := RuntimePolicy{ReservedLabelKeys: []string{"tier", "acme.io/"}}
	got := p.resolve(options)
	if len(got.labels) != 2 || got.labels["team"] != "data" || got.labels["application"] != "kept" {
		t.Fatalf("labels: %v", got.labels)
	}
	if len(got.warnings) != 4 {
		t.Fatalf("warnings: %q", got.warnings)
	}

	// The built-in "app" key is reserved without configuration.
	spec := streamingSpec("f")
	spec.KubernetesOptions = &flowpipev1.KubernetesOptions{PodLabels: map[string]string{"app": "flow-pipe-controller"}}
	kube := fake.NewSimpleClientset()
	if _, err := ensureRuntime(context.Background(), kube, "ns", spec, "", false, "", RuntimePolicy{}); err != nil {
		t.Fatal(err)
	}
	if _, ok := getDeployment(t, kube, "f-runtime").Labels["app"]; ok {
		t.Fatal("runtime pods must not get app=flow-pipe-controller")
	}
}

func TestEnvDenyList(t *testing.T) {
	spec := streamingSpec("f")
	spec.Env = map[string]string{
		"LD_PRELOAD":                         "/tmp/evil.so",
		"FLOWPIPE_MAX_STAGE_THREADS":         "100000",
		"FLOW_PIPE_ANY":                      "x",
		allowAbsolutePluginPathsEnv:          "1",
		"AWS_SECRET_ACCESS_KEY":              "configured-deny",
		"OTEL_EXPORTER_OTLP_ENDPOINT":        "spoof",
		"APP_MODE":                           "kept",
		"FLOWPIPE_OBSERVABILITY_ENABLED_NOT": "x",
	}
	p := RuntimePolicy{DeniedEnvPrefixes: []string{"AWS_", ""}}
	if w := p.warnings(spec); len(w) != 6 {
		t.Fatalf("expected 6 warnings, got %q", w)
	}

	kube := fake.NewSimpleClientset()
	if _, err := ensureRuntime(context.Background(), kube, "ns", spec, "", true, "collector:4317", p); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{}
	for _, e := range getDeployment(t, kube, "f-runtime").Spec.Containers[0].Env {
		if _, dup := env[e.Name]; dup {
			t.Fatalf("duplicate env %q", e.Name)
		}
		env[e.Name] = e.Value
	}
	for _, denied := range []string{"LD_PRELOAD", "FLOWPIPE_MAX_STAGE_THREADS", "FLOW_PIPE_ANY", "AWS_SECRET_ACCESS_KEY"} {
		if _, ok := env[denied]; ok {
			t.Fatalf("%s must be dropped", denied)
		}
	}
	if env["APP_MODE"] != "kept" || env[allowAbsolutePluginPathsEnv] != "0" || env["OTEL_EXPORTER_OTLP_ENDPOINT"] != "collector:4317" {
		t.Fatalf("env: %v", env)
	}
}

// ------------------------------------------------------------
// 9. pod settings, 10. replicas
// ------------------------------------------------------------

func TestRuntimePodSettings(t *testing.T) {
	limit := resource.MustParse("512Mi")
	p := RuntimePolicy{TmpSizeLimit: &limit, TerminationGracePeriod: 45 * time.Second}
	kube := fake.NewSimpleClientset()
	if _, err := ensureRuntime(context.Background(), kube, "ns", streamingSpec("f"), "", false, "", p); err != nil {
		t.Fatal(err)
	}
	pod := getDeployment(t, kube, "f-runtime").Spec
	if pod.TerminationGracePeriodSeconds == nil || *pod.TerminationGracePeriodSeconds != 45 {
		t.Fatalf("grace period: %v", pod.TerminationGracePeriodSeconds)
	}
	found := false
	for _, v := range pod.Volumes {
		if v.Name == "tmp" {
			found = v.EmptyDir != nil && v.EmptyDir.SizeLimit != nil && v.EmptyDir.SizeLimit.Cmp(limit) == 0
		}
	}
	if !found {
		t.Fatalf("tmp size limit not applied: %+v", pod.Volumes)
	}

	// Unset: Kubernetes defaults.
	tmpl := runtimePodTemplate(podTemplateParams{flowName: "f"})
	if tmpl.Spec.TerminationGracePeriodSeconds != nil {
		t.Fatal("no grace period configured: leave the default")
	}
}

func TestParseTmpSizeLimit(t *testing.T) {
	for in, want := range map[string]string{"": "", "0": "", "1Gi": "1Gi", "256Mi": "256Mi"} {
		q, err := ParseTmpSizeLimit(in)
		if err != nil {
			t.Fatalf("%q: %v", in, err)
		}
		if (q == nil) != (want == "") || (q != nil && q.String() != want) {
			t.Fatalf("%q: got %v", in, q)
		}
	}
	for _, bad := range []string{"lots", "-1Gi"} {
		if _, err := ParseTmpSizeLimit(bad); err == nil {
			t.Fatalf("%q must be rejected", bad)
		}
	}
}

func TestReplicas(t *testing.T) {
	ctx := context.Background()
	three, zero, huge := uint32(3), uint32(0), uint32(1<<31+5)
	spec := streamingSpec("f")
	spec.Kubernetes.Replicas = &three
	kube := fake.NewSimpleClientset()
	if _, err := ensureRuntime(ctx, kube, "ns", spec, "", false, "", RuntimePolicy{}); err != nil {
		t.Fatal(err)
	}
	d, _ := kube.AppsV1().Deployments("ns").Get(ctx, "f-runtime", metav1.GetOptions{})
	if *d.Spec.Replicas != 3 || len(specWarnings(spec)) != 0 {
		t.Fatalf("replicas: %d warnings: %q", *d.Spec.Replicas, specWarnings(spec))
	}

	if replicasFromSpec(streamingSpec("x")) != 1 {
		t.Fatal("unset replicas default to 1")
	}
	spec.Kubernetes.Replicas = &zero
	if replicasFromSpec(spec) != 1 || len(specWarnings(spec)) != 1 {
		t.Fatal("0 replicas: 1 with a warning")
	}
	spec.Kubernetes.Replicas = &huge
	if replicasFromSpec(spec) != 1<<31-1 {
		t.Fatal("replicas must be clamped to int32")
	}

	// Ignored (with a warning) for other workload kinds.
	job := jobSpec("j", "runtime:test")
	job.Kubernetes.Replicas = &three
	if w := specWarnings(job); len(w) != 1 || !strings.Contains(w[0], "ignored for a job") {
		t.Fatalf("job warnings: %q", w)
	}
}

func TestWorkloadKindString(t *testing.T) {
	for k, want := range map[workloadKind]string{kindNone: "none", kindDeployment: "deployment", kindDaemonSet: "daemonset",
		kindJob: "job", kindCronJob: "cronjob"} {
		if k.String() != want {
			t.Fatalf("%d: %q", k, k.String())
		}
	}
	if !strings.HasPrefix(checksumOf(make(chan int)), "unmarshalable:") {
		t.Fatal("checksum of an unencodable value")
	}
}

// ------------------------------------------------------------
// 11. Job recreation
// ------------------------------------------------------------

func TestJobRecreationRules(t *testing.T) {
	ctx := context.Background()
	spec := jobSpec("j", "")
	policy := RuntimePolicy{DefaultImage: "runtime:v1"}
	kube := fake.NewSimpleClientset()
	if _, err := ensureRuntime(ctx, kube, "ns", spec, "", false, "", policy); err != nil {
		t.Fatal(err)
	}
	creates := func() int {
		n := 0
		for _, a := range kube.Actions() {
			if a.GetVerb() == "create" && a.GetResource().Resource == "jobs" {
				n++
			}
		}
		return n
	}

	// A controller-side change (new default image) recreates a Job that has
	// not completed...
	policy.DefaultImage = "runtime:v2"
	if _, err := ensureRuntime(ctx, kube, "ns", spec, "", false, "", policy); err != nil {
		t.Fatal(err)
	}
	job, _ := kube.BatchV1().Jobs("ns").Get(ctx, "j", metav1.GetOptions{})
	if creates() != 2 || job.Spec.Template.Spec.Containers[0].Image != "runtime:v2" {
		t.Fatalf("active job must be recreated: creates=%d image=%s", creates(), job.Spec.Template.Spec.Containers[0].Image)
	}

	// ...but not a completed one.
	job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}
	if _, err := kube.BatchV1().Jobs("ns").UpdateStatus(ctx, job, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	policy.DefaultImage = "runtime:v3"
	if _, err := ensureRuntime(ctx, kube, "ns", spec, "", false, "", policy); err != nil {
		t.Fatal(err)
	}
	if creates() != 2 {
		t.Fatal("a completed job must not re-run for a controller-side change")
	}

	// A Job from before template checksums: only a spec change recreates it.
	legacy, _ := kube.BatchV1().Jobs("ns").Get(ctx, "j", metav1.GetOptions{})
	delete(legacy.Annotations, templateChecksumKey)
	legacy.Status.Conditions = nil
	if _, err := kube.BatchV1().Jobs("ns").Update(ctx, legacy, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	policy.DefaultImage = "runtime:v4"
	res, err := applyRuntime(ctx, kube, "ns", spec, 7, "", false, "", policy)
	if err != nil {
		t.Fatal(err)
	}
	if creates() != 2 {
		t.Fatal("a legacy job must not be recreated by a controller upgrade")
	}
	// Its metadata now records the version and checksum.
	if got := res.object.(*batchv1.Job).Annotations; got[flowVersionKey] != "7" || got[templateChecksumKey] == "" {
		t.Fatalf("annotations: %v", got)
	}

	// Same version again: nothing to update.
	before := len(kube.Actions())
	if _, err := applyRuntime(ctx, kube, "ns", spec, 7, "", false, "", policy); err != nil {
		t.Fatal(err)
	}
	for _, a := range kube.Actions()[before:] {
		if a.GetResource().Resource == "jobs" && a.GetVerb() != "get" {
			t.Fatalf("unexpected job write: %v", a)
		}
	}
}

// With foreground deletion the old Job stays until its pods are gone: the
// reconcile requeues instead of blocking, then creates the replacement.
func TestJobReplacementWaitsForOldPods(t *testing.T) {
	ctx := context.Background()
	st := newFakeStore()
	st.active["j"] = []activeResult{{spec: jobSpec("j", "runtime:v1"), version: 1}}
	kube := fake.NewSimpleClientset()
	c := newTestController(st, NewMemoryQueue(), kube, 1)
	if err := c.reconcile(ctx, "j"); err != nil {
		t.Fatal(err)
	}

	// The API keeps the Job (terminating) after a foreground delete.
	kube.PrependReactor("delete", "jobs", func(a k8stesting.Action) (bool, runtime.Object, error) {
		job, err := kube.Tracker().Get(a.GetResource(), "ns", "j")
		if err != nil {
			return true, nil, err
		}
		j := job.(*batchv1.Job).DeepCopy()
		now := metav1.Now()
		j.DeletionTimestamp = &now
		return true, nil, kube.Tracker().Update(a.GetResource(), j, "ns")
	})
	st.mu.Lock()
	st.active["j"] = []activeResult{{spec: jobSpec("j", "runtime:v2"), version: 2}}
	st.mu.Unlock()

	for i := 0; i < 2; i++ { // the delete, then a look while still terminating
		requeue, err := c.reconcileWithTimeout(ctx, "j")
		if err != nil {
			t.Fatal(err)
		}
		if requeue != jobRecreateRequeue {
			t.Fatalf("requeue: %v", requeue)
		}
		if _, err := ensureRuntime(ctx, kube, "ns", jobSpec("j", "runtime:v2"), "", false, "", RuntimePolicy{}); err == nil ||
			!strings.Contains(err.Error(), "waiting for the previous run") {
			t.Fatalf("waiting error: %v", err)
		}
		got := st.status("j")
		if got.GetState() != flowpipev1.FlowState_FLOW_STATE_DEPLOYING || !strings.Contains(got.GetMessage(), "waiting for the previous run") {
			t.Fatalf("status: %v", got)
		}
	}

	// The old pods are gone: the replacement is created.
	if err := kube.Tracker().Delete(batchv1.SchemeGroupVersion.WithResource("jobs"), "ns", "j"); err != nil {
		t.Fatal(err)
	}
	if err := c.reconcile(ctx, "j"); err != nil {
		t.Fatal(err)
	}
	job, err := kube.BatchV1().Jobs("ns").Get(ctx, "j", metav1.GetOptions{})
	if err != nil || job.Spec.Template.Spec.Containers[0].Image != "runtime:v2" {
		t.Fatalf("replacement: %v %v", job, err)
	}
}

func TestApplyJobGetAfterDeleteFails(t *testing.T) {
	ctx := context.Background()
	kube := fake.NewSimpleClientset(&batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: "j", Namespace: "ns",
		Labels: map[string]string{flowLabelKey: "j"}}})
	gets := 0
	kube.PrependReactor("get", "jobs", func(k8stesting.Action) (bool, runtime.Object, error) {
		gets++
		if gets == 2 {
			return true, nil, errors.New("apiserver unavailable")
		}
		return false, nil, nil
	})
	if _, err := ensureRuntime(ctx, kube, "ns", jobSpec("j", "runtime:test"), "", false, "", RuntimePolicy{}); err == nil {
		t.Fatal("expected error")
	}
}

// Scheduled Jobs carry the flow label so the controller sees them.
func TestCronJobTemplateIsLabelled(t *testing.T) {
	cron := jobSpec("c", "runtime:test")
	cron.KubernetesOptions = &flowpipev1.KubernetesOptions{Cron: &flowpipev1.KubernetesCronOptions{Schedule: "* * * * *"}}
	kube := fake.NewSimpleClientset()
	if _, err := ensureRuntime(context.Background(), kube, "ns", cron, "", false, "", RuntimePolicy{}); err != nil {
		t.Fatal(err)
	}
	cj, _ := kube.BatchV1().CronJobs("ns").Get(context.Background(), "c", metav1.GetOptions{})
	if cj.Spec.JobTemplate.Labels[flowLabelKey] != "c" {
		t.Fatalf("job template labels: %v", cj.Spec.JobTemplate.Labels)
	}
}
