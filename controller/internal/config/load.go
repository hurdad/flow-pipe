package config

import (
	"flag"
	"os"
	"time"
)

// Load parses flags + env vars and returns Config.
func Load() Config {
	return load(flag.CommandLine, os.Args[1:])
}

// load registers the controller flags on fs, parses args and returns the
// resulting Config. fs's error handling decides what a bad flag does
// (flag.CommandLine exits, as before).
func load(fs *flag.FlagSet, args []string) Config {
	var (
		etcdURLs = fs.String(
			"etcd",
			envOrDefault("ETCD_ENDPOINTS", "http://127.0.0.1:2379"),
			"comma-separated etcd endpoints",
		)

		otelEndpoint = fs.String(
			"otel-endpoint",
			envOrDefault("OTEL_EXPORTER_OTLP_ENDPOINT", "localhost:4317"),
			"OTLP collector endpoint (host:port)",
		)

		serviceName = fs.String(
			"service-name",
			envOrDefault("OTEL_SERVICE_NAME", "flow-controller"),
			"logical service name for observability signals",
		)

		observabilityEnabled = fs.Bool(
			"observability-enabled",
			envBoolOrDefault("FLOW_OBSERVABILITY_ENABLED", false),
			"enable OpenTelemetry exporters",
		)

		logLevel = fs.String(
			"log-level",
			envOrDefault("FLOW_LOG_LEVEL", "info"),
			"log level (debug, info, warn, error)",
		)

		workerCount = fs.Int(
			"worker-count",
			envIntOrDefault("FLOW_CONTROLLER_WORKER_COUNT", 1),
			"number of workers processing the reconciliation queue",
		)

		runtimeNamespace = fs.String(
			"runtime-namespace",
			envOrDefault(
				"FLOW_PIPE_RUNTIME_NAMESPACE",
				envOrDefault("POD_NAMESPACE", "default"),
			),
			"namespace for runtime workloads (env FLOW_PIPE_RUNTIME_NAMESPACE; defaults to POD_NAMESPACE, then \"default\")",
		)

		runtimeAllowedServiceAccounts = fs.String(
			"runtime-allowed-service-accounts",
			envOrDefault("FLOW_CONTROLLER_RUNTIME_ALLOWED_SERVICE_ACCOUNTS", ""),
			"comma-separated service accounts flow specs may request; empty ignores spec serviceAccountName, \"*\" allows any",
		)

		runtimeDefaultServiceAccount = fs.String(
			"runtime-default-service-account",
			envOrDefault("FLOW_CONTROLLER_RUNTIME_DEFAULT_SERVICE_ACCOUNT", ""),
			"service account for runtime pods that request none or a disallowed one (empty: namespace default)",
		)

		runtimeAllowedImagePrefixes = fs.String(
			"runtime-allowed-image-prefixes",
			envOrDefault("FLOW_CONTROLLER_RUNTIME_ALLOWED_IMAGE_PREFIXES", ""),
			"comma-separated prefixes runtime images must match (empty: any image)",
		)

		runtimeAllowedImagePullSecrets = fs.String(
			"runtime-allowed-image-pull-secrets",
			envOrDefault("FLOW_CONTROLLER_RUNTIME_ALLOWED_IMAGE_PULL_SECRETS", ""),
			"comma-separated image pull secrets flow specs may reference (empty: none, \"*\": any)",
		)

		runtimeAllowedRuntimeClasses = fs.String(
			"runtime-allowed-runtime-classes",
			envOrDefault("FLOW_CONTROLLER_RUNTIME_ALLOWED_RUNTIME_CLASSES", ""),
			"comma-separated runtime classes flow specs may select (empty: none, \"*\": any)",
		)

		resyncInterval = fs.Duration(
			"resync-interval",
			envDurationOrDefault("FLOW_CONTROLLER_RESYNC_INTERVAL", 10*time.Minute),
			"interval between full resyncs of all flows (0 disables)",
		)

		reconcileTimeout = fs.Duration(
			"reconcile-timeout",
			envDurationOrDefault("FLOW_CONTROLLER_RECONCILE_TIMEOUT", 60*time.Second),
			"timeout for a single flow reconcile (0 disables)",
		)

		leaderElectionEnabled = fs.Bool(
			"leader-election-enabled",
			envBoolOrDefault("FLOW_CONTROLLER_LEADER_ELECTION_ENABLED", true),
			"enable leader election for HA controllers",
		)

		leaderElectionNamespace = fs.String(
			"leader-election-namespace",
			envOrDefault("FLOW_CONTROLLER_LEADER_ELECTION_NAMESPACE", envOrDefault("POD_NAMESPACE", "default")),
			"namespace for the leader election lease",
		)

		leaderElectionName = fs.String(
			"leader-election-name",
			envOrDefault("FLOW_CONTROLLER_LEADER_ELECTION_NAME", "flow-controller"),
			"name of the leader election lease",
		)

		leaderElectionLeaseDuration = fs.Duration(
			"leader-election-lease-duration",
			envDurationOrDefault("FLOW_CONTROLLER_LEADER_ELECTION_LEASE_DURATION", 30*time.Second),
			"leader election lease duration",
		)

		leaderElectionRenewDeadline = fs.Duration(
			"leader-election-renew-deadline",
			envDurationOrDefault("FLOW_CONTROLLER_LEADER_ELECTION_RENEW_DEADLINE", 20*time.Second),
			"leader election renew deadline",
		)

		leaderElectionRetryPeriod = fs.Duration(
			"leader-election-retry-period",
			envDurationOrDefault("FLOW_CONTROLLER_LEADER_ELECTION_RETRY_PERIOD", 5*time.Second),
			"leader election retry period",
		)
	)

	_ = fs.Parse(args)

	workers := *workerCount
	if workers < 1 {
		workers = 1
	}

	return Config{
		EtcdEndpoints:                  splitComma(*etcdURLs),
		OTLPEndpoint:                   *otelEndpoint,
		ServiceName:                    *serviceName,
		RuntimeNamespace:               *runtimeNamespace,
		RuntimeAllowedServiceAccounts:  splitComma(*runtimeAllowedServiceAccounts),
		RuntimeDefaultServiceAccount:   *runtimeDefaultServiceAccount,
		RuntimeAllowedImagePrefixes:    splitComma(*runtimeAllowedImagePrefixes),
		RuntimeAllowedImagePullSecrets: splitComma(*runtimeAllowedImagePullSecrets),
		RuntimeAllowedRuntimeClasses:   splitComma(*runtimeAllowedRuntimeClasses),
		ResyncInterval:                 *resyncInterval,
		ReconcileTimeout:               *reconcileTimeout,
		ObservabilityEnabled:           *observabilityEnabled,
		LogLevel:                       *logLevel,
		WorkerCount:                    workers,
		LeaderElectionEnabled:          *leaderElectionEnabled,
		LeaderElectionName:             *leaderElectionName,
		LeaderElectionNamespace:        *leaderElectionNamespace,
		LeaderElectionLeaseDuration:    *leaderElectionLeaseDuration,
		LeaderElectionRenewDeadline:    *leaderElectionRenewDeadline,
		LeaderElectionRetryPeriod:      *leaderElectionRetryPeriod,
	}
}
