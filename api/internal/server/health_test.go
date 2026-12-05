package server

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.opentelemetry.io/otel"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"

	"github.com/hurdad/flow-pipe/api/internal/config"
	flowpipev1 "github.com/hurdad/flow-pipe/gen/go/flowpipe/v1"
)

// Health endpoints work without credentials even with auth enabled, and
// follow etcd reachability.
func TestHealthEndpoints(t *testing.T) {
	oldInterval := healthCheckInterval
	healthCheckInterval = 20 * time.Millisecond
	t.Cleanup(func() { healthCheckInterval = oldInterval })

	cfg := config.Config{
		GRPCAddr:    freeAddr(t),
		HTTPAddr:    freeAddr(t),
		AuthEnabled: true,
		APIKeys:     []string{"secret"},
	}
	st := newMemStore()
	startServer(t, cfg, st)

	base := "http://" + cfg.HTTPAddr
	client := &http.Client{Timeout: 10 * time.Second}

	conn, err := grpc.NewClient(cfg.GRPCAddr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()
	hc := healthpb.NewHealthClient(conn)

	// waitHealth polls the gRPC health service (no API key) for want.
	waitHealth := func(service string, want healthpb.HealthCheckResponse_ServingStatus) {
		t.Helper()
		deadline := time.Now().Add(10 * time.Second)
		for {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			resp, err := hc.Check(ctx, &healthpb.HealthCheckRequest{Service: service})
			cancel()
			if err == nil && resp.GetStatus() == want {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("health(%q) = %v, %v; want %v", service, resp, err, want)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}

	waitHealth("", healthpb.HealthCheckResponse_SERVING)
	waitHealth(flowpipev1.FlowService_ServiceDesc.ServiceName, healthpb.HealthCheckResponse_SERVING)
	if code, body := doHTTP(t, client, http.MethodGet, base+"/healthz", "", ""); code != http.StatusOK || body != "ok\n" {
		t.Fatalf("/healthz: %d %q", code, body)
	}
	if code, _ := doHTTP(t, client, http.MethodGet, base+"/readyz", "", ""); code != http.StatusOK {
		t.Fatalf("/readyz with etcd up: %d", code)
	}
	// The API itself still needs the key.
	if code, _ := doHTTP(t, client, http.MethodGet, base+"/v1/flows", "", ""); code != http.StatusUnauthorized {
		t.Fatalf("/v1/flows without key: %d", code)
	}

	st.setPingErr(errors.New("etcd down"))
	waitHealth("", healthpb.HealthCheckResponse_NOT_SERVING)
	if code, _ := doHTTP(t, client, http.MethodGet, base+"/healthz", "", ""); code != http.StatusOK {
		t.Fatalf("/healthz must stay 200 (liveness): %d", code)
	}
	if code, body := doHTTP(t, client, http.MethodGet, base+"/readyz", "", ""); code != http.StatusServiceUnavailable || !strings.Contains(body, "etcd unreachable") {
		t.Fatalf("/readyz with etcd down: %d %q", code, body)
	}

	st.setPingErr(nil)
	waitHealth("", healthpb.HealthCheckResponse_SERVING)
}

// Metrics are labelled with the matched route template, or a fixed label,
// never the raw request path.
func TestHTTPMetricsRouteLabel(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	oldProvider := otel.GetMeterProvider()
	otel.SetMeterProvider(provider)
	t.Cleanup(func() {
		otel.SetMeterProvider(oldProvider)
		_ = provider.Shutdown(context.Background())
	})

	// Nothing listens on GRPCAddr: matched API routes fail upstream (5xx),
	// which is fine here: only the labels matter.
	h, err := NewHTTPServer(config.Config{GRPCAddr: freeAddr(t), AuthEnabled: true, APIKeys: []string{"k"}}, newMemStore())
	if err != nil {
		t.Fatalf("NewHTTPServer: %v", err)
	}
	serve := func(path, token string) int {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		rec := httptest.NewRecorder()
		h.server.Handler.ServeHTTP(rec, req.WithContext(ctx))
		return rec.Code
	}
	serve("/v1/flows/secret-flow-name", "k")
	serve("/no/such/random-path-123", "k")
	if code := serve("/v1/flows/unauth-path", ""); code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", code)
	}
	serve("/healthz", "")

	var rm metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &rm); err != nil {
		t.Fatalf("collect: %v", err)
	}
	routes := map[string]bool{}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != "flow_api_http_requests_total" {
				continue
			}
			for _, dp := range m.Data.(metricdata.Sum[int64]).DataPoints {
				v, _ := dp.Attributes.Value("http.route")
				routes[v.AsString()] = true
			}
		}
	}
	for _, want := range []string{"/v1/flows/{name=*}", unmatchedRoute, "/healthz"} {
		if !routes[want] {
			t.Errorf("missing route label %q in %v", want, routes)
		}
	}
	for r := range routes {
		if strings.Contains(r, "secret-flow-name") || strings.Contains(r, "random-path") || strings.Contains(r, "unauth-path") {
			t.Errorf("raw path leaked into a metric label: %q", r)
		}
	}
}

func TestAPIKeyRotationAndFile(t *testing.T) {
	file := filepath.Join(t.TempDir(), "keys")
	if err := os.WriteFile(file, []byte("# current\nfile-key\n\nnext-key, other-key\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	a, err := newAuthenticator(config.Config{AuthEnabled: true, APIKeys: []string{"env-key"}, APIKeyFile: file})
	if err != nil {
		t.Fatalf("newAuthenticator: %v", err)
	}
	for _, k := range []string{"env-key", "file-key", "next-key", "other-key"} {
		if !a.matches(k) {
			t.Errorf("key %q not accepted", k)
		}
	}
	for _, k := range []string{"", "env", "env-key2", "# current", "file-key\n"} {
		if a.matches(k) {
			t.Errorf("key %q accepted", k)
		}
	}

	// A file alone is enough.
	if _, err := newAuthenticator(config.Config{AuthEnabled: true, APIKeyFile: file}); err != nil {
		t.Fatalf("file-only keys: %v", err)
	}
	// An empty file with no inline key is an error.
	empty := filepath.Join(t.TempDir(), "empty")
	if err := os.WriteFile(empty, []byte("# nothing\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := newAuthenticator(config.Config{AuthEnabled: true, APIKeyFile: empty}); err == nil {
		t.Fatal("expected error for a key file without keys")
	}

	// Health checks skip auth; other methods do not.
	ctx := context.Background()
	if err := a.check(ctx, "/grpc.health.v1.Health/Check"); err != nil {
		t.Errorf("health check needs no key: %v", err)
	}
	if err := a.check(ctx, "/flowpipe.v1.FlowService/ListFlows"); err == nil {
		t.Error("API method without key accepted")
	}
}
