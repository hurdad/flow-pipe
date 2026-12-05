package config

import (
	"flag"
	"io"
	"reflect"
	"testing"
	"time"
)

func newFlagSet() *flag.FlagSet {
	fs := flag.NewFlagSet("test", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	return fs
}

func TestLoadDefaults(t *testing.T) {
	for _, k := range []string{
		"ETCD_ENDPOINTS", "OTEL_EXPORTER_OTLP_ENDPOINT", "OTEL_SERVICE_NAME",
		"FLOW_OBSERVABILITY_ENABLED", "FLOW_LOG_LEVEL", "FLOW_CONTROLLER_WORKER_COUNT",
		"FLOW_PIPE_RUNTIME_NAMESPACE", "POD_NAMESPACE",
		"FLOW_CONTROLLER_LEADER_ELECTION_ENABLED", "FLOW_CONTROLLER_LEADER_ELECTION_NAMESPACE",
		"FLOW_CONTROLLER_LEADER_ELECTION_NAME", "FLOW_CONTROLLER_LEADER_ELECTION_LEASE_DURATION",
		"FLOW_CONTROLLER_LEADER_ELECTION_RENEW_DEADLINE", "FLOW_CONTROLLER_LEADER_ELECTION_RETRY_PERIOD",
		"FLOW_CONTROLLER_RUNTIME_ALLOWED_SERVICE_ACCOUNTS", "FLOW_CONTROLLER_RUNTIME_DEFAULT_SERVICE_ACCOUNT",
		"FLOW_CONTROLLER_RUNTIME_ALLOWED_IMAGE_PREFIXES", "FLOW_CONTROLLER_RUNTIME_ALLOWED_IMAGE_PULL_SECRETS",
		"FLOW_CONTROLLER_RUNTIME_ALLOWED_RUNTIME_CLASSES", "FLOW_CONTROLLER_RESYNC_INTERVAL",
		"FLOW_CONTROLLER_RECONCILE_TIMEOUT", "FLOW_CONTROLLER_RUNTIME_DEFAULT_IMAGE",
		"FLOW_CONTROLLER_RUNTIME_RESERVED_LABEL_KEYS", "FLOW_CONTROLLER_RUNTIME_DENIED_ENV_PREFIXES",
		"FLOW_CONTROLLER_RUNTIME_TMP_SIZE_LIMIT", "FLOW_CONTROLLER_RUNTIME_TERMINATION_GRACE_PERIOD",
		"FLOW_CONTROLLER_HEALTH_ADDR",
	} {
		t.Setenv(k, "")
	}

	got := load(newFlagSet(), nil)
	want := Config{
		EtcdEndpoints:               []string{"http://127.0.0.1:2379"},
		OTLPEndpoint:                "localhost:4317",
		ServiceName:                 "flow-controller",
		RuntimeNamespace:            "default",
		ObservabilityEnabled:        false,
		LogLevel:                    "info",
		WorkerCount:                 1,
		LeaderElectionEnabled:       true,
		LeaderElectionName:          "flow-controller",
		LeaderElectionNamespace:     "default",
		LeaderElectionLeaseDuration: 30 * time.Second,
		LeaderElectionRenewDeadline: 20 * time.Second,
		LeaderElectionRetryPeriod:   5 * time.Second,
		// Restrictive runtime policy by default.
		RuntimeAllowedServiceAccounts:  []string{},
		RuntimeAllowedImagePrefixes:    []string{},
		RuntimeAllowedImagePullSecrets: []string{},
		RuntimeAllowedRuntimeClasses:   []string{},
		RuntimeReservedLabelKeys:       []string{},
		RuntimeDeniedEnvPrefixes:       []string{},
		RuntimeTmpSizeLimit:            "1Gi",
		RuntimeTerminationGracePeriod:  30 * time.Second,
		ResyncInterval:                 10 * time.Minute,
		ReconcileTimeout:               60 * time.Second,
		HealthAddr:                     ":8081",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("defaults mismatch\n got: %+v\nwant: %+v", got, want)
	}
}

func TestLoadFromEnv(t *testing.T) {
	t.Setenv("ETCD_ENDPOINTS", "http://a:2379,,http://b:2379")
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "collector:4317")
	t.Setenv("OTEL_SERVICE_NAME", "ctl")
	t.Setenv("FLOW_OBSERVABILITY_ENABLED", "yes")
	t.Setenv("FLOW_LOG_LEVEL", "debug")
	t.Setenv("FLOW_CONTROLLER_WORKER_COUNT", "4")
	t.Setenv("POD_NAMESPACE", "pods")
	t.Setenv("FLOW_PIPE_RUNTIME_NAMESPACE", "")
	t.Setenv("FLOW_CONTROLLER_LEADER_ELECTION_ENABLED", "off-is-not-a-bool")
	t.Setenv("FLOW_CONTROLLER_LEADER_ELECTION_NAMESPACE", "")
	t.Setenv("FLOW_CONTROLLER_LEADER_ELECTION_NAME", "lease")
	t.Setenv("FLOW_CONTROLLER_LEADER_ELECTION_LEASE_DURATION", "1m")
	t.Setenv("FLOW_CONTROLLER_LEADER_ELECTION_RENEW_DEADLINE", "not-a-duration")
	t.Setenv("FLOW_CONTROLLER_LEADER_ELECTION_RETRY_PERIOD", "2s")

	got := load(newFlagSet(), nil)

	if !reflect.DeepEqual(got.EtcdEndpoints, []string{"http://a:2379", "http://b:2379"}) {
		t.Fatalf("etcd endpoints: %v", got.EtcdEndpoints)
	}
	if got.OTLPEndpoint != "collector:4317" || got.ServiceName != "ctl" || got.LogLevel != "debug" {
		t.Fatalf("string fields: %+v", got)
	}
	if !got.ObservabilityEnabled {
		t.Fatal("expected observability enabled")
	}
	if got.WorkerCount != 4 {
		t.Fatalf("worker count: %d", got.WorkerCount)
	}
	// FLOW_PIPE_RUNTIME_NAMESPACE unset falls back to POD_NAMESPACE.
	if got.RuntimeNamespace != "pods" || got.LeaderElectionNamespace != "pods" {
		t.Fatalf("namespaces: runtime=%q lease=%q", got.RuntimeNamespace, got.LeaderElectionNamespace)
	}
	// Unparseable bool keeps the default (true).
	if !got.LeaderElectionEnabled {
		t.Fatal("invalid bool should keep default true")
	}
	if got.LeaderElectionName != "lease" {
		t.Fatalf("lease name: %q", got.LeaderElectionName)
	}
	if got.LeaderElectionLeaseDuration != time.Minute {
		t.Fatalf("lease duration: %v", got.LeaderElectionLeaseDuration)
	}
	// Unparseable duration keeps the default.
	if got.LeaderElectionRenewDeadline != 20*time.Second {
		t.Fatalf("renew deadline: %v", got.LeaderElectionRenewDeadline)
	}
	if got.LeaderElectionRetryPeriod != 2*time.Second {
		t.Fatalf("retry period: %v", got.LeaderElectionRetryPeriod)
	}
}

