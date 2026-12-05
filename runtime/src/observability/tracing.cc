#include "flowpipe/observability/tracing.h"

#include "flowpipe/observability/logging.h"
#include "flowpipe/observability/observability_state.h"

#if FLOWPIPE_ENABLE_OTEL

#include <opentelemetry/version.h>

#include <chrono>
#include <memory>
#include <string>

// ---- OpenTelemetry: Tracing (SDK)
#include <opentelemetry/sdk/trace/batch_span_processor_factory.h>
#include <opentelemetry/sdk/trace/simple_processor_factory.h>
#include <opentelemetry/sdk/trace/tracer_provider.h>
#include <opentelemetry/sdk/trace/tracer_provider_factory.h>
#include <opentelemetry/trace/provider.h>

// ---- OpenTelemetry: OTLP exporters
#include <opentelemetry/exporters/otlp/otlp_grpc_exporter_factory.h>
#include <opentelemetry/exporters/otlp/otlp_grpc_exporter_options.h>
#include <opentelemetry/exporters/otlp/otlp_http_exporter_factory.h>
#include <opentelemetry/exporters/otlp/otlp_http_exporter_options.h>

namespace trace_sdk = opentelemetry::sdk::trace;
namespace otlp = opentelemetry::exporter::otlp;

namespace flowpipe::observability {

// ------------------------------------------------------------
// Batch processor option mapping
// ------------------------------------------------------------
static trace_sdk::BatchSpanProcessorOptions CreateBatchTraceOptions(
    const flowpipe::v1::ObservabilityConfig::TracingConfig::BatchConfig& cfg, bool debug) {
  trace_sdk::BatchSpanProcessorOptions opts;

  if (cfg.max_queue_size() > 0)
    opts.max_queue_size = static_cast<size_t>(cfg.max_queue_size());

  if (cfg.max_export_batch_size() > 0)
    opts.max_export_batch_size = static_cast<size_t>(cfg.max_export_batch_size());

  if (cfg.schedule_delay_ms() > 0)
    opts.schedule_delay_millis = std::chrono::milliseconds(cfg.schedule_delay_ms());

  // The batch export timeout option was added in opentelemetry-cpp 1.24;
  // older SDKs (e.g. Ubuntu 26.04's 1.23) ignore this setting.
#if OPENTELEMETRY_VERSION_MAJOR > 1 || \
    (OPENTELEMETRY_VERSION_MAJOR == 1 && OPENTELEMETRY_VERSION_MINOR >= 24)
  if (cfg.export_timeout_ms() > 0)
    opts.export_timeout = std::chrono::milliseconds(cfg.export_timeout_ms());
#endif

  // Debug intent → faster visibility
  if (debug) {
    opts.schedule_delay_millis = std::chrono::milliseconds(200);
    opts.max_export_batch_size = 64;
  }

  // Safety clamp
  if (opts.max_queue_size > 0 && opts.max_export_batch_size > opts.max_queue_size) {
    opts.max_export_batch_size = opts.max_queue_size;
  }

  return opts;
}

// ------------------------------------------------------------
// Init tracing
// ------------------------------------------------------------
void InitTracing(const flowpipe::v1::ObservabilityConfig* cfg, const GlobalDefaults& global,
                 bool debug) {
  auto& state = GetOtelState();

  if (state.tracer_provider)
    return;

  if (!cfg) {
    FP_LOG_WARN("observability: tracing enabled but no config provided; skipping init");
    return;
  }

  const auto& tracing_cfg = cfg->tracing();

  // ----------------------------------------------------------
  // Endpoint & transport resolution
  // ----------------------------------------------------------
  // A flow-level override (when policy allows it) is used as-is for either
  // transport. Otherwise gRPC uses the host:port default and HTTP its own
  // per-signal URL (http://localhost:4318/v1/<signal> unless configured).
  const bool endpoint_override = !cfg->otlp_endpoint().empty() && global.allow_endpoint_overrides;
  std::string endpoint = endpoint_override ? cfg->otlp_endpoint() : global.otlp_endpoint;
  auto transport = flowpipe::v1::OTLP_TRANSPORT_GRPC;

  if (cfg->transport() != flowpipe::v1::OTLP_TRANSPORT_UNSPECIFIED)
    transport = cfg->transport();

  // ----------------------------------------------------------
  // Exporter
  // ----------------------------------------------------------
  std::unique_ptr<trace_sdk::SpanExporter> exporter;

  if (transport == flowpipe::v1::OTLP_TRANSPORT_HTTP) {
    otlp::OtlpHttpExporterOptions opts;
    opts.url = endpoint_override ? endpoint : global.otlp_http_traces_url;
    exporter = otlp::OtlpHttpExporterFactory::Create(opts);
  } else {
    otlp::OtlpGrpcExporterOptions opts;
    opts.endpoint = endpoint;
    opts.use_ssl_credentials = global.otlp_use_ssl_credentials;
    exporter = otlp::OtlpGrpcExporterFactory::Create(opts);
  }

  // ----------------------------------------------------------
  // Processor
  // ----------------------------------------------------------
  std::unique_ptr<trace_sdk::SpanProcessor> processor;

  if (tracing_cfg.processor() ==
      flowpipe::v1::ObservabilityConfig::TracingConfig::TRACE_PROCESSOR_SIMPLE) {
    processor = trace_sdk::SimpleSpanProcessorFactory::Create(std::move(exporter));
  } else {
    auto opts = CreateBatchTraceOptions(tracing_cfg.batch(), debug);
    processor = trace_sdk::BatchSpanProcessorFactory::Create(std::move(exporter), opts);
  }

  // ----------------------------------------------------------
  // Provider (SDK → API)
  // ----------------------------------------------------------
  state.tracer_provider = trace_sdk::TracerProviderFactory::Create(std::move(processor));
  std::shared_ptr<opentelemetry::trace::TracerProvider> api_provider = state.tracer_provider;
  opentelemetry::trace::Provider::SetTracerProvider(api_provider);

  // ----------------------------------------------------------
  // Cache runtime flags (mirrors metrics.cc pattern)
  // ----------------------------------------------------------
  state.stage_spans_enabled = tracing_cfg.stage_spans_enabled();
  state.queue_spans_enabled = tracing_cfg.queue_spans_enabled();
  state.record_spans_enabled = tracing_cfg.record_spans_enabled();
}

}  // namespace flowpipe::observability

#else  // FLOWPIPE_ENABLE_OTEL

namespace flowpipe::observability {

void InitTracing(const flowpipe::v1::ObservabilityConfig*, const GlobalDefaults&, bool) {}

}  // namespace flowpipe::observability

#endif
