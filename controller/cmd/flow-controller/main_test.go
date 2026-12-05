package main

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	flowpipev1 "github.com/hurdad/flow-pipe/gen/go/flowpipe/v1"
	"go.opentelemetry.io/otel"
	metricnoop "go.opentelemetry.io/otel/metric/noop"
	tracenoop "go.opentelemetry.io/otel/trace/noop"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/hurdad/flow-pipe/controller/internal/config"
	"github.com/hurdad/flow-pipe/controller/internal/observability"
	"github.com/hurdad/flow-pipe/controller/internal/store"
)

type stubWatch struct{ ch chan store.WatchEvent }

func (w stubWatch) Events() <-chan store.WatchEvent { return w.ch }
func (w stubWatch) Stop()                           {}
func (w stubWatch) Err() error                      { return nil }

type stubStore struct {
	listErr error
	pingErr error
	lists   atomic.Int32
	closed  atomic.Bool
}

func (s *stubStore) ListFlows(context.Context) ([]*flowpipev1.Flow, int64, error) {
	s.lists.Add(1)
	return nil, 1, s.listErr
}
func (s *stubStore) WatchFlows(context.Context, int64) store.WatchStream {
	return stubWatch{ch: make(chan store.WatchEvent)}
}
func (s *stubStore) GetActiveFlow(context.Context, string) (*flowpipev1.FlowSpec, uint64, error) {
	return nil, 0, nil
}
func (s *stubStore) UpdateStatus(context.Context, string, *flowpipev1.FlowStatus) error { return nil }
func (s *stubStore) GetStatus(context.Context, string) (*flowpipev1.FlowStatus, error) {
	return nil, nil
}
func (s *stubStore) Ping(ctx context.Context) error {
	if s.pingErr != nil {
		return s.pingErr
	}
	return ctx.Err()
}
func (s *stubStore) Close() error { s.closed.Store(true); return nil }

func testDeps(st store.Store, kube kubernetes.Interface) deps {
	return deps{
		newStore: func([]string) (store.Store, error) { return st, nil },
		newKube:  func() (kubernetes.Interface, error) { return kube, nil },
	}
}

func baseConfig() config.Config {
	return config.Config{
		LogLevel:                    "error",
		WorkerCount:                 1,
		RuntimeNamespace:            "ns",
		LeaderElectionName:          "flow-controller",
		LeaderElectionNamespace:     "ns",
		LeaderElectionLeaseDuration: time.Second,
		LeaderElectionRenewDeadline: 500 * time.Millisecond,
		LeaderElectionRetryPeriod:   100 * time.Millisecond,
	}
}

