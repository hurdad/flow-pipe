package main

import (
	"fmt"
	"os"
	"strconv"
	"time"

	"github.com/spf13/cobra"
)

var (
	apiAddr           string
	requestTimeout    time.Duration
	apiKey            string
	apiKeyFile        string
	namespace         string
	verbose           bool
	grpcTLSEnabled    bool
	grpcTLSCertFile   string
	grpcTLSServerName string
)

var rootCmd = &cobra.Command{
	Use:   "flowctl",
	Short: "flowctl manages flow-pipe flows",
	Long: `flowctl is the CLI for flow-pipe.

It can run flows locally or manage them through a flow-pipe API. API
commands connect over gRPC to --api (host:port, default localhost:9090),
authenticating with --api-key or --api-key-file when the API requires a key.`,
	SilenceUsage: true,
}

func Execute() error {
	return rootCmd.Execute()
}

func init() {
	// Connection flags are persistent: every API subcommand reads them, so
	// "flowctl --api host:9090 list" and "flowctl list --api host:9090"
	// are equivalent.
	rootCmd.PersistentFlags().StringVar(
		&apiAddr,
		"api",
		envOrDefault("FLOW_API_ADDR", "localhost:9090"),
		"flow-pipe API gRPC address as host:port, not a URL (or set FLOW_API_ADDR)",
	)
	rootCmd.PersistentFlags().DurationVar(
		&requestTimeout,
		"timeout",
		5*time.Second,
		"API request timeout",
	)
	rootCmd.PersistentFlags().StringVar(
		&apiKey,
		"api-key",
		os.Getenv("FLOW_API_KEY"),
		"Flow-pipe API key (or set FLOW_API_KEY); prefer --api-key-file, as argv is visible to other local users",
	)
	rootCmd.PersistentFlags().StringVar(
		&apiKeyFile,
		"api-key-file",
		os.Getenv("FLOW_API_KEY_FILE"),
		"file containing the API key, used when --api-key is empty (or set FLOW_API_KEY_FILE)",
	)
	rootCmd.PersistentFlags().BoolVar(
		&grpcTLSEnabled,
		"grpc-tls-enabled",
		envBoolDefault("FLOW_GRPC_TLS_ENABLED", false),
		"Enable TLS for gRPC connections (or set FLOW_GRPC_TLS_ENABLED)",
	)
	rootCmd.PersistentFlags().StringVar(
		&grpcTLSCertFile,
		"grpc-tls-cert",
		os.Getenv("FLOW_GRPC_TLS_CERT"),
		"Path to gRPC TLS certificate (or set FLOW_GRPC_TLS_CERT)",
	)
	rootCmd.PersistentFlags().StringVar(
		&grpcTLSServerName,
		"grpc-tls-server-name",
		os.Getenv("FLOW_GRPC_TLS_SERVER_NAME"),
		"Expected gRPC TLS server name (or set FLOW_GRPC_TLS_SERVER_NAME)",
	)

	// --namespace never had an effect: the API is not namespaced (the
	// controller decides where workloads run). Kept, hidden, so existing
	// scripts do not break.
	rootCmd.PersistentFlags().StringVar(
		&namespace,
		"namespace",
		"default",
		"unused",
	)
	if err := rootCmd.PersistentFlags().MarkDeprecated("namespace", "it has no effect and will be removed"); err != nil {
		panic(err)
	}

	rootCmd.PersistentFlags().BoolVarP(
		&verbose,
		"verbose",
		"v",
		false,
		"Enable verbose output",
	)

	rootCmd.SetOut(os.Stdout)
	rootCmd.SetErr(os.Stderr)
}

func debugf(format string, args ...any) {
	if verbose {
		fmt.Fprintf(os.Stderr, format+"\n", args...)
	}
}

func envBoolDefault(key string, fallback bool) bool {
	value, ok := os.LookupEnv(key)
	if !ok {
		return fallback
	}
	parsed, err := strconv.ParseBool(value)
	if err != nil {
		return fallback
	}
	return parsed
}

func envOrDefault(key, fallback string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return fallback
}
