package server

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/grpc-ecosystem/grpc-gateway/v2/runtime"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"

	"github.com/hurdad/flow-pipe/api/internal/config"
	"github.com/hurdad/flow-pipe/api/internal/observability"
	"github.com/hurdad/flow-pipe/api/internal/store"
	flowpipev1 "github.com/hurdad/flow-pipe/gen/go/flowpipe/v1"
)

type HTTPServer struct {
	addr        string
	server      *http.Server
	tlsEnabled  bool
	tlsCertFile string
	tlsKeyFile  string
}

// NewHTTPServer builds the grpc-gateway HTTP server. Besides the API it
// serves unauthenticated probes: GET /healthz (liveness, always 200) and
// GET /readyz (200 while etcd answers within readyTimeout, else 503).
func NewHTTPServer(cfg config.Config, checker store.HealthChecker) (*HTTPServer, error) {
	auth, err := newAuthenticator(cfg)
	if err != nil {
		return nil, err
	}
	if err := ensureHTTPServerTLSConfigured(cfg); err != nil {
		return nil, err
	}

	mux := runtime.NewServeMux(runtime.WithMiddlewares(recordRoute))

	ctx := context.Background()
	opts := []grpc.DialOption{}
	if cfg.GRPCTLSEnabled {
		creds, err := credentials.NewClientTLSFromFile(cfg.GRPCTLSCertFile, cfg.GRPCTLSServerName)
		if err != nil {
			return nil, fmt.Errorf("grpc tls config: %w", err)
		}
		opts = append(opts, grpc.WithTransportCredentials(creds))
	} else {
		opts = append(opts, grpc.WithInsecure()) // OK for in-cluster; TLS later
	}

	if err := flowpipev1.RegisterFlowServiceHandlerFromEndpoint(
		ctx,
		mux,
		cfg.GRPCAddr,
		opts,
	); err != nil {
		return nil, fmt.Errorf("register gateway: %w", err)
	}

	if err := flowpipev1.RegisterSchemaRegistryServiceHandlerFromEndpoint(
		ctx,
		mux,
		cfg.GRPCAddr,
		opts,
	); err != nil {
		return nil, fmt.Errorf("register schema registry gateway: %w", err)
	}

	meter := otel.Meter("github.com/hurdad/flow-pipe/api/http")
	requestCount, err := meter.Int64Counter(
		"flow_api_http_requests_total",
		metric.WithDescription("Number of HTTP gateway requests"),
	)
	if err != nil {
		return nil, fmt.Errorf("http metrics: %w", err)
	}

	latency, err := meter.Float64Histogram(
		"flow_api_http_latency_ms",
		metric.WithUnit("ms"),
		metric.WithDescription("Latency of HTTP gateway requests"),
	)
	if err != nil {
		return nil, fmt.Errorf("http latency metrics: %w", err)
	}

	tracer := observability.Tracer("flow-api/http")

	// Probes bypass auth: kubelet cannot send the API key.
	root := http.NewServeMux()
	root.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		setRoute(r.Context(), "/healthz")
		_, _ = io.WriteString(w, "ok\n")
	})
	root.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		setRoute(r.Context(), "/readyz")
		ctx, cancel := context.WithTimeout(r.Context(), readyTimeout)
		defer cancel()
		if err := checker.Ping(ctx); err != nil {
			http.Error(w, "etcd unreachable", http.StatusServiceUnavailable)
			return
		}
		_, _ = io.WriteString(w, "ok\n")
	})
	root.Handle("/", auth.httpMiddleware(mux))

	srv := &http.Server{
		Addr:    cfg.HTTPAddr,
		Handler: httpMiddleware(root, tracer, requestCount, latency),
		// Bound slow or idle clients (Slowloris): header reads and keep-alive
		// idling. No Read/WriteTimeout, which would cap legitimate bodies.
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	return &HTTPServer{
		addr:        cfg.HTTPAddr,
		server:      srv,
		tlsEnabled:  cfg.HTTPTLSEnabled,
		tlsCertFile: cfg.HTTPTLSCertFile,
		tlsKeyFile:  cfg.HTTPTLSKeyFile,
	}, nil
}

func (h *HTTPServer) Run() error {
	if h.tlsEnabled {
		return h.server.ListenAndServeTLS(h.tlsCertFile, h.tlsKeyFile)
	}
	return h.server.ListenAndServe()
}

func (h *HTTPServer) Shutdown() {
	h.shutdown(shutdownTimeout)
}

// shutdown drains in-flight requests for up to timeout, then force-closes the
// remaining connections.
func (h *HTTPServer) shutdown(timeout time.Duration) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	if err := h.server.Shutdown(ctx); err != nil {
		_ = h.server.Close()
	}
}

// readyTimeout bounds the etcd check behind /readyz.
const readyTimeout = time.Second

// unmatchedRoute labels requests that matched no API route (unknown paths)
// or never reached the router (rejected by auth). Labelling metrics with the
// raw path instead would let any client create unbounded label values.
const unmatchedRoute = "unmatched"

// routeKey carries a *string through the request context: httpMiddleware
// creates it, and the router (recordRoute) or a probe handler fills it in.
type routeKey struct{}

func setRoute(ctx context.Context, route string) {
	if p, ok := ctx.Value(routeKey{}).(*string); ok {
		*p = route
	}
}

// recordRoute is a gateway middleware: it runs after route matching, when the
// request context holds the matched path template (e.g.
// "/v1/flows/{name=*}").
func recordRoute(next runtime.HandlerFunc) runtime.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request, params map[string]string) {
		if pat, ok := runtime.HTTPPattern(r.Context()); ok {
			setRoute(r.Context(), pat.String())
		}
		next(w, r, params)
	}
}

func httpMiddleware(next http.Handler, tracer trace.Tracer, counter metric.Int64Counter, latency metric.Float64Histogram) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		route := unmatchedRoute
		ctx := context.WithValue(r.Context(), routeKey{}, &route)
		ctx, span := tracer.Start(ctx, r.Method)
		start := time.Now()

		recorder := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(recorder, r.WithContext(ctx))

		attributes := []attribute.KeyValue{
			attribute.String("http.method", r.Method),
			attribute.String("http.route", route),
			attribute.Int("http.status_code", recorder.status),
		}

		duration := float64(time.Since(start).Milliseconds())
		counter.Add(ctx, 1, metric.WithAttributes(attributes...))
		latency.Record(ctx, duration, metric.WithAttributes(attributes...))
		span.SetName(r.Method + " " + route)
		span.SetAttributes(attributes...)
		if recorder.status >= http.StatusInternalServerError {
			span.SetStatus(codes.Error, http.StatusText(recorder.status))
		}
		span.End()
	})
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (r *statusRecorder) WriteHeader(statusCode int) {
	r.status = statusCode
	r.ResponseWriter.WriteHeader(statusCode)
}