func waitUntil(t *testing.T, what string, cond func() bool) {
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

func runAsync(ctx context.Context, cfg config.Config, d deps) <-chan error {
	done := make(chan error, 1)
	go func() { done <- run(ctx, cfg, d) }()
	return done
}

func await(t *testing.T, done <-chan error) error {
	t.Helper()
	select {
	case err := <-done:
		return err
	case <-time.After(15 * time.Second):
		t.Fatal("run did not return")
		return nil
	}
}

func TestRunWithoutLeaderElection(t *testing.T) {
	st := &stubStore{}
	ctx, cancel := context.WithCancel(context.Background())
	done := runAsync(ctx, baseConfig(), testDeps(st, fake.NewSimpleClientset()))

	waitUntil(t, "controller to seed flows", func() bool { return st.lists.Load() > 0 })
	cancel()
	if err := await(t, done); err != nil {
		t.Fatalf("run: %v", err)
	}
	if !st.closed.Load() {
		t.Fatal("store not closed on exit")
	}
}

func TestRunWithLeaderElectionAcquiresLease(t *testing.T) {
	st := &stubStore{}
	kube := fake.NewSimpleClientset()
	cfg := baseConfig()
	cfg.LeaderElectionEnabled = true
	t.Setenv("POD_NAME", "controller-0")

	ctx, cancel := context.WithCancel(context.Background())
	done := runAsync(ctx, cfg, testDeps(st, kube))

	waitUntil(t, "leader to start the controller", func() bool { return st.lists.Load() > 0 })
	lease, err := kube.CoordinationV1().Leases("ns").Get(context.Background(), "flow-controller", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("lease: %v", err)
	}
	if lease.Spec.HolderIdentity == nil || *lease.Spec.HolderIdentity != "controller-0" {
		t.Fatalf("lease holder: %v", lease.Spec.HolderIdentity)
	}

	cancel()
	if err := await(t, done); err != nil {
		t.Fatalf("run: %v", err)
	}
}

// Losing the lease stops the controller; regaining it must start it again
// (each term runs the controller on a fresh queue).
func TestRunWithLeaderElectionRestartsControllerAfterLeaseLoss(t *testing.T) {
	st := &stubStore{}
	kube := fake.NewSimpleClientset()
	var failLease atomic.Bool
	kube.PrependReactor("update", "leases", func(k8stesting.Action) (bool, runtime.Object, error) {
		if failLease.Load() {
			return true, nil, errors.New("apiserver unavailable")
		}
		return false, nil, nil
	})
	cfg := baseConfig()
	cfg.LeaderElectionEnabled = true
	t.Setenv("POD_NAME", "controller-0")

	ctx, cancel := context.WithCancel(context.Background())
	done := runAsync(ctx, cfg, testDeps(st, kube))

	waitUntil(t, "first leadership term", func() bool { return st.lists.Load() == 1 })

	// Renewals fail past the renew deadline: leadership is lost.
	failLease.Store(true)
	time.Sleep(2 * cfg.LeaderElectionLeaseDuration)
	failLease.Store(false)

	waitUntil(t, "second leadership term", func() bool { return st.lists.Load() >= 2 })

	cancel()
	if err := await(t, done); err != nil {
		t.Fatalf("run: %v", err)
	}
}

func TestRuntimePolicyFromConfig(t *testing.T) {
	cfg := baseConfig()
	cfg.RuntimeAllowedServiceAccounts = []string{"sa"}
	cfg.RuntimeDefaultServiceAccount = "def"
	cfg.RuntimeAllowedImagePrefixes = []string{"img/", "ghcr.io/hurdad", "*"}
	cfg.RuntimeAllowedImagePullSecrets = []string{"sec"}
	cfg.RuntimeAllowedRuntimeClasses = []string{"rc"}
	cfg.RuntimeDefaultImage = "img/runtime:1"
	cfg.RuntimeReservedLabelKeys = []string{"tier"}
	cfg.RuntimeDeniedEnvPrefixes = []string{"AWS_"}
	cfg.RuntimeTmpSizeLimit = "1Gi"
	cfg.RuntimeTerminationGracePeriod = 30 * time.Second
	p, err := runtimePolicy(context.Background(), cfg, observability.Logger{})
	if err != nil {
		t.Fatal(err)
	}
	if p.AllowedServiceAccounts[0] != "sa" || p.DefaultServiceAccount != "def" ||
		strings.Join(p.AllowedImagePrefixes, ",") != "img/,ghcr.io/hurdad/,*" ||
		p.AllowedImagePullSecrets[0] != "sec" || p.AllowedRuntimeClasses[0] != "rc" ||
		p.DefaultImage != "img/runtime:1" || p.ReservedLabelKeys[0] != "tier" || p.DeniedEnvPrefixes[0] != "AWS_" ||
		p.TmpSizeLimit.String() != "1Gi" || p.TerminationGracePeriod != 30*time.Second {
		t.Fatalf("policy: %+v", p)
	}

	cfg.RuntimeTmpSizeLimit = "a lot"
	if _, err := runtimePolicy(context.Background(), cfg, observability.Logger{}); err == nil {
		t.Fatal("invalid size limit must be rejected")
	}
	// ...and stops startup.
	if err := run(context.Background(), cfg, testDeps(&stubStore{}, fake.NewSimpleClientset())); err == nil ||
		!strings.Contains(err.Error(), "size limit") {
		t.Fatalf("run: %v", err)
	}
}

func TestHealthHandler(t *testing.T) {
	st := &stubStore{}
	h := healthHandler(st)
	get := func(path string) int {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		return rec.Code
	}
	if get("/healthz") != http.StatusOK || get("/readyz") != http.StatusOK {
		t.Fatal("healthy store: both endpoints must be OK")
	}
	st.pingErr = errors.New("etcd down")
	if get("/healthz") != http.StatusOK {
		t.Fatal("liveness must not depend on the store")
	}
	if get("/readyz") != http.StatusServiceUnavailable {
		t.Fatal("readiness must fail without the store")
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/healthz", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST: %d", rec.Code)
	}
}

