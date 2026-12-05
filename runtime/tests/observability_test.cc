#include "flowpipe/observability/observability.h"

#include <gtest/gtest.h>

#include <chrono>
#include <cstdlib>
#include <string>

#include "flowpipe/observability/defaults.h"
#include "flowpipe/observability/jemalloc_stats.h"
#include "flowpipe/observability/logging.h"
#include "flowpipe/observability/observability_state.h"
#include "flowpipe/payload.h"
#include "flowpipe/queue_runtime.h"
#include "flowpipe/runtime.h"
#include "flowpipe/stage_metrics.h"
#include "flowpipe/v1/flow.pb.h"
#include "flowpipe/v1/observability.pb.h"

// Each TEST runs in its own process (gtest_discover_tests), so environment
// variables and the global OTel state do not leak between tests.

namespace flowpipe::observability {
namespace {

using flowpipe::v1::ObservabilityConfig;

// Nothing listens here: exports fail fast and are dropped, which is all these
// tests need. They exercise configuration and wiring, not delivery.
constexpr const char* kDeadEndpoint = "127.0.0.1:1";

void EnableAllSignalsInEnv() {
  setenv("FLOWPIPE_OBSERVABILITY_ENABLED", "true", 1);
  setenv("FLOWPIPE_METRICS_ENABLED", "1", 1);
  setenv("FLOWPIPE_TRACING_ENABLED", "TRUE", 1);
  setenv("FLOWPIPE_LOGS_ENABLED", "true", 1);
  setenv("FLOWPIPE_ALLOW_FLOW_ENDPOINT_OVERRIDES", "true", 1);
  setenv("FLOWPIPE_OTEL_ENDPOINT", kDeadEndpoint, 1);
}

ObservabilityConfig AllSignals() {
  ObservabilityConfig cfg;
  cfg.set_metrics_enabled(true);
  cfg.set_tracing_enabled(true);
  cfg.set_logs_enabled(true);
  cfg.set_otlp_endpoint(kDeadEndpoint);
  return cfg;
}

// Drive every hook the runtime uses so instruments, spans and log records are
// created against the configured providers.
void ExerciseSignals() {
  for (auto level :
       {LogLevel::Debug, LogLevel::Info, LogLevel::Warn, LogLevel::Error, LogLevel::Fatal}) {
    Log(level, "observability test record", __FILE__, __LINE__);
  }

  QueueRuntime queue;
  queue.name = "q";
  queue.capacity = 4;
  Payload payload(AllocatePayloadBuffer(4), 4);
  payload.meta.enqueue_ts_ns = 1;

  StageMetrics metrics;
  metrics.RecordQueueEnqueue(queue);
  metrics.RecordQueueDequeue(queue, payload);
  metrics.RecordStageLatency("stage", 1234);
  metrics.RecordStageError("stage");
}

// Runs a small job flow so stage_runner emits spans and metrics for real.
void RunPipeline() {
  flowpipe::v1::FlowSpec spec;
  spec.mutable_execution()->set_mode(flowpipe::v1::EXECUTION_MODE_JOB);
  auto* q = spec.add_queues();
  q->set_name("q1");
  q->set_capacity(8);
  auto* src = spec.add_stages();
  src->set_name("src");
  src->set_type("noop_source");
  src->set_plugin(FP_NOOP_SOURCE_PLUGIN);
  src->set_threads(1);
  src->set_output_queue("q1");
  (*src->mutable_config()->mutable_fields())["max_messages"].set_number_value(3);
  auto* sink = spec.add_stages();
  sink->set_name("sink");
  sink->set_type("stdout_sink");
  sink->set_plugin(FP_STDOUT_SINK_PLUGIN);
  sink->set_threads(1);
  sink->set_input_queue("q1");

  testing::internal::CaptureStdout();
  Runtime runtime;
  EXPECT_EQ(runtime.run(spec), 0);
  testing::internal::GetCapturedStdout();
}

// ------------------------------------------------------------------
// LoadFromEnv
// ------------------------------------------------------------------

TEST(ObservabilityDefaultsTest, DisabledByDefault) {
  unsetenv("FLOWPIPE_OBSERVABILITY_ENABLED");
  const GlobalDefaults d = LoadFromEnv();
  EXPECT_FALSE(d.observability_enabled);
  EXPECT_FALSE(d.metrics_enabled);
  EXPECT_FALSE(d.tracing_enabled);
  EXPECT_FALSE(d.logs_enabled);
  EXPECT_EQ(d.otlp_endpoint, "localhost:4317");
  EXPECT_FALSE(d.otlp_use_ssl_credentials);
  EXPECT_FALSE(d.allow_endpoint_overrides);
}

TEST(ObservabilityDefaultsTest, EnabledSignalsAndEndpointPrecedence) {
  EnableAllSignalsInEnv();
  setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "otlp:1", 1);
  setenv("OTEL_EXPORTER_OTLP_GRPC_ENDPOINT", "otlp-grpc:2", 1);
  setenv("FLOWPIPE_OTEL_GRPC_ENDPOINT", "flowpipe-grpc:3", 1);
  GlobalDefaults d = LoadFromEnv();
  EXPECT_TRUE(d.observability_enabled);
  EXPECT_TRUE(d.metrics_enabled);
  EXPECT_TRUE(d.tracing_enabled);
  EXPECT_TRUE(d.logs_enabled);
  EXPECT_TRUE(d.allow_endpoint_overrides);
  EXPECT_EQ(d.otlp_endpoint, "flowpipe-grpc:3");

