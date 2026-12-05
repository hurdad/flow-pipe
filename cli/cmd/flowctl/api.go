package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"strings"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
)

// warnOut receives client-side warnings (a variable so tests can capture it).
var warnOut io.Writer = os.Stderr

func dialAPI(ctx context.Context, addr string) (*grpc.ClientConn, error) {
	if addr == "" {
		return nil, fmt.Errorf("api address is required")
	}

	if grpcTLSEnabled {
		if strings.TrimSpace(grpcTLSCertFile) == "" {
			return nil, fmt.Errorf("grpc tls enabled but cert file is empty")
		}
		if strings.TrimSpace(grpcTLSServerName) == "" {
			return nil, fmt.Errorf("grpc tls enabled but server name is empty")
		}
	}

	opts := []grpc.DialOption{
		grpc.WithBlock(),
	}
	if grpcTLSEnabled {
		creds, err := credentials.NewClientTLSFromFile(grpcTLSCertFile, grpcTLSServerName)
		if err != nil {
			return nil, fmt.Errorf("grpc tls config: %w", err)
		}
		opts = append(opts, grpc.WithTransportCredentials(creds))
	} else {
		opts = append(opts, grpc.WithTransportCredentials(insecure.NewCredentials()))
	}

	key, err := resolveAPIKey()
	if err != nil {
		return nil, err
	}
	if key != "" {
		if !grpcTLSEnabled {
			// The key is sent in clear text; allowed (e.g. port-forward to a
			// local cluster) but worth flagging.
			fmt.Fprintln(warnOut, "warning: sending API key over an unencrypted connection; enable TLS (--grpc-tls-enabled) to protect it")
		}
		opts = append(opts, grpc.WithPerRPCCredentials(apiKeyCredentials{
			token:                    formatBearerToken(key),
			requireTransportSecurity: grpcTLSEnabled,
		}))
	}

	conn, err := grpc.DialContext(
		ctx,
		addr,
		opts...,
	)
	if err != nil {
		return nil, fmt.Errorf("connect to api %s: %w", addr, err)
	}

	return conn, nil
}

// resolveAPIKey returns the API key from --api-key / FLOW_API_KEY or, when
// that is empty, the first non-blank, non-comment line of --api-key-file /
// FLOW_API_KEY_FILE. A file keeps the key out of argv and shell history.
func resolveAPIKey() (string, error) {
	if key := strings.TrimSpace(apiKey); key != "" {
		return key, nil
	}
	if apiKeyFile == "" {
		return "", nil
	}
	data, err := os.ReadFile(apiKeyFile)
	if err != nil {
		return "", fmt.Errorf("read api key file: %w", err)
	}
	for _, line := range strings.Split(string(data), "\n") {
		if line = strings.TrimSpace(line); line != "" && !strings.HasPrefix(line, "#") {
			return line, nil
		}
	}
	return "", fmt.Errorf("api key file %s contains no key", apiKeyFile)
}

// withClient dials the API at --api with a --timeout deadline and runs fn.
func withClient(fn func(ctx context.Context, conn *grpc.ClientConn) error) error {
	ctx, cancel := context.WithTimeout(context.Background(), requestTimeout)
	defer cancel()

	conn, err := dialAPI(ctx, apiAddr)
	if err != nil {
		return err
	}
	defer conn.Close()
	return fn(ctx, conn)
}

type apiKeyCredentials struct {
	token                    string
	requireTransportSecurity bool
}

func (c apiKeyCredentials) GetRequestMetadata(ctx context.Context, uri ...string) (map[string]string, error) {
	if c.token == "" {
		return nil, nil
	}
	return map[string]string{"authorization": c.token}, nil
}

func (c apiKeyCredentials) RequireTransportSecurity() bool {
	return c.requireTransportSecurity
}

func formatBearerToken(token string) string {
	value := strings.TrimSpace(token)
	if value == "" {
		return ""
	}
	if strings.HasPrefix(strings.ToLower(value), "bearer ") {
		return value
	}
	return fmt.Sprintf("Bearer %s", value)
}
