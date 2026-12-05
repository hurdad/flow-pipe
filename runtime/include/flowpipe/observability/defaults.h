#pragma once

#include <string>

namespace flowpipe::observability {

// ------------------------------------------------------------
// GlobalDefaults
// ------------------------------------------------------------
// Deployment-level observability policy loaded from env vars.
// This defines the *maximum capability* allowed at runtime.
// Flow configs can only narrow, never expand this.
//
struct GlobalDefaults {
  bool observability_enabled = false;  // Master observability switch.
  bool metrics_enabled = true;         // Are metrics allowed at all?
  bool tracing_enabled = false;        // Are traces allowed at all?
  bool logs_enabled = false;           // Are logs allowed at all?

  // Default OTLP endpoint (used when flow does not override)
  std::string otlp_endpoint;  // OTEL OTLP gRPC endpoint

  // Default OTLP/HTTP URLs, one per signal (used when the flow selects
  // OTLP_TRANSPORT_HTTP and does not override the endpoint). Resolved per
  // the OpenTelemetry exporter conventions, first match wins:
  //   OTEL_EXPORTER_OTLP_{TRACES,LOGS,METRICS}_ENDPOINT  used as-is
  //   FLOWPIPE_OTEL_HTTP_ENDPOINT                       base URL + /v1/<signal>
  //   OTEL_EXPORTER_OTLP_ENDPOINT (http:// or https://)  base URL + /v1/<signal>
  //   http://localhost:4318/v1/<signal>
  // A host:port OTEL_EXPORTER_OTLP_ENDPOINT (the gRPC form) is not a URL and
  // is ignored here.
  std::string otlp_http_traces_url;
  std::string otlp_http_logs_url;
  std::string otlp_http_metrics_url;

  // Whether OTLP gRPC uses SSL/TLS credentials
  bool otlp_use_ssl_credentials = false;

  // Whether flow-level endpoint overrides are permitted
  bool allow_endpoint_overrides = false;
};

// Appends "/v1/<signal>" to an OTLP/HTTP base URL ("http://c:4318" or
// "http://c:4318/") as the OpenTelemetry spec does for the generic endpoint.
std::string OtlpHttpSignalUrl(const std::string& base, const char* signal);

// Load GlobalDefaults from environment variables.
// This function is the *only* place env vars are read.
GlobalDefaults LoadFromEnv();

}  // namespace flowpipe::observability