  unsetenv("FLOWPIPE_OTEL_GRPC_ENDPOINT");
  EXPECT_EQ(LoadFromEnv().otlp_endpoint, kDeadEndpoint);
  unsetenv("FLOWPIPE_OTEL_ENDPOINT");
  EXPECT_EQ(LoadFromEnv().otlp_endpoint, "otlp-grpc:2");
  unsetenv("OTEL_EXPORTER_OTLP_GRPC_ENDPOINT");
  EXPECT_EQ(LoadFromEnv().otlp_endpoint, "otlp:1");
}

TEST(ObservabilityDefaultsTest, SslCredentialSelection) {
  unsetenv("FLOWPIPE_OTEL_USE_SSL_CREDENTIALS");
  setenv("OTEL_EXPORTER_OTLP_INSECURE", "false", 1);
  EXPECT_TRUE(LoadFromEnv().otlp_use_ssl_credentials);
  setenv("OTEL_EXPORTER_OTLP_INSECURE", "true", 1);
  EXPECT_FALSE(LoadFromEnv().otlp_use_ssl_credentials);
  setenv("OTEL_EXPORTER_OTLP_INSECURE", "maybe", 1);
  EXPECT_FALSE(LoadFromEnv().otlp_use_ssl_credentials);
  // The flow-pipe specific switch wins over the OTEL one.
  setenv("FLOWPIPE_OTEL_USE_SSL_CREDENTIALS", "1", 1);
  EXPECT_TRUE(LoadFromEnv().otlp_use_ssl_credentials);
  setenv("FLOWPIPE_OTEL_USE_SSL_CREDENTIALS", "0", 1);
  EXPECT_FALSE(LoadFromEnv().otlp_use_ssl_credentials);
}

TEST(ObservabilityDefaultsTest, OtlpHttpSignalUrl) {
  EXPECT_EQ(OtlpHttpSignalUrl("http://c:4318", "traces"), "http://c:4318/v1/traces");
  EXPECT_EQ(OtlpHttpSignalUrl("https://c:4318//", "logs"), "https://c:4318/v1/logs");
}

TEST(ObservabilityDefaultsTest, OtlpHttpUrlsDefaultToPort4318) {
  for (const char* var : {"OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "OTEL_EXPORTER_OTLP_LOGS_ENDPOINT",
                          "OTEL_EXPORTER_OTLP_METRICS_ENDPOINT", "FLOWPIPE_OTEL_HTTP_ENDPOINT",
                          "OTEL_EXPORTER_OTLP_ENDPOINT"}) {
    unsetenv(var);
  }
  GlobalDefaults d = LoadFromEnv();
  EXPECT_EQ(d.otlp_http_traces_url, "http://localhost:4318/v1/traces");
  EXPECT_EQ(d.otlp_http_logs_url, "http://localhost:4318/v1/logs");
  EXPECT_EQ(d.otlp_http_metrics_url, "http://localhost:4318/v1/metrics");
  // The gRPC default is unchanged.
  EXPECT_EQ(d.otlp_endpoint, "localhost:4317");

  // A host:port generic endpoint is the gRPC form, not a URL: ignored.
  setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "collector:4317", 1);
  EXPECT_EQ(LoadFromEnv().otlp_http_traces_url, "http://localhost:4318/v1/traces");