func TestLoadFlagsOverrideEnvAndClampWorkers(t *testing.T) {
	t.Setenv("FLOW_CONTROLLER_WORKER_COUNT", "not-an-int")
	t.Setenv("FLOW_PIPE_RUNTIME_NAMESPACE", "from-env")

	got := load(newFlagSet(), []string{
		"-etcd", "http://flag:2379",
		"-worker-count", "0",
		"-leader-election-enabled=false",
		"-observability-enabled=false",
		"-runtime-namespace", "from-flag",
	})

	if !reflect.DeepEqual(got.EtcdEndpoints, []string{"http://flag:2379"}) {
		t.Fatalf("etcd endpoints: %v", got.EtcdEndpoints)
	}
	if got.WorkerCount != 1 {
		t.Fatalf("worker count < 1 must clamp to 1, got %d", got.WorkerCount)
	}
	if got.LeaderElectionEnabled {
		t.Fatal("flag should disable leader election")
	}
	if got.RuntimeNamespace != "from-flag" {
		t.Fatalf("runtime namespace: %q", got.RuntimeNamespace)
	}
}

func TestEnvBoolOrDefault(t *testing.T) {
	cases := map[string]bool{"1": true, "TRUE": true, "t": true, "Yes": true, "y": true,
		"0": false, "false": false, "F": false, "no": false, "n": false}
	for v, want := range cases {
		t.Setenv("CFG_TEST_BOOL", v)
		if got := envBoolOrDefault("CFG_TEST_BOOL", !want); got != want {
			t.Fatalf("%q: got %v want %v", v, got, want)
		}
	}
	t.Setenv("CFG_TEST_BOOL", "maybe")
	if !envBoolOrDefault("CFG_TEST_BOOL", true) || envBoolOrDefault("CFG_TEST_BOOL", false) {
		t.Fatal("unrecognised value must return the default")
	}
}

