#include "flowpipe/observability/metrics.h"

#include "flowpipe/observability/observability_state.h"

#if FLOWPIPE_ENABLE_OTEL

#include <chrono>
#include <iterator>
#include <memory>
#include <mutex>
#include <string>

#include "flowpipe/observability/jemalloc_stats.h"

// ---- OpenTelemetry: Metrics (API)
#include <opentelemetry/metrics/provider.h>

// ---- OpenTelemetry: Metrics (SDK)
#include <opentelemetry/sdk/metrics/export/periodic_exporting_metric_reader_factory.h>
#include <opentelemetry/sdk/metrics/export/periodic_exporting_metric_reader_options.h>
#include <opentelemetry/sdk/metrics/meter_context.h>
#include <opentelemetry/sdk/metrics/meter_context_factory.h>
#include <opentelemetry/sdk/metrics/meter_provider.h>
#include <opentelemetry/sdk/metrics/meter_provider_factory.h>
#include <opentelemetry/sdk/metrics/view/instrument_selector_factory.h>
#include <opentelemetry/sdk/metrics/view/view_factory.h>

// ---- OpenTelemetry: OTLP exporters
#include <opentelemetry/exporters/otlp/otlp_grpc_metric_exporter_factory.h>
#include <opentelemetry/exporters/otlp/otlp_grpc_metric_exporter_options.h>
#include <opentelemetry/exporters/otlp/otlp_http_metric_exporter_factory.h>
#include <opentelemetry/exporters/otlp/otlp_http_metric_exporter_options.h>

namespace metrics_sdk = opentelemetry::sdk::metrics;
namespace otlp = opentelemetry::exporter::otlp;

