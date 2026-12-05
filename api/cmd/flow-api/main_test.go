package main

import (
	"context"
	"log/slog"
	"net"
	"net/http"
	"testing"
	"time"

	"go.opentelemetry.io/otel"

	"github.com/hurdad/flow-pipe/api/internal/config"
)

func freeAddr(t *testing.T) string {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	addr := lis.Addr().String()
	_ = lis.Close()
	return addr
}

// run calls observability.Setup, which replaces process-wide defaults.
func restoreGlobals(t *testing.T) {
	t.Helper()
	tp, mp, def := otel.GetTracerProvider(), otel.GetMeterProvider(), slog.Default()
	t.Cleanup(func() {
		otel.SetTracerProvider(tp)
		otel.SetMeterProvider(mp)
		slog.SetDefault(def)
	})
}

func TestRunServesUntilCancelled(t *testing.T) {
	restoreGlobals(t)
	cfg := config.Config{
		GRPCAddr: freeAddr(t),
		HTTPAddr: freeAddr(t),
		// etcd is dialled lazily; requests are not made in this test.
		EtcdEndpoints: []string{"http://127.0.0.1:1"},
		LogLevel:      "error",
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- run(ctx, cfg) }()

	// Wait until the HTTP gateway answers, then shut down.
	deadline := time.Now().Add(10 * time.Second)
	for {
		resp, err := http.Get("http://" + cfg.HTTPAddr + "/v1/does-not-exist")
		if err == nil {
			_ = resp.Body.Close()
			break
		}
		if time.Now().After(deadline) {
			cancel()
			t.Fatalf("server never came up: %v", err)
		}
		time.Sleep(20 * time.Millisecond)
	}
	cancel()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("run returned %v after cancel", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("run did not return after cancel")
	}
}

func TestRunFailures(t *testing.T) {
	restoreGlobals(t)
	ctx := context.Background()

	// No etcd endpoints: the client cannot be created.
	if err := run(ctx, config.Config{LogLevel: "error"}); err == nil {
		t.Error("expected error with no etcd endpoints")
	}

	// Auth enabled without a key: the server refuses to start.
	if err := run(ctx, config.Config{
		GRPCAddr: freeAddr(t), HTTPAddr: freeAddr(t),
		EtcdEndpoints: []string{"http://127.0.0.1:1"},
		AuthEnabled:   true, LogLevel: "error",
	}); err == nil {
		t.Error("expected error with auth enabled and no api key")
	}

	// HTTP port already taken: Run fails after construction.
	busy, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer busy.Close()
	if err := run(ctx, config.Config{
		GRPCAddr: freeAddr(t), HTTPAddr: busy.Addr().String(),
		EtcdEndpoints: []string{"http://127.0.0.1:1"}, LogLevel: "error",
	}); err == nil {
		t.Error("expected error when the HTTP port is in use")
	}
}
