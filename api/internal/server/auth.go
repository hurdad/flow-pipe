package server

import (
	"context"
	"crypto/subtle"
	"fmt"
	"net/http"
	"os"
	"strings"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"github.com/hurdad/flow-pipe/api/internal/config"
)

const bearerPrefix = "bearer "

// authenticator checks bearer API keys. When disabled every request passes.
type authenticator struct {
	enabled bool
	keys    [][]byte
}

// newAuthenticator resolves the accepted API keys from the inline list
// (FLOW_API_KEY, comma-separated) and the key file (FLOW_API_KEY_FILE). With
// auth enabled at least one key is required.
func newAuthenticator(cfg config.Config) (*authenticator, error) {
	if !cfg.AuthEnabled {
		return &authenticator{}, nil
	}
	keys := append([]string(nil), cfg.APIKeys...)
	if cfg.APIKeyFile != "" {
		data, err := os.ReadFile(cfg.APIKeyFile)
		if err != nil {
			return nil, fmt.Errorf("read api key file: %w", err)
		}
		keys = append(keys, config.SplitKeys(string(data))...)
	}
	a := &authenticator{enabled: true}
	for _, k := range keys {
		if k = strings.TrimSpace(k); k != "" {
			a.keys = append(a.keys, []byte(k))
		}
	}
	if len(a.keys) == 0 {
		return nil, fmt.Errorf("api auth enabled but api key is empty")
	}
	return a, nil
}

// matches compares token against every accepted key in constant time, and
// always checks all of them, so response timing reveals neither how much of
// a guessed key is correct nor which key matched.
func (a *authenticator) matches(token string) bool {
	match := 0
	for _, k := range a.keys {
		match |= subtle.ConstantTimeCompare([]byte(token), k)
	}
	return match == 1
}

// healthServicePrefix is the gRPC health service. Kubernetes gRPC probes
// cannot send credentials, so health checks are exempt from auth; they
// reveal nothing but serving status.
const healthServicePrefix = "/grpc.health.v1.Health/"

func ensureHTTPServerTLSConfigured(cfg config.Config) error {
	if !cfg.HTTPTLSEnabled {
		return nil
	}
	if strings.TrimSpace(cfg.HTTPTLSCertFile) == "" {
		return fmt.Errorf("http tls enabled but cert file is empty")
	}
	if strings.TrimSpace(cfg.HTTPTLSKeyFile) == "" {
		return fmt.Errorf("http tls enabled but key file is empty")
	}
	return nil
}

func ensureGRPCServerTLSConfigured(cfg config.Config) error {
	if !cfg.GRPCTLSEnabled {
		return nil
	}
	if strings.TrimSpace(cfg.GRPCTLSCertFile) == "" {
		return fmt.Errorf("grpc tls enabled but cert file is empty")
	}
	if strings.TrimSpace(cfg.GRPCTLSKeyFile) == "" {
		return fmt.Errorf("grpc tls enabled but key file is empty")
	}
	if strings.TrimSpace(cfg.GRPCTLSServerName) == "" {
		return fmt.Errorf("grpc tls enabled but server name is empty")
	}
	return nil
}

// check enforces the bearer API key carried in gRPC metadata.
func (a *authenticator) check(ctx context.Context, method string) error {
	if !a.enabled || strings.HasPrefix(method, healthServicePrefix) {
		return nil
	}
	md, _ := metadata.FromIncomingContext(ctx)
	token := firstBearerToken(md.Get("authorization"))
	if token == "" {
		return status.Error(codes.Unauthenticated, "missing api key")
	}
	if !a.matches(token) {
		return status.Error(codes.Unauthenticated, "invalid api key")
	}
	return nil
}

func (a *authenticator) unaryInterceptor() grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req interface{}, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (interface{}, error) {
		if err := a.check(ctx, info.FullMethod); err != nil {
			return nil, err
		}
		return handler(ctx, req)
	}
}

// streamInterceptor applies the same API-key check to streaming RPCs.
// The flow and schema services are unary-only, but server reflection is a
// bidi stream: without this, reflection was reachable without a key.
func (a *authenticator) streamInterceptor() grpc.StreamServerInterceptor {
	return func(srv interface{}, ss grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
		if a.enabled {
			if err := a.check(ss.Context(), info.FullMethod); err != nil {
				return err
			}
		}
		return handler(srv, ss)
	}
}

// httpMiddleware enforces the API key on gateway requests. Health endpoints
// are routed around it (see NewHTTPServer).
func (a *authenticator) httpMiddleware(next http.Handler) http.Handler {
	if !a.enabled {
		return next
	}

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token := firstBearerToken([]string{r.Header.Get("Authorization")})
		if token == "" || !a.matches(token) {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func firstBearerToken(values []string) string {
	for _, value := range values {
		if token := parseBearerToken(value); token != "" {
			return token
		}
	}
	return ""
}

func parseBearerToken(value string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return ""
	}
	lower := strings.ToLower(value)
	if !strings.HasPrefix(lower, bearerPrefix) {
		return ""
	}
	token := strings.TrimSpace(value[len(bearerPrefix):])
	return token
}