  // A URL generic endpoint gets the per-signal path appended.
  setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "http://collector:4318/", 1);
  d = LoadFromEnv();
  EXPECT_EQ(d.otlp_http_traces_url, "http://collector:4318/v1/traces");
  EXPECT_EQ(d.otlp_http_metrics_url, "http://collector:4318/v1/metrics");

  // FLOWPIPE_OTEL_HTTP_ENDPOINT wins over the generic OTEL variable.
  setenv("FLOWPIPE_OTEL_HTTP_ENDPOINT", "https://fp:4318", 1);
  EXPECT_EQ(LoadFromEnv().otlp_http_logs_url, "https://fp:4318/v1/logs");

  // Signal-specific variables are used as-is and win over everything.
  setenv("OTEL_EXPORTER_OTLP_LOGS_ENDPOINT", "http://logs:9999/custom", 1);
  d = LoadFromEnv();
  EXPECT_EQ(d.otlp_http_logs_url, "http://logs:9999/custom");
  EXPECT_EQ(d.otlp_http_traces_url, "https://fp:4318/v1/traces");
}

// ------------------------------------------------------------------
// jemalloc statistics
// ------------------------------------------------------------------

TEST(JemallocStatsTest, ReadsEveryStatistic) {
  JemallocStats stats;
  // Every mallctl name is valid (the old stats.nmalloc / stats.ndalloc were
  // not) and the epoch refresh succeeds.
  EXPECT_TRUE(ReadJemallocStats(&stats));
  EXPECT_FALSE(ReadJemallocStats(nullptr));
}

// ------------------------------------------------------------------
// InitFromProto / ShutdownObservability
// ------------------------------------------------------------------

TEST(ObservabilityInitTest, NullConfigWithObservabilityDisabled) {
  unsetenv("FLOWPIPE_OBSERVABILITY_ENABLED");
  InitFromProto(nullptr);
  ExerciseSignals();
  ShutdownObservability();
}

TEST(ObservabilityInitTest, NullConfigWithObservabilityEnabled) {
  // Signals are enabled globally, but every Init* needs a flow config.
  EnableAllSignalsInEnv();
  InitFromProto(nullptr);
  ExerciseSignals();
  ShutdownObservability();
}

// The remaining tests inspect OtelState, which only has members when OTEL
// is compiled in.
#if FLOWPIPE_ENABLE_OTEL

TEST(ObservabilityInitTest, AllSignalsGrpcBatchProcessors) {
  EnableAllSignalsInEnv();
  ObservabilityConfig cfg = AllSignals();
  cfg.set_debug(true);
  cfg.set_transport(flowpipe::v1::OTLP_TRANSPORT_GRPC);

  auto* tracing = cfg.mutable_tracing();
  tracing->set_processor(ObservabilityConfig::TracingConfig::TRACE_PROCESSOR_BATCH);
  tracing->set_stage_spans_enabled(true);
  tracing->set_queue_spans_enabled(true);
  tracing->set_record_spans_enabled(true);
  // export batch larger than the queue is clamped to the queue size.
  tracing->mutable_batch()->set_max_queue_size(8);
  tracing->mutable_batch()->set_max_export_batch_size(64);
  tracing->mutable_batch()->set_schedule_delay_ms(10);
  tracing->mutable_batch()->set_export_timeout_ms(50);

  auto* logging = cfg.mutable_logging();
  logging->set_processor(ObservabilityConfig::LoggingConfig::LOG_PROCESSOR_BATCH);
  logging->mutable_batch()->set_max_queue_size(8);
  logging->mutable_batch()->set_max_export_batch_size(4);
  logging->mutable_batch()->set_schedule_delay_ms(10);
  logging->mutable_batch()->set_export_timeout_ms(50);

  auto* metrics = cfg.mutable_metrics();
  metrics->set_collection_interval_ms(100);
  metrics->set_min_collection_interval_ms(200);

  InitFromProto(&cfg);
  auto& state = GetOtelState();
  EXPECT_TRUE(state.tracer_provider);
  EXPECT_TRUE(state.logger_provider);
  EXPECT_TRUE(state.meter_provider);

  // A second initialisation is a no-op for every signal.
  InitFromProto(&cfg);

  ExerciseSignals();
  RunPipeline();
  ShutdownObservability();
  EXPECT_FALSE(state.tracer_provider);
  EXPECT_FALSE(state.logger_provider);
  EXPECT_FALSE(state.meter_provider);
}

