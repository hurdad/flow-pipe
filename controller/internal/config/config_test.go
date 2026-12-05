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
