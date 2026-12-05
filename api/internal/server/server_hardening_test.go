package server

import (
	"context"
	"net"
	"net/http"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	reflectionpb "google.golang.org/grpc/reflection/grpc_reflection_v1"
	"google.golang.org/grpc/status"

	"github.com/hurdad/flow-pipe/api/internal/config"
)

// reflect opens a server-reflection stream and lists services. It returns
// the stream (still open) and the error of the first exchange.
func reflect(ctx context.Context, conn *grpc.ClientConn) (reflectionpb.ServerReflection_ServerReflectionInfoClient, error) {
	stream, err := reflectionpb.NewServerReflectionClient(conn).ServerReflectionInfo(ctx)
	if err != nil {
		return nil, err
	}
	if err := stream.Send(&reflectionpb.ServerReflectionRequest{
		MessageRequest: &reflectionpb.ServerReflectionRequest_ListServices{ListServices: ""},
	}); err != nil {
		// A rejected stream reports io.EOF on Send; Recv has the status.
		_, err = stream.Recv()
		return stream, err
	}
	_, err = stream.Recv()
	return stream, err
}

// Server reflection is a streaming RPC; it must require the API key like
// every unary RPC does.
func TestReflectionRequiresAPIKey(t *testing.T) {
	cfg := config.Config{
		GRPCAddr:    freeAddr(t),
		HTTPAddr:    freeAddr(t),
		AuthEnabled: true,
		APIKeys:     []string{"secret"},
	}
	startServer(t, cfg, newMemStore())

	conn, err := grpc.NewClient(cfg.GRPCAddr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	if _, err := reflect(ctx, conn); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("reflection without key: got %v, want Unauthenticated", err)
	}
	badCtx := metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer nope")
	if _, err := reflect(badCtx, conn); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("reflection with bad key: got %v, want Unauthenticated", err)
	}
	okCtx := metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer secret")
	if _, err := reflect(okCtx, conn); err != nil {
		t.Fatalf("reflection with key: %v", err)
	}
}

// A client holding a stream open must not block gRPC shutdown forever.
func TestGRPCShutdownIsBounded(t *testing.T) {
	g, err := NewGRPCServer(config.Config{GRPCAddr: freeAddr(t)}, newMemStore())
	if err != nil {
		t.Fatalf("NewGRPCServer: %v", err)
	}
	go func() { _ = g.Run() }()

	conn, err := grpc.NewClient(g.addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	// Auth disabled: the stream interceptor passes straight through.
	if _, err := reflect(ctx, conn); err != nil {
		t.Fatalf("open reflection stream: %v", err)
	}

	start := time.Now()
	g.shutdown(200 * time.Millisecond)
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("shutdown took %v with an open stream", d)
	}
}

// A request that never finishes must not block HTTP shutdown forever.
func TestHTTPShutdownIsBounded(t *testing.T) {
	h, err := NewHTTPServer(config.Config{GRPCAddr: freeAddr(t), HTTPAddr: freeAddr(t)}, newMemStore())
	if err != nil {
		t.Fatalf("NewHTTPServer: %v", err)
	}
	if h.server.ReadHeaderTimeout == 0 || h.server.IdleTimeout == 0 {
		t.Fatalf("HTTP server timeouts not set: header=%v idle=%v", h.server.ReadHeaderTimeout, h.server.IdleTimeout)
	}

	release := make(chan struct{})
	defer close(release)
	entered := make(chan struct{})
	h.server.Handler = http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		close(entered)
		<-release
	})
	go func() { _ = h.Run() }()
	waitForListener(t, h.addr)

	go func() {
		c := &http.Client{Timeout: 10 * time.Second}
		if resp, err := c.Get("http://" + h.addr + "/"); err == nil {
			_ = resp.Body.Close()
		}
	}()
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("request never reached the handler")
	}

	start := time.Now()
	h.shutdown(200 * time.Millisecond)
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("shutdown took %v with an in-flight request", d)
	}
	if c, err := net.Dial("tcp", h.addr); err == nil {
		_ = c.Close()
		t.Fatal("listener still open after shutdown")
	}
}

func TestStreamInterceptorAuthDisabled(t *testing.T) {
	called := false
	off, _ := newAuthenticator(config.Config{})
	err := off.streamInterceptor()(nil, nil, &grpc.StreamServerInfo{},
		func(interface{}, grpc.ServerStream) error { called = true; return nil })
	if err != nil || !called {
		t.Fatalf("stream interceptor with auth disabled: called=%v err=%v", called, err)
	}
}