TEST(ObservabilityInitTest, AllSignalsHttpSimpleProcessorsCountersOnly) {
  EnableAllSignalsInEnv();
  ObservabilityConfig cfg = AllSignals();
  cfg.set_otlp_endpoint("http://127.0.0.1:1/v1");
  cfg.set_transport(flowpipe::v1::OTLP_TRANSPORT_HTTP);
  cfg.mutable_tracing()->set_processor(ObservabilityConfig::TracingConfig::TRACE_PROCESSOR_SIMPLE);
  cfg.mutable_logging()->set_processor(ObservabilityConfig::LoggingConfig::LOG_PROCESSOR_SIMPLE);
  cfg.mutable_metrics()->set_counters_only(true);
  cfg.mutable_metrics()->set_latency_histograms_disabled(true);

  InitFromProto(&cfg);
  ExerciseSignals();
  RunPipeline();
  ShutdownObservability();
}

TEST(ObservabilityInitTest, HttpTransportWithoutOverrideUsesHttpDefaults) {
  // No flow-level endpoint override: the HTTP exporters must get an
  // http:// URL (here the dead port), not the gRPC host:port default.
  EnableAllSignalsInEnv();
  unsetenv("FLOWPIPE_ALLOW_FLOW_ENDPOINT_OVERRIDES");
  setenv("FLOWPIPE_OTEL_HTTP_ENDPOINT", "http://127.0.0.1:1", 1);
  ObservabilityConfig cfg = AllSignals();
  cfg.set_transport(flowpipe::v1::OTLP_TRANSPORT_HTTP);
  cfg.mutable_metrics()->set_collection_interval_ms(50);

  InitFromProto(&cfg);
  auto& state = GetOtelState();
  EXPECT_TRUE(state.tracer_provider);
  EXPECT_TRUE(state.logger_provider);
  EXPECT_TRUE(state.meter_provider);
  EXPECT_EQ(state.jemalloc_instruments.size(), 6u);
  ExerciseSignals();
  // Force a collection so the jemalloc gauge callbacks run.
  // (The export itself fails: nothing listens there.)
  (void)state.meter_provider->ForceFlush(std::chrono::milliseconds(500));
  ShutdownObservability();
}

TEST(ObservabilityInitTest, MetricsWithoutJemallocOrHistograms) {
  EnableAllSignalsInEnv();
  ObservabilityConfig cfg;
  cfg.set_metrics_enabled(true);
  cfg.mutable_metrics()->set_jemalloc_metrics_disabled(true);
  cfg.mutable_metrics()->set_latency_histograms_disabled(true);
  cfg.mutable_metrics()->set_flow_metrics_disabled(true);

  InitFromProto(&cfg);
  ExerciseSignals();
  ShutdownObservability();
}

TEST(ObservabilityInitTest, AllMetricCategoriesDisabledSkipsMeterProvider) {
  EnableAllSignalsInEnv();
  ObservabilityConfig cfg;
  cfg.set_metrics_enabled(true);
  cfg.mutable_metrics()->set_stage_metrics_disabled(true);
  cfg.mutable_metrics()->set_queue_metrics_disabled(true);
  cfg.mutable_metrics()->set_flow_metrics_disabled(true);

  InitFromProto(&cfg);
  EXPECT_FALSE(GetOtelState().meter_provider);
  ExerciseSignals();
  ShutdownObservability();
}

TEST(ObservabilityInitTest, FlowConfigDisablesEverySignal) {
  EnableAllSignalsInEnv();
  ObservabilityConfig cfg;  // all *_enabled false
  InitFromProto(&cfg);
  auto& state = GetOtelState();
  EXPECT_FALSE(state.tracer_provider);
  EXPECT_FALSE(state.logger_provider);
  EXPECT_FALSE(state.meter_provider);
  EXPECT_FALSE(state.stage_metrics_enabled);
  ExerciseSignals();
  ShutdownObservability();
}

TEST(ObservabilityInitTest, EndpointOverrideIgnoredWithoutPolicy) {
  EnableAllSignalsInEnv();
  unsetenv("FLOWPIPE_ALLOW_FLOW_ENDPOINT_OVERRIDES");
  ObservabilityConfig cfg = AllSignals();
  cfg.set_otlp_endpoint("ignored:9");
  InitFromProto(&cfg);
  ExerciseSignals();
  ShutdownObservability();
}

#endif  // FLOWPIPE_ENABLE_OTEL

}  // namespace
}  // namespace flowpipe::observability