func TestSplitComma(t *testing.T) {
	if got := splitComma(""); len(got) != 0 {
		t.Fatalf("empty: %v", got)
	}
	if got := splitComma("a,,b,"); !reflect.DeepEqual(got, []string{"a", "b"}) {
		t.Fatalf("got %v", got)
	}
}

func TestLoadRuntimePolicyAndTimings(t *testing.T) {
	t.Setenv("FLOW_CONTROLLER_RUNTIME_ALLOWED_SERVICE_ACCOUNTS", "flow-runner, batch-runner")
	t.Setenv("FLOW_CONTROLLER_RUNTIME_DEFAULT_SERVICE_ACCOUNT", "flow-default")
	t.Setenv("FLOW_CONTROLLER_RUNTIME_ALLOWED_IMAGE_PREFIXES", "ghcr.io/acme/")
	t.Setenv("FLOW_CONTROLLER_RUNTIME_ALLOWED_IMAGE_PULL_SECRETS", "*")
	t.Setenv("FLOW_CONTROLLER_RUNTIME_ALLOWED_RUNTIME_CLASSES", "gvisor")
	t.Setenv("FLOW_CONTROLLER_RESYNC_INTERVAL", "5m")
	t.Setenv("FLOW_CONTROLLER_RECONCILE_TIMEOUT", "15s")

	got := load(newFlagSet(), []string{"-reconcile-timeout=20s", "-runtime-allowed-runtime-classes=kata,gvisor"})

	if !reflect.DeepEqual(got.RuntimeAllowedServiceAccounts, []string{"flow-runner", "batch-runner"}) {
		t.Fatalf("allowed service accounts: %q", got.RuntimeAllowedServiceAccounts)
	}
	if got.RuntimeDefaultServiceAccount != "flow-default" {
		t.Fatalf("default service account: %q", got.RuntimeDefaultServiceAccount)
	}
	if !reflect.DeepEqual(got.RuntimeAllowedImagePrefixes, []string{"ghcr.io/acme/"}) ||
		!reflect.DeepEqual(got.RuntimeAllowedImagePullSecrets, []string{"*"}) ||
		!reflect.DeepEqual(got.RuntimeAllowedRuntimeClasses, []string{"kata", "gvisor"}) {
		t.Fatalf("allow-lists: %+v", got)
	}
	if got.ResyncInterval != 5*time.Minute || got.ReconcileTimeout != 20*time.Second {
		t.Fatalf("timings: resync=%v reconcile=%v", got.ResyncInterval, got.ReconcileTimeout)
	}
}

func TestLoadRuntimePodSettingsAndHealth(t *testing.T) {
	t.Setenv("FLOW_CONTROLLER_RUNTIME_DEFAULT_IMAGE", "ghcr.io/acme/runtime:1")
	t.Setenv("FLOW_CONTROLLER_RUNTIME_RESERVED_LABEL_KEYS", "team, acme.io/")
	t.Setenv("FLOW_CONTROLLER_RUNTIME_DENIED_ENV_PREFIXES", "AWS_,GOOGLE_")
	t.Setenv("FLOW_CONTROLLER_RUNTIME_TMP_SIZE_LIMIT", "256Mi")
	t.Setenv("FLOW_CONTROLLER_RUNTIME_TERMINATION_GRACE_PERIOD", "45s")
	t.Setenv("FLOW_CONTROLLER_HEALTH_ADDR", "")

	got := load(newFlagSet(), []string{"-health-addr=127.0.0.1:9000", "-runtime-termination-grace-period=1m"})
	if got.RuntimeDefaultImage != "ghcr.io/acme/runtime:1" || got.RuntimeTmpSizeLimit != "256Mi" {
		t.Fatalf("strings: %+v", got)
	}
	if !reflect.DeepEqual(got.RuntimeReservedLabelKeys, []string{"team", "acme.io/"}) ||
		!reflect.DeepEqual(got.RuntimeDeniedEnvPrefixes, []string{"AWS_", "GOOGLE_"}) {
		t.Fatalf("lists: %q %q", got.RuntimeReservedLabelKeys, got.RuntimeDeniedEnvPrefixes)
	}
	if got.RuntimeTerminationGracePeriod != time.Minute || got.HealthAddr != "127.0.0.1:9000" {
		t.Fatalf("grace=%v health=%q", got.RuntimeTerminationGracePeriod, got.HealthAddr)
	}
}