namespace flowpipe::observability {

// ------------------------------------------------------------
// jemalloc helper
// ------------------------------------------------------------
// Each observable gauge has its own callback, and the SDK invokes them one
// after another during a collection. Refreshing jemalloc's stats (the
// "epoch" mallctl, which is not free) in every callback would be wasteful
// and would mix values from different refreshes, so the first callback of a
// collection refreshes a shared snapshot and the others, invoked within
// kJemallocSnapshotMaxAge of it, reuse it.
constexpr std::chrono::milliseconds kJemallocSnapshotMaxAge{100};

static JemallocStats JemallocSnapshot() {
  static std::mutex mu;
  static JemallocStats snapshot;
  static std::chrono::steady_clock::time_point refreshed;
  static bool have_snapshot = false;

  std::lock_guard<std::mutex> lock(mu);
  const auto now = std::chrono::steady_clock::now();
  if (!have_snapshot || now - refreshed >= kJemallocSnapshotMaxAge) {
    (void)ReadJemallocStats(&snapshot);
    refreshed = now;
    have_snapshot = true;
  }
  return snapshot;
}

// Gauge index -> JemallocStats field. The callback's state pointer points
// at an entry of this array (static storage, so it outlives the provider).
using JemallocField = uint64_t JemallocStats::*;
static const JemallocField kJemallocFields[] = {
    &JemallocStats::allocated, &JemallocStats::active,  &JemallocStats::resident,
    &JemallocStats::mapped,    &JemallocStats::nmalloc, &JemallocStats::ndalloc,
};

static void JemallocCallback(opentelemetry::metrics::ObserverResult observer, void* state) {
  const JemallocField field = *static_cast<const JemallocField*>(state);
  auto observer_long = opentelemetry::nostd::get<
      opentelemetry::nostd::shared_ptr<opentelemetry::metrics::ObserverResultT<int64_t>>>(observer);
  const JemallocStats stats = JemallocSnapshot();
  observer_long->Observe(static_cast<int64_t>(stats.*field));
}

// ------------------------------------------------------------
// Periodic metric reader option mapping
// ------------------------------------------------------------
static metrics_sdk::PeriodicExportingMetricReaderOptions CreatePeriodicMetricReaderOptions(
    const flowpipe::v1::ObservabilityConfig::MetricsConfig& cfg, bool debug) {
  metrics_sdk::PeriodicExportingMetricReaderOptions opts;

  if (cfg.collection_interval_ms() > 0) {
    opts.export_interval_millis = std::chrono::milliseconds(cfg.collection_interval_ms());
  }

  if (cfg.min_collection_interval_ms() > 0 &&
      opts.export_interval_millis < std::chrono::milliseconds(cfg.min_collection_interval_ms())) {
    opts.export_interval_millis = std::chrono::milliseconds(cfg.min_collection_interval_ms());
  }

  if (debug) {
    opts.export_interval_millis = std::chrono::milliseconds(500);
  }

  opts.export_timeout_millis = std::chrono::milliseconds(500);
  return opts;
}

// ------------------------------------------------------------
// Init metrics
// ------------------------------------------------------------
void InitMetrics(const flowpipe::v1::ObservabilityConfig* cfg, const GlobalDefaults& global,
                 bool debug) {
  auto& state = GetOtelState();

  if (!cfg || state.meter_provider) {
    return;
  }

  const auto& metrics_cfg = cfg->metrics();

  // ----------------------------------------------------------
  // Cache runtime flags
  // ----------------------------------------------------------
  state.stage_metrics_enabled = !metrics_cfg.stage_metrics_disabled();
  state.queue_metrics_enabled = !metrics_cfg.queue_metrics_disabled();
  state.flow_metrics_enabled = !metrics_cfg.flow_metrics_disabled();
  state.metrics_counters_only = metrics_cfg.counters_only();
  state.latency_histograms =
      !metrics_cfg.latency_histograms_disabled() && !state.metrics_counters_only;
  state.jemalloc_metrics_enabled = !metrics_cfg.jemalloc_metrics_disabled();

  if (!state.stage_metrics_enabled && !state.queue_metrics_enabled && !state.flow_metrics_enabled) {
    return;
  }

  // ----------------------------------------------------------
  // Endpoint & transport
  // ----------------------------------------------------------
  // A flow-level override (when policy allows it) is used as-is for either
  // transport. Otherwise gRPC uses the host:port default and HTTP its own
  // per-signal URL (http://localhost:4318/v1/<signal> unless configured).
  const bool endpoint_override = !cfg->otlp_endpoint().empty() && global.allow_endpoint_overrides;
  std::string endpoint = endpoint_override ? cfg->otlp_endpoint() : global.otlp_endpoint;
  auto transport = flowpipe::v1::OTLP_TRANSPORT_GRPC;

  if (cfg->transport() != flowpipe::v1::OTLP_TRANSPORT_UNSPECIFIED) {
    transport = cfg->transport();
  }

  // ----------------------------------------------------------
  // Exporter
  // ----------------------------------------------------------
  std::unique_ptr<metrics_sdk::PushMetricExporter> exporter;

  if (transport == flowpipe::v1::OTLP_TRANSPORT_HTTP) {
    otlp::OtlpHttpMetricExporterOptions opts;
    opts.url = endpoint_override ? endpoint : global.otlp_http_metrics_url;
    exporter = otlp::OtlpHttpMetricExporterFactory::Create(opts);
  } else {
    otlp::OtlpGrpcMetricExporterOptions opts;
    opts.endpoint = endpoint;
    opts.use_ssl_credentials = global.otlp_use_ssl_credentials;
    exporter = otlp::OtlpGrpcMetricExporterFactory::Create(opts);
  }

  // ----------------------------------------------------------
  // Metric reader
  // ----------------------------------------------------------
  auto reader_opts = CreatePeriodicMetricReaderOptions(metrics_cfg, debug);

  auto reader =
      metrics_sdk::PeriodicExportingMetricReaderFactory::Create(std::move(exporter), reader_opts);

  // ----------------------------------------------------------
  // Meter context
  // ----------------------------------------------------------
  auto context = metrics_sdk::MeterContextFactory::Create();
  context->AddMetricReader(std::move(reader));

  // ----------------------------------------------------------
  // Provider
  // ----------------------------------------------------------
  state.meter_provider = metrics_sdk::MeterProviderFactory::Create(std::move(context));

  std::shared_ptr<opentelemetry::metrics::MeterProvider> api_provider = state.meter_provider;

  opentelemetry::metrics::Provider::SetMeterProvider(api_provider);

  // ----------------------------------------------------------
  // jemalloc observable metrics
  // ----------------------------------------------------------
  if (!state.metrics_counters_only && state.jemalloc_metrics_enabled) {
    auto meter = api_provider->GetMeter("flowpipe.jemalloc");

    auto allocated = meter->CreateInt64ObservableGauge("flowpipe.jemalloc.allocated.bytes",
                                                       "jemalloc allocated bytes", "bytes");

    auto active = meter->CreateInt64ObservableGauge("flowpipe.jemalloc.active.bytes",
                                                    "jemalloc active bytes", "bytes");

    auto resident = meter->CreateInt64ObservableGauge("flowpipe.jemalloc.resident.bytes",
                                                      "jemalloc resident bytes", "bytes");

    auto mapped = meter->CreateInt64ObservableGauge("flowpipe.jemalloc.mapped.bytes",
                                                    "jemalloc mapped bytes", "bytes");
    auto nmalloc = meter->CreateInt64ObservableGauge(
        "flowpipe.jemalloc.nmalloc", "Total number of jemalloc allocations", "allocations");

    auto ndalloc = meter->CreateInt64ObservableGauge(
        "flowpipe.jemalloc.ndalloc", "Total number of jemalloc deallocations", "deallocations");

    state.jemalloc_instruments = {allocated, active, resident, mapped, nmalloc, ndalloc};

    // Same order as kJemallocFields.
    static_assert(std::size(kJemallocFields) == 6);
    for (size_t i = 0; i < state.jemalloc_instruments.size(); ++i) {
      state.jemalloc_instruments[i]->AddCallback(JemallocCallback,
                                                 const_cast<JemallocField*>(&kJemallocFields[i]));
    }
  }

  if (debug) {
    (void)fprintf(stderr,
                  "[otel] metrics enabled "
                  "(stage=%d queue=%d flow=%d histograms=%d counters_only=%d "
                  "jemalloc=%d)\n",
                  state.stage_metrics_enabled, state.queue_metrics_enabled,
                  state.flow_metrics_enabled, state.latency_histograms, state.metrics_counters_only,
                  state.jemalloc_metrics_enabled);
  }
}

}  // namespace flowpipe::observability

#else  // FLOWPIPE_ENABLE_OTEL

namespace flowpipe::observability {

void InitMetrics(const flowpipe::v1::ObservabilityConfig*, const GlobalDefaults&, bool) {}

}  // namespace flowpipe::observability

#endif
