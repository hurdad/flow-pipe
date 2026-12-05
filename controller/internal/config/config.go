package config

import "time"

// Config defines runtime configuration for the flow-pipe controller.
type Config struct {
	// Etcd endpoints (desired state store)
	EtcdEndpoints []string

	// OTLP endpoint used for OpenTelemetry exporters (e.g. "localhost:4317")
	OTLPEndpoint string

	// Logical service name used in observability signals
	ServiceName string

	// Namespace for runtime workloads. Defaults to the controller's own
	// namespace (POD_NAMESPACE) for compatibility; set it to run flows in a
	// separate namespace.
	RuntimeNamespace string

	// Service accounts a flow spec may request for its runtime pods.
	// Empty: spec serviceAccountName is ignored. "*" allows any.
	RuntimeAllowedServiceAccounts []string

	// Service account for runtime pods that request none (or a disallowed
	// one). Empty: the namespace's default service account.
	RuntimeDefaultServiceAccount string

	// Image prefixes runtime images must match. Empty: any image.
	RuntimeAllowedImagePrefixes []string

	// Image pull secrets a flow spec may reference. Empty: none.
	RuntimeAllowedImagePullSecrets []string

	// Runtime classes a flow spec may select. Empty: none.
	RuntimeAllowedRuntimeClasses []string

	// Runtime image for flows whose spec sets none (still subject to
	// RuntimeAllowedImagePrefixes). Empty: such flows fail.
	RuntimeDefaultImage string

	// Pod label keys flow specs may not set, in addition to the built-in
	// ones (flowpipe.io/*, app.kubernetes.io/*, app). An entry ending in
	// "/" reserves that whole key prefix.
	RuntimeReservedLabelKeys []string

	// Env var name prefixes flow specs may not set, in addition to the
	// built-in ones (LD_, FLOWPIPE_, FLOW_PIPE_).
	RuntimeDeniedEnvPrefixes []string

	// sizeLimit of the runtime pods' /tmp emptyDir (a Kubernetes quantity,
	// e.g. "1Gi"). Empty or "0": unlimited.
	RuntimeTmpSizeLimit string

	// terminationGracePeriodSeconds of runtime pods. 0: Kubernetes default.
	RuntimeTerminationGracePeriod time.Duration

	// Interval between full resyncs (re-enqueue every flow and collect
	// orphaned runtime objects). 0 disables periodic resync.
	ResyncInterval time.Duration

	// Upper bound for a single reconcile. 0 disables the bound.
	ReconcileTimeout time.Duration

	// Whether observability exporters should be enabled
	ObservabilityEnabled bool

	// LogLevel sets the slog level (debug, info, warn, error).
	LogLevel string

	// Number of workers processing the reconciliation queue.
	WorkerCount int

	// Whether to enable leader election for HA controllers.
	LeaderElectionEnabled bool

	// Leader election resource name.
	LeaderElectionName string

	// Namespace for leader election lease.
	LeaderElectionNamespace string

	// Leader election lease duration.
	LeaderElectionLeaseDuration time.Duration

	// Leader election renew deadline.
	LeaderElectionRenewDeadline time.Duration

	// Leader election retry period.
	LeaderElectionRetryPeriod time.Duration

	// Listen address of the /healthz and /readyz endpoints. Empty disables.
	HealthAddr string
}