func TestReadinessTimesOut(t *testing.T) {
	h := healthHandler(blockingPinger{})
	start := time.Now()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if rec.Code != http.StatusServiceUnavailable || time.Since(start) > 5*time.Second {
		t.Fatalf("code %d after %v", rec.Code, time.Since(start))
	}
}

type blockingPinger struct{}

func (blockingPinger) Ping(ctx context.Context) error {
	<-ctx.Done()
	return ctx.Err()
}

func TestServeHealth(t *testing.T) {
	stop, err := serveHealth("127.0.0.1:0", &stubStore{}, observability.Logger{})
	if err != nil {
		t.Fatal(err)
	}
	stop()

	// A taken address fails startup.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	if _, err := serveHealth(ln.Addr().String(), &stubStore{}, observability.Logger{}); err == nil {
		t.Fatal("expected listen error")
	}
	cfg := baseConfig()
	cfg.HealthAddr = ln.Addr().String()
	if err := run(context.Background(), cfg, testDeps(&stubStore{}, fake.NewSimpleClientset())); err == nil ||
		!strings.Contains(err.Error(), "health endpoint") {
		t.Fatalf("run: %v", err)
	}
}

func TestRunServesHealthEndpoints(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close()

	cfg := baseConfig()
	cfg.HealthAddr = addr
	st := &stubStore{}
	ctx, cancel := context.WithCancel(context.Background())
	done := runAsync(ctx, cfg, testDeps(st, fake.NewSimpleClientset()))
	waitUntil(t, "readyz", func() bool {
		resp, err := http.Get("http://" + addr + "/readyz")
		if err != nil {
			return false
		}
		resp.Body.Close()
		return resp.StatusCode == http.StatusOK
	})
	cancel()
	if err := await(t, done); err != nil {
		t.Fatal(err)
	}
	if _, err := http.Get("http://" + addr + "/healthz"); err == nil {
		t.Fatal("health endpoint must stop with the process")
	}
}

// A new term must not start Run until the previous term's Run returned.
func TestTermRunnerSerializesTerms(t *testing.T) {
	var running, overlaps atomic.Int32
	release := make(chan struct{})
	tr := &termRunner{run: func(ctx context.Context) error {
		if running.Add(1) > 1 {
			overlaps.Add(1)
		}
		defer running.Add(-1)
		<-ctx.Done()
		<-release // keeps draining after its term ended
		return nil
	}}

	term1, end1 := context.WithCancel(context.Background())
	done1 := make(chan error, 1)
	go func() { done1 <- tr.runTerm(term1) }()
	waitUntil(t, "first term running", func() bool { return running.Load() == 1 })
	end1()

	term2, end2 := context.WithCancel(context.Background())
	defer end2()
	done2 := make(chan error, 1)
	go func() { done2 <- tr.runTerm(term2) }()
	time.Sleep(50 * time.Millisecond)
	if running.Load() != 1 {
		t.Fatal("second term started while the first was draining")
	}
	release <- struct{}{} // first term finishes draining
	if err := <-done1; err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "second term running", func() bool { return running.Load() == 1 && len(done2) == 0 })
	end2()
	close(release)
	if err := <-done2; err != nil {
		t.Fatal(err)
	}
	tr.wait()
	if overlaps.Load() != 0 {
		t.Fatal("terms overlapped")
	}

	// A term that ended before it could start does not run; errors of a
	// term that already ended are not reported.
	ended, cancel := context.WithCancel(context.Background())
	cancel()
	called := false
	tr = &termRunner{run: func(context.Context) error { called = true; return errors.New("x") }}
	if err := tr.runTerm(ended); err != nil || called {
		t.Fatalf("ended term: err=%v called=%v", err, called)
	}
	live, stop := context.WithCancel(context.Background())
	tr = &termRunner{run: func(context.Context) error { stop(); return errors.New("lost lease mid-run") }}
	if err := tr.runTerm(live); err != nil {
		t.Fatalf("error of an ended term must be dropped: %v", err)
	}
}

func TestRunWithLeaderElectionPropagatesControllerError(t *testing.T) {
	st := &stubStore{listErr: errors.New("etcd unavailable")}
	cfg := baseConfig()
	cfg.LeaderElectionEnabled = true

	err := await(t, runAsync(context.Background(), cfg, testDeps(st, fake.NewSimpleClientset())))
	if !errors.Is(err, st.listErr) {
		t.Fatalf("expected controller error, got %v", err)
	}
}

