package config

import (
	"flag"
	"os"
	"reflect"
	"testing"
)

// withArgs runs Load against a fresh global FlagSet and the given argv, since
// Load registers its flags on flag.CommandLine.
func withArgs(t *testing.T, args ...string) Config {
	t.Helper()
	oldArgs, oldFlags := os.Args, flag.CommandLine
	t.Cleanup(func() { os.Args, flag.CommandLine = oldArgs, oldFlags })

	os.Args = append([]string{"flow-api"}, args...)
	flag.CommandLine = flag.NewFlagSet("flow-api", flag.ContinueOnError)
	return Load()
}

func clearEnv(t *testing.T) {
	t.Helper()
	for _, k := range []string{
		"FLOW_GRPC_ADDR", "FLOW_HTTP_ADDR", "ETCD_ENDPOINTS", "OTEL_EXPORTER_OTLP_ENDPOINT",
		"OTEL_SERVICE_NAME", "FLOW_OBSERVABILITY_ENABLED", "FLOW_LOG_LEVEL", "FLOW_AUTH_ENABLED",
		"FLOW_API_KEY", "FLOW_HTTP_TLS_ENABLED", "FLOW_HTTP_TLS_CERT", "FLOW_HTTP_TLS_KEY",
		"FLOW_GRPC_TLS_ENABLED", "FLOW_GRPC_TLS_CERT", "FLOW_GRPC_TLS_KEY", "FLOW_GRPC_TLS_SERVER_NAME",
		"FLOW_API_KEY_FILE", "FLOW_API_MAX_FLOW_VERSIONS",
	} {
		t.Setenv(k, "")
	}
}

func TestLoadDefaults(t *testing.T) {
	clearEnv(t)
	got := withArgs(t)
	want := Config{
		GRPCAddr:        ":9090",
		HTTPAddr:        ":8080",
		EtcdEndpoints:   []string{"http://127.0.0.1:2379"},
		OTLPEndpoint:    "localhost:4317",
		ServiceName:     "flow-api",
		LogLevel:        "info",
		MaxFlowVersions: DefaultMaxFlowVersions,
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("defaults:\n got  %+v\n want %+v", got, want)
	}
}

func TestLoadFromEnv(t *testing.T) {
	clearEnv(t)
	t.Setenv("FLOW_GRPC_ADDR", ":1")
	t.Setenv("FLOW_HTTP_ADDR", ":2")
	t.Setenv("ETCD_ENDPOINTS", "http://a:2379,,http://b:2379")
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "otel:4317")
	t.Setenv("OTEL_SERVICE_NAME", "svc")
	t.Setenv("FLOW_OBSERVABILITY_ENABLED", "yes")
	t.Setenv("FLOW_LOG_LEVEL", "debug")
	t.Setenv("FLOW_AUTH_ENABLED", "TRUE")
	t.Setenv("FLOW_API_KEY", "k, k2")
	t.Setenv("FLOW_API_KEY_FILE", "/keys")
	t.Setenv("FLOW_API_MAX_FLOW_VERSIONS", "7")
	t.Setenv("FLOW_HTTP_TLS_ENABLED", "1")
	t.Setenv("FLOW_HTTP_TLS_CERT", "h.crt")
	t.Setenv("FLOW_HTTP_TLS_KEY", "h.key")
	t.Setenv("FLOW_GRPC_TLS_ENABLED", "t")
	t.Setenv("FLOW_GRPC_TLS_CERT", "g.crt")
	t.Setenv("FLOW_GRPC_TLS_KEY", "g.key")
	t.Setenv("FLOW_GRPC_TLS_SERVER_NAME", "api.local")

	got := withArgs(t)
	want := Config{
		GRPCAddr:             ":1",
		HTTPAddr:             ":2",
		EtcdEndpoints:        []string{"http://a:2379", "http://b:2379"},
		OTLPEndpoint:         "otel:4317",
		ServiceName:          "svc",
		ObservabilityEnabled: true,
		LogLevel:             "debug",
		AuthEnabled:          true,
		APIKeys:              []string{"k", "k2"},
		APIKeyFile:           "/keys",
		MaxFlowVersions:      7,
		HTTPTLSEnabled:       true,
		HTTPTLSCertFile:      "h.crt",
		HTTPTLSKeyFile:       "h.key",
		GRPCTLSEnabled:       true,
		GRPCTLSCertFile:      "g.crt",
		GRPCTLSKeyFile:       "g.key",
		GRPCTLSServerName:    "api.local",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("env:\n got  %+v\n want %+v", got, want)
	}
}

func TestLoadFlagsOverrideEnv(t *testing.T) {
	clearEnv(t)
	t.Setenv("FLOW_GRPC_ADDR", ":1")
	got := withArgs(t, "-grpc-addr", ":7", "-auth-enabled", "-etcd", "e1", "-max-flow-versions", "0", "-api-key-file", "f")
	if got.GRPCAddr != ":7" || !got.AuthEnabled || !reflect.DeepEqual(got.EtcdEndpoints, []string{"e1"}) || got.MaxFlowVersions != 0 || got.APIKeyFile != "f" {
		t.Fatalf("flags did not override env: %+v", got)
	}
}

func TestEnvBoolOrDefault(t *testing.T) {
	cases := []struct {
		val  string
		def  bool
		want bool
	}{
		{"", true, true},
		{"", false, false},
		{"y", false, true},
		{"No", true, false},
		{"F", true, false},
		{"0", true, false},
		{"maybe", true, true},
		{"maybe", false, false},
	}
	for _, tc := range cases {
		t.Setenv("FP_TEST_BOOL", tc.val)
		if got := envBoolOrDefault("FP_TEST_BOOL", tc.def); got != tc.want {
			t.Errorf("envBoolOrDefault(%q, %v) = %v, want %v", tc.val, tc.def, got, tc.want)
		}
	}
}

func TestSplitComma(t *testing.T) {
	if got := splitComma(""); len(got) != 0 {
		t.Errorf("splitComma(\"\") = %v", got)
	}
	if got := splitComma("a,,b,"); !reflect.DeepEqual(got, []string{"a", "b"}) {
		t.Errorf("splitComma = %v", got)
	}
}

func TestEnvIntOrDefault(t *testing.T) {
	cases := []struct {
		val  string
		want int
	}{{"", 5}, {"3", 3}, {" 0 ", 0}, {"-1", -1}, {"x", 5}}
	for _, tc := range cases {
		t.Setenv("FP_TEST_INT", tc.val)
		if got := envIntOrDefault("FP_TEST_INT", 5); got != tc.want {
			t.Errorf("envIntOrDefault(%q) = %d, want %d", tc.val, got, tc.want)
		}
	}
}

func TestSplitKeys(t *testing.T) {
	if got := SplitKeys(""); got != nil {
		t.Errorf("SplitKeys(\"\") = %v, want nil", got)
	}
	if got := SplitKeys("  , ,"); got != nil {
		t.Errorf("SplitKeys(blank) = %v, want nil", got)
	}
	in := "# rotated 2026-12\nnew-key\n\n old-key , other\n# legacy,commented\n"
	if got := SplitKeys(in); !reflect.DeepEqual(got, []string{"new-key", "old-key", "other"}) {
		t.Errorf("SplitKeys = %v", got)
	}
}
