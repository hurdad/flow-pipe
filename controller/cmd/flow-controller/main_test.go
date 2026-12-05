package main

import (
	"context"
	"errors"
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
	"github.com/hurdad/flow-pipe/controller/internal/store"
)

type stubWatch struct{ ch chan store.WatchEvent }

func (w stubWatch) Events() <-chan store.WatchEvent { return w.ch }
func (w stubWatch) Stop()                           {}
func (w stubWatch) Err() error                      { return nil }

type stubStore struct {
	listErr error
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
func (s *stubStore) Close() error                                                       { s.closed.Store(true); return nil }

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
	cfg.RuntimeAllowedImagePrefixes = []string{"img/"}
	cfg.RuntimeAllowedImagePullSecrets = []string{"sec"}
	cfg.RuntimeAllowedRuntimeClasses = []string{"rc"}
	p := runtimePolicy(cfg)
	if p.AllowedServiceAccounts[0] != "sa" || p.DefaultServiceAccount != "def" || p.AllowedImagePrefixes[0] != "img/" ||
		p.AllowedImagePullSecrets[0] != "sec" || p.AllowedRuntimeClasses[0] != "rc" {
		t.Fatalf("policy: %+v", p)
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
