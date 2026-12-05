package observability

import (
	"bytes"
	"context"
	"log/slog"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/metric"
	collectormetrics "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	collectortrace "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	"google.golang.org/grpc"

	"github.com/hurdad/flow-pipe/api/internal/config"
)

// fakeCollector is a minimal OTLP/gRPC collector that counts export calls.
type fakeCollector struct {
	collectortrace.UnimplementedTraceServiceServer
	traces  atomic.Int32
	metrics atomic.Int32
}

func (c *fakeCollector) Export(context.Context, *collectortrace.ExportTraceServiceRequest) (*collectortrace.ExportTraceServiceResponse, error) {
	c.traces.Add(1)
	return &collectortrace.ExportTraceServiceResponse{}, nil
}

type metricsService struct {
	collectormetrics.UnimplementedMetricsServiceServer
	c *fakeCollector
}

func (m metricsService) Export(context.Context, *collectormetrics.ExportMetricsServiceRequest) (*collectormetrics.ExportMetricsServiceResponse, error) {
	m.c.metrics.Add(1)
	return &collectormetrics.ExportMetricsServiceResponse{}, nil
}

func startCollector(t *testing.T) (*fakeCollector, string) {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	c := &fakeCollector{}
	srv := grpc.NewServer()
	collectortrace.RegisterTraceServiceServer(srv, c)
	collectormetrics.RegisterMetricsServiceServer(srv, metricsService{c: c})
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)
	return c, lis.Addr().String()
}

// restoreGlobals puts the global OTel providers and slog default back after a
// test that calls Setup.
func restoreGlobals(t *testing.T) {
	t.Helper()
	tp, mp, def := otel.GetTracerProvider(), otel.GetMeterProvider(), slog.Default()
	t.Cleanup(func() {
		otel.SetTracerProvider(tp)
		otel.SetMeterProvider(mp)
		slog.SetDefault(def)
	})
}

func TestSetupDisabledInstallsNoopProviders(t *testing.T) {
	restoreGlobals(t)

	shutdown, lg, err := Setup(context.Background(), config.Config{LogLevel: "warn"})
	if err != nil {
		t.Fatalf("Setup: %v", err)
	}
	if lg.slog == nil {
		t.Fatal("Setup returned a logger without a handler")
	}
	if !slog.Default().Enabled(context.Background(), slog.LevelWarn) || slog.Default().Enabled(context.Background(), slog.LevelInfo) {
		t.Fatal("log level from config was not applied to the default logger")
	}

	_, span := Tracer("test").Start(context.Background(), "op")
	if span.SpanContext().IsValid() {
		t.Fatal("expected a noop tracer when observability is disabled")
	}
	span.End()

	if err := shutdown(context.Background()); err != nil {
		t.Fatalf("shutdown: %v", err)
	}
}

func TestSetupEnabledExportsToCollector(t *testing.T) {
	restoreGlobals(t)
	collector, addr := startCollector(t)

	shutdown, _, err := Setup(context.Background(), config.Config{
		ObservabilityEnabled: true,
		OTLPEndpoint:         addr,
		ServiceName:          "flow-api-test",
	})
	if err != nil {
		t.Fatalf("Setup: %v", err)
	}

	_, span := Tracer("test").Start(context.Background(), "op")
	if !span.SpanContext().IsValid() {
		t.Fatal("expected a recording span when observability is enabled")
	}
	span.End()

	counter, err := otel.Meter("test").Int64Counter("test_counter")
	if err != nil {
		t.Fatalf("counter: %v", err)
	}
	counter.Add(context.Background(), 1, metric.WithAttributes())

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := shutdown(ctx); err != nil {
		t.Fatalf("shutdown: %v", err)
	}
	if collector.traces.Load() == 0 {
		t.Error("no traces reached the collector")
	}
	if collector.metrics.Load() == 0 {
		t.Error("no metrics reached the collector")
	}
}

func TestShutdownReportsExportFailure(t *testing.T) {
	restoreGlobals(t)

	// Nothing listens here, so the final flush on shutdown cannot succeed
	// before the (already expired) deadline.
	shutdown, _, err := Setup(context.Background(), config.Config{
		ObservabilityEnabled: true,
		OTLPEndpoint:         "127.0.0.1:1",
		ServiceName:          "flow-api-test",
	})
	if err != nil {
		t.Fatalf("Setup: %v", err)
	}
	_, span := Tracer("test").Start(context.Background(), "op")
	span.End()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := shutdown(ctx); err == nil {
		t.Fatal("expected shutdown to report the failed flush")
	}
}

func TestParseLogLevel(t *testing.T) {
	cases := map[string]slog.Level{
		"debug":   slog.LevelDebug,
		"DEBUG":   slog.LevelDebug,
		"warn":    slog.LevelWarn,
		"warning": slog.LevelWarn,
		"error":   slog.LevelError,
		"info":    slog.LevelInfo,
		"":        slog.LevelInfo,
		"bogus":   slog.LevelInfo,
	}
	for in, want := range cases {
		if got := parseLogLevel(in); got != want {
			t.Errorf("parseLogLevel(%q) = %v, want %v", in, got, want)
		}
	}
}

func TestLoggerWritesLevels(t *testing.T) {
	var buf bytes.Buffer
	lg := Logger{slog: slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))}
	ctx := context.Background()

	lg.Info(ctx, "hello", slog.String("k", "v"))
	lg.Warn(ctx, "careful")
	lg.Error(ctx, "broken")

	out := buf.String()
	for _, want := range []string{"level=INFO msg=hello k=v", "level=WARN msg=careful", "level=ERROR msg=broken"} {
		if !strings.Contains(out, want) {
			t.Errorf("log output missing %q:\n%s", want, out)
		}
	}

	// The zero Logger must be safe to use.
	Logger{}.Info(ctx, "dropped")
}