func TestRunWithoutLeaderElectionPropagatesControllerError(t *testing.T) {
	st := &stubStore{listErr: errors.New("etcd unavailable")}
	err := await(t, runAsync(context.Background(), baseConfig(), testDeps(st, fake.NewSimpleClientset())))
	if !errors.Is(err, st.listErr) {
		t.Fatalf("expected controller error, got %v", err)
	}
}

func TestRunRejectsInvalidLeaderElectionTimings(t *testing.T) {
	cfg := baseConfig()
	cfg.LeaderElectionEnabled = true
	cfg.LeaderElectionRenewDeadline = 2 * cfg.LeaderElectionLeaseDuration // must be < lease duration

	err := await(t, runAsync(context.Background(), cfg, testDeps(&stubStore{}, fake.NewSimpleClientset())))
	if err == nil {
		t.Fatal("expected leader election config error")
	}
}

func TestRunDependencyFailures(t *testing.T) {
	cfg := baseConfig()

	d := testDeps(&stubStore{}, fake.NewSimpleClientset())
	d.newStore = func([]string) (store.Store, error) { return nil, errors.New("no etcd") }
	if err := run(context.Background(), cfg, d); err == nil || !strings.Contains(err.Error(), "etcd") {
		t.Fatalf("store failure: %v", err)
	}

	st := &stubStore{}
	d = testDeps(st, nil)
	d.newKube = func() (kubernetes.Interface, error) { return nil, errors.New("no cluster") }
	if err := run(context.Background(), cfg, d); err == nil || !strings.Contains(err.Error(), "kubernetes") {
		t.Fatalf("kube failure: %v", err)
	}
	if !st.closed.Load() {
		t.Fatal("store must be closed when kube setup fails")
	}
}

func TestRunObservabilitySetupFailure(t *testing.T) {
	t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "not-a-key-value-pair")
	cfg := baseConfig()
	cfg.ObservabilityEnabled = true
	cfg.OTLPEndpoint = "127.0.0.1:1"
	t.Cleanup(func() {
		otel.SetTracerProvider(tracenoop.NewTracerProvider())
		otel.SetMeterProvider(metricnoop.NewMeterProvider())
	})

	if err := run(context.Background(), cfg, testDeps(&stubStore{}, fake.NewSimpleClientset())); err == nil {
		t.Fatal("expected observability setup error")
	}
}

func TestControllerIdentity(t *testing.T) {
	t.Setenv("POD_NAME", "pod-7")
	if got := controllerIdentity(); got != "pod-7" {
		t.Fatalf("got %q", got)
	}

	t.Setenv("POD_NAME", "")
	got := controllerIdentity()
	host, _ := os.Hostname()
	if host == "" {
		host = "flow-controller-local"
	}
	if !strings.HasPrefix(got, host+"-") {
		t.Fatalf("identity %q should start with %q", got, host+"-")
	}
}

func TestDefaultDeps(t *testing.T) {
	d := defaultDeps()

	if _, err := d.newStore(nil); err == nil {
		t.Fatal("no endpoints must fail")
	}
	st, err := d.newStore([]string{"127.0.0.1:1"})
	if err != nil {
		t.Fatalf("newStore: %v", err)
	}
	_ = st.Close()

	t.Setenv("KUBERNETES_SERVICE_HOST", "")
	t.Setenv("KUBERNETES_SERVICE_PORT", "")
	t.Setenv("KUBECONFIG", filepath.Join(t.TempDir(), "missing"))
	if _, err := d.newKube(); err == nil {
		t.Fatal("missing kubeconfig must fail")
	}

	cfgPath := filepath.Join(t.TempDir(), "config")
	kubeconfig := "apiVersion: v1\nkind: Config\nclusters:\n- name: c\n  cluster:\n    server: https://127.0.0.1:6443\ncontexts:\n- name: c\n  context:\n    cluster: c\n    user: u\ncurrent-context: c\nusers:\n- name: u\n  user:\n    token: t\n"
	if err := os.WriteFile(cfgPath, []byte(kubeconfig), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("KUBECONFIG", cfgPath)
	if kc, err := d.newKube(); err != nil || kc == nil {
		t.Fatalf("newKube: %v %v", kc, err)
	}
}
