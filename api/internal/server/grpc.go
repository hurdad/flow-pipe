package server

import (
	"context"
	"fmt"
	"net"
	"sync"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/reflection"

	"github.com/hurdad/flow-pipe/api/internal/config"
	"github.com/hurdad/flow-pipe/api/internal/observability"
	"github.com/hurdad/flow-pipe/api/internal/service"
	"github.com/hurdad/flow-pipe/api/internal/store"
	flowpipev1 "github.com/hurdad/flow-pipe/gen/go/flowpipe/v1"
)

type GRPCServer struct {
	addr   string
	server *grpc.Server
	lis    net.Listener

	// health serves grpc.health.v1; watchHealth keeps it in step with etcd.
	health     *health.Server
	checker    store.HealthChecker
	stopHealth chan struct{}
	stopOnce   sync.Once
}

// Health checking of the backing store: how often, and how long one check
// may take before etcd counts as unreachable.
var (
	healthCheckInterval = 5 * time.Second
	healthCheckTimeout  = time.Second
)

func NewGRPCServer(cfg config.Config, store store.Store) (*GRPCServer, error) {
	auth, err := newAuthenticator(cfg)
	if err != nil {
		return nil, err
	}
	if err := ensureGRPCServerTLSConfigured(cfg); err != nil {
		return nil, err
	}

	meter := otel.Meter("github.com/hurdad/flow-pipe/api/grpc")
	requestCount, err := meter.Int64Counter(
		"flow_api_grpc_requests_total",
		metric.WithDescription("Number of gRPC requests received"),
	)
	if err != nil {
		return nil, fmt.Errorf("grpc metrics: %w", err)
	}

	latency, err := meter.Float64Histogram(
		"flow_api_grpc_latency_ms",
		metric.WithUnit("ms"),
		metric.WithDescription("Latency of gRPC requests"),
	)
	if err != nil {
		return nil, fmt.Errorf("grpc metrics histogram: %w", err)
	}

	tracer := observability.Tracer("flow-api/grpc")

	serverOpts := []grpc.ServerOption{
		grpc.ChainUnaryInterceptor(
			auth.unaryInterceptor(),
			unaryTracingInterceptor(tracer, requestCount, latency),
		),
		grpc.ChainStreamInterceptor(auth.streamInterceptor()),
	}
	// Load TLS material before opening the listener, so a bad cert does not
	// leave the port bound.
	if cfg.GRPCTLSEnabled {
		creds, err := credentials.NewServerTLSFromFile(cfg.GRPCTLSCertFile, cfg.GRPCTLSKeyFile)
		if err != nil {
			return nil, fmt.Errorf("grpc tls config: %w", err)
		}
		serverOpts = append(serverOpts, grpc.Creds(creds))
	}

	lis, err := net.Listen("tcp", cfg.GRPCAddr)
	if err != nil {
		return nil, fmt.Errorf("listen %s: %w", cfg.GRPCAddr, err)
	}
	grpcServer := grpc.NewServer(serverOpts...)
	flowServer := service.NewFlowServer(store)
	schemaRegistryServer := service.NewSchemaRegistryServer(store)
	flowpipev1.RegisterFlowServiceServer(grpcServer, flowServer)
	flowpipev1.RegisterSchemaRegistryServiceServer(grpcServer, schemaRegistryServer)

	// Standard gRPC health service, for Kubernetes gRPC probes and load
	// balancers. NOT_SERVING until the first etcd check passes.
	healthServer := health.NewServer()
	healthServer.SetServingStatus("", healthpb.HealthCheckResponse_NOT_SERVING)
	healthpb.RegisterHealthServer(grpcServer, healthServer)

	reflection.Register(grpcServer)

	return &GRPCServer{
		addr:       cfg.GRPCAddr,
		server:     grpcServer,
		lis:        lis,
		health:     healthServer,
		checker:    store,
		stopHealth: make(chan struct{}),
	}, nil
}

func (g *GRPCServer) Run() error {
	go g.watchHealth()
	return g.server.Serve(g.lis)
}

// servedServices are reported individually by the health service, besides
// the overall ("") status.
var servedServices = []string{
	flowpipev1.FlowService_ServiceDesc.ServiceName,
	flowpipev1.SchemaRegistryService_ServiceDesc.ServiceName,
}

// watchHealth checks etcd now and then every healthCheckInterval until
// shutdown, publishing SERVING or NOT_SERVING.
func (g *GRPCServer) watchHealth() {
	ticker := time.NewTicker(healthCheckInterval)
	defer ticker.Stop()
	for {
		g.checkHealth()
		select {
		case <-g.stopHealth:
			return
		case <-ticker.C:
		}
	}
}

// checkHealth pings etcd with a short timeout and updates the health status.
func (g *GRPCServer) checkHealth() {
	ctx, cancel := context.WithTimeout(context.Background(), healthCheckTimeout)
	defer cancel()
	st := healthpb.HealthCheckResponse_SERVING
	if err := g.checker.Ping(ctx); err != nil {
		st = healthpb.HealthCheckResponse_NOT_SERVING
	}
	g.health.SetServingStatus("", st)
	for _, svc := range servedServices {
		g.health.SetServingStatus(svc, st)
	}
}

// shutdownTimeout bounds graceful shutdown of both servers; connections still
// open after it are closed forcibly.
const shutdownTimeout = 10 * time.Second

func (g *GRPCServer) Shutdown() {
	g.shutdown(shutdownTimeout)
}

// shutdown drains in-flight RPCs for up to timeout, then force-closes: a
// client holding a stream open must not block process exit forever.
func (g *GRPCServer) shutdown(timeout time.Duration) {
	// Report NOT_SERVING (and stop updating) first, so health watchers see
	// the server going away before connections drain.
	g.stopOnce.Do(func() { close(g.stopHealth) })
	g.health.Shutdown()

	done := make(chan struct{})
	go func() {
		g.server.GracefulStop()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(timeout):
		g.server.Stop()
		<-done
	}
}

func unaryTracingInterceptor(tracer trace.Tracer, counter metric.Int64Counter, latency metric.Float64Histogram) grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req interface{}, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (interface{}, error) {
		start := time.Now()
		ctx, span := tracer.Start(ctx, info.FullMethod)
		defer span.End()

		resp, err := handler(ctx, req)

		attributes := []attribute.KeyValue{attribute.String("rpc.method", info.FullMethod)}
		duration := float64(time.Since(start).Milliseconds())

		counter.Add(ctx, 1, metric.WithAttributes(attributes...))
		latency.Record(ctx, duration, metric.WithAttributes(attributes...))
		span.SetAttributes(attributes...)
		if err != nil {
			span.RecordError(err)
			span.SetStatus(codes.Error, err.Error())
		}

		return resp, err
	}
}
