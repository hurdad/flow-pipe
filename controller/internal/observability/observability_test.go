package observability

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"
	"time"

	"go.opentelemetry.io/otel"
	metricnoop "go.opentelemetry.io/otel/metric/noop"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	tracenoop "go.opentelemetry.io/otel/trace/noop"

	"github.com/hurdad/flow-pipe/controller/internal/config"
)

func TestParseLogLevel(t *testing.T) {
	cases := map[string]slog.Level{
		"debug": slog.LevelDebug, "DEBUG": slog.LevelDebug,
		"warn": slog.LevelWarn, "warning": slog.LevelWarn,
		"error": slog.LevelError,
		"info":  slog.LevelInfo, "": slog.LevelInfo, "bogus": slog.LevelInfo,
	}
	for in, want := range cases {
		if got := parseLogLevel(in); got != want {
			t.Fatalf("%q: got %v want %v", in, got, want)
		}
	}
}

func TestLoggerWritesAtEachLevel(t *testing.T) {
	var buf bytes.Buffer
	l := Logger{slog: slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))}
	ctx := context.Background()

	l.Debug(ctx, "d-msg", slog.String("k", "v"))
	l.Info(ctx, "i-msg")
	l.Warn(ctx, "w-msg")
	l.Error(ctx, "e-msg")

	out := buf.String()
	for _, want := range []string{"level=DEBUG msg=d-msg k=v", "level=INFO msg=i-msg", "level=WARN msg=w-msg", "level=ERROR msg=e-msg"} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q in:\n%s", want, out)
		}
	}
}

func TestZeroLoggerIsSafe(t *testing.T) {
	var l Logger
	l.Info(context.Background(), "dropped") // must not panic
}

func TestSetupDisabledInstallsNoopProviders(t *testing.T) {
	shutdown, lg, err := Setup(context.Background(), config.Config{LogLevel: "debug"})
	if err != nil {
		t.Fatalf("Setup: %v", err)
	}
	if lg.slog == nil {
		t.Fatal("expected a logger")
	}
	if !lg.slog.Enabled(context.Background(), slog.LevelDebug) {
		t.Fatal("log level from config not applied")
	}
	if _, ok := otel.GetTracerProvider().(tracenoop.TracerProvider); !ok {
		t.Fatalf("tracer provider: %T", otel.GetTracerProvider())
	}
	if _, ok := otel.GetMeterProvider().(metricnoop.MeterProvider); !ok {
		t.Fatalf("meter provider: %T", otel.GetMeterProvider())
	}
	if err := shutdown(context.Background()); err != nil {
		t.Fatalf("noop shutdown: %v", err)
	}
	if Tracer("x") == nil {
		t.Fatal("Tracer returned nil")
	}
}

func TestSetupEnabledInstallsSDKProviders(t *testing.T) {
	t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "")
	shutdown, _, err := Setup(context.Background(), config.Config{
		ObservabilityEnabled: true,
		ServiceName:          "flow-controller-test",
		// Nothing listens here; exporters connect lazily.
		OTLPEndpoint: "127.0.0.1:1",
	})
	if err != nil {
		t.Fatalf("Setup: %v", err)
	}
	t.Cleanup(func() {
		otel.SetTracerProvider(tracenoop.NewTracerProvider())
		otel.SetMeterProvider(metricnoop.NewMeterProvider())
	})

	if _, ok := otel.GetTracerProvider().(*sdktrace.TracerProvider); !ok {
		t.Fatalf("tracer provider: %T", otel.GetTracerProvider())
	}
	if _, ok := otel.GetMeterProvider().(*sdkmetric.MeterProvider); !ok {
		t.Fatalf("meter provider: %T", otel.GetMeterProvider())
	}

	// The final metric export cannot reach the collector, so shutdown reports
	// an error once the deadline passes; it must not hang.
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- shutdown(ctx) }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("shutdown hung")
	}
}

func TestSetupEnabledRejectsInvalidResourceAttributes(t *testing.T) {
	t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "not-a-key-value-pair")
	_, _, err := Setup(context.Background(), config.Config{ObservabilityEnabled: true, OTLPEndpoint: "127.0.0.1:1"})
	if err == nil || !strings.Contains(err.Error(), "resource") {
		t.Fatalf("expected resource error, got %v", err)
	}
}
