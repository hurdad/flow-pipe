#include "flowpipe/stage_runner.h"

#include <chrono>
#include <cstring>
#include <exception>
#include <string>

#include "flowpipe/observability/logging_runtime.h"

#if FLOWPIPE_ENABLE_OTEL
#include <opentelemetry/trace/provider.h>
#include <opentelemetry/trace/span_context.h>
#include <opentelemetry/trace/span_id.h>
#include <opentelemetry/trace/trace_id.h>

#include "flowpipe/observability/observability_state.h"
#endif

namespace flowpipe {

// ------------------------------------------------------------
// Time helper (monotonic, nanoseconds)
// ------------------------------------------------------------
static inline uint64_t now_ns() noexcept {
  return std::chrono::duration_cast<std::chrono::nanoseconds>(
             std::chrono::steady_clock::now().time_since_epoch())
      .count();
}

// IStage::name() is plugin code and may throw. The runners call it before
// their own try/catch around produce()/process()/consume(), on a worker
// thread, where an escaping exception would std::terminate the process.
// Fall back to a placeholder so the stage still runs (and its later
// failures are still logged) under a recognisable name.
static std::string SafeStageName(const IStage* stage, const char* kind) {
  try {
    return stage->name();
  } catch (const std::exception& ex) {
    FP_LOG_ERROR_FMT("{} stage name() threw exception: {}", kind, ex.what());
  } catch (...) {
    FP_LOG_ERROR_FMT("{} stage name() threw unknown exception", kind);
  }
  return std::string("<unnamed ") + kind + " stage>";
}

// Schema mismatches drop the record. The first drop of each runner is
// logged as an error with the details; later ones only at debug level, since
// a misconfigured flow would otherwise log one error per record. The runtime
// reports the per-stage totals (RecordSchemaDrop) instead.
#define FP_LOG_SCHEMA_DROP(logged, ...) \
  do {                                  \
    if (!(logged)) {                    \
      (logged) = true;                  \
      FP_LOG_ERROR_FMT(__VA_ARGS__);    \
    } else {                            \
      FP_LOG_DEBUG_FMT(__VA_ARGS__);    \
    }                                   \
  } while (0)

static inline bool ValidateInputSchema(const QueueRuntime& queue, const Payload& payload,
                                       const char* stage_name, bool& logged) {
  if (queue.schema_id.empty()) {
    return true;
  }

  if (payload.meta.schema_id.empty()) {
    FP_LOG_SCHEMA_DROP(logged, "stage '{}' received payload without schema_id on queue '{}'",
                       stage_name, queue.name);
    return false;
  }

  if (payload.meta.schema_id != queue.schema_id) {
    FP_LOG_SCHEMA_DROP(
        logged, "stage '{}' received payload with schema_id '{}' on queue '{}' (expected '{}')",
        stage_name, payload.meta.schema_id, queue.name, queue.schema_id);
    return false;
  }

  return true;
}

static inline bool ApplyOutputSchema(const QueueRuntime& queue, Payload& payload,
                                     const char* stage_name, bool& logged) {
  if (queue.schema_id.empty()) {
    return true;
  }

  if (payload.meta.schema_id.empty()) {
    payload.meta.schema_id = queue.schema_id;
    return true;
  }

  if (payload.meta.schema_id != queue.schema_id) {
    FP_LOG_SCHEMA_DROP(
        logged, "stage '{}' produced payload with schema_id '{}' for queue '{}' (expected '{}')",
        stage_name, payload.meta.schema_id, queue.name, queue.schema_id);
    return false;
  }

  return true;
}

static inline void RecordSchemaDrop(StageMetrics* metrics, const std::string& stage_name) {
  if (metrics) {
    metrics->RecordStageError(stage_name.c_str());
    metrics->RecordSchemaDrop(stage_name.c_str());
  }
}

#if FLOWPIPE_ENABLE_OTEL

static inline bool StageSpansEnabled() noexcept {
  return flowpipe::observability::GetOtelState().stage_spans_enabled;
}

static opentelemetry::nostd::shared_ptr<opentelemetry::trace::Tracer> GetTracer() {
  auto provider = opentelemetry::trace::Provider::GetTracerProvider();
  return provider->GetTracer("flowpipe.runtime", "1.0.0");
}

// Build a parent span context from PayloadMeta (if present)
static opentelemetry::trace::SpanContext SpanContextFromPayload(const PayloadMeta& meta) {
  if (!meta.has_trace()) {
    return opentelemetry::trace::SpanContext::GetInvalid();
  }

  opentelemetry::trace::TraceId trace_id{
      opentelemetry::nostd::span<const uint8_t, PayloadMeta::trace_id_size>(meta.trace_id)};

  opentelemetry::trace::SpanId span_id{
      opentelemetry::nostd::span<const uint8_t, PayloadMeta::span_id_size>(meta.span_id)};

  opentelemetry::trace::TraceFlags flags{static_cast<uint8_t>(meta.flags & 0xFF)};

  return opentelemetry::trace::SpanContext{trace_id, span_id, flags, /*is_remote=*/true};
}

// Write child span context back into payload metadata
static inline void WriteSpanToPayload(const opentelemetry::trace::SpanContext& ctx,
                                      PayloadMeta& meta) noexcept {
  if (!ctx.IsValid()) {
    std::memset(meta.trace_id, 0, PayloadMeta::trace_id_size);
    std::memset(meta.span_id, 0, PayloadMeta::span_id_size);
    meta.flags = 0;
    return;
  }

  ctx.trace_id().CopyBytesTo(
      opentelemetry::nostd::span<uint8_t, PayloadMeta::trace_id_size>(meta.trace_id));

  ctx.span_id().CopyBytesTo(
      opentelemetry::nostd::span<uint8_t, PayloadMeta::span_id_size>(meta.span_id));

  meta.flags = ctx.trace_flags().flags();
}

#endif  // FLOWPIPE_ENABLE_OTEL

// ------------------------------------------------------------
// Source stage runner
// ------------------------------------------------------------
bool RunSourceStage(ISourceStage* stage, StageContext& ctx, QueueRuntime& output,
                    StageMetrics* metrics) {
  const std::string stage_name = SafeStageName(stage, "source");
  // Set when the plugin throws, so Runtime::run can report the failure.
  bool failed = false;
  bool schema_drop_logged = false;
  FP_LOG_DEBUG_FMT("source stage '{}' runner started", stage_name);

  while (!ctx.stop.stop_requested()) {
    Payload payload;

    const uint64_t start_ns = now_ns();
    bool produced = false;
    try {
      produced = stage->produce(ctx, payload);
    } catch (const std::exception& ex) {
      FP_LOG_ERROR_FMT("source stage '{}' threw exception: {}", stage_name, ex.what());
      if (metrics) {
        metrics->RecordStageError(stage_name.c_str());
      }
      failed = true;
      ctx.request_stop();
      break;
    } catch (...) {
      FP_LOG_ERROR_FMT("source stage '{}' threw unknown exception", stage_name);
      if (metrics) {
        metrics->RecordStageError(stage_name.c_str());
      }
      failed = true;
      ctx.request_stop();
      break;
    }
    const uint64_t end_ns = now_ns();

#if FLOWPIPE_ENABLE_OTEL
    // Create the span AFTER produce() so we can use the trace context that
    // produce() extracted from the incoming message (e.g. W3C traceparent from
    // NATS headers) as the parent.  Creating the span before produce() would
    // start it with no parent and WriteSpanToPayload would overwrite the
    // incoming context, breaking the link to the gateway/client trace.
    if (StageSpansEnabled() && produced) {
      auto tracer = GetTracer();
      auto parent_ctx = SpanContextFromPayload(payload.meta);

      opentelemetry::trace::StartSpanOptions opts;
      if (parent_ctx.IsValid()) {
        opts.parent = parent_ctx;
      }

      auto span = tracer->StartSpan(stage_name, opts);
      WriteSpanToPayload(span->GetContext(), payload.meta);
      span->End();
    }
#endif

    if (!produced) {
      FP_LOG_DEBUG_FMT("source stage '{}' returned no payload (terminating)", stage_name);
      break;
    }

    if (!ApplyOutputSchema(output, payload, stage_name.c_str(), schema_drop_logged)) {
      RecordSchemaDrop(metrics, stage_name);
      continue;
    }

    if (metrics) {
      metrics->RecordStageLatency(stage_name.c_str(), end_ns - start_ns);
    }

    payload.meta.enqueue_ts_ns = now_ns();
    if (!output.queue->push(std::move(payload), ctx.stop)) {
      FP_LOG_DEBUG_FMT("source stage '{}' output queue closed or stop requested", stage_name);
      break;
    }

    if (metrics) {
      metrics->RecordQueueEnqueue(output);
    }
  }

  FP_LOG_DEBUG_FMT("source stage '{}' runner exiting", stage_name);
  return failed;
}

// ------------------------------------------------------------
// Transform stage runner
// ------------------------------------------------------------
bool RunTransformStage(ITransformStage* stage, StageContext& ctx, QueueRuntime& input,
                       QueueRuntime& output, StageMetrics* metrics) {
  const std::string stage_name = SafeStageName(stage, "transform");
  // Set when the plugin throws, so Runtime::run can report the failure.
  bool failed = false;
  bool schema_drop_logged = false;
  FP_LOG_DEBUG_FMT("transform stage '{}' runner started", stage_name);

  while (!ctx.stop.stop_requested()) {
    auto item = input.queue->pop(ctx.stop);
    if (!item.has_value()) {
      if (ctx.stop.stop_requested()) {
        FP_LOG_DEBUG_FMT("transform stage '{}' stop requested", stage_name);
      } else {
        FP_LOG_DEBUG_FMT("transform stage '{}' input queue closed", stage_name);
      }
      break;
    }

    const Payload& in_payload = *item;

    if (metrics) {
      metrics->RecordQueueDequeue(input, in_payload);
    }

    if (!ValidateInputSchema(input, in_payload, stage_name.c_str(), schema_drop_logged)) {
      RecordSchemaDrop(metrics, stage_name);
      continue;
    }

#if FLOWPIPE_ENABLE_OTEL
    opentelemetry::nostd::shared_ptr<opentelemetry::trace::Span> span;
    std::unique_ptr<opentelemetry::trace::Scope> scope;

    if (StageSpansEnabled()) {
      auto tracer = GetTracer();
      auto parent_ctx = SpanContextFromPayload(in_payload.meta);

      opentelemetry::trace::StartSpanOptions opts;
      if (parent_ctx.IsValid()) {
        opts.parent = parent_ctx;
      }

      span = tracer->StartSpan(stage_name, opts);
      scope = std::make_unique<opentelemetry::trace::Scope>(tracer->WithActiveSpan(span));
    }
#endif

    Payload out_payload;
    out_payload.meta = in_payload.meta;

    const uint64_t start_ns = now_ns();
    try {
      stage->process(ctx, in_payload, out_payload);
    } catch (const std::exception& ex) {
      FP_LOG_ERROR_FMT("transform stage '{}' threw exception: {}", stage_name, ex.what());
      if (metrics) {
        metrics->RecordStageError(stage_name.c_str());
      }
      failed = true;
      ctx.request_stop();
      input.queue->close();  // wake peer workers blocked on pop()
#if FLOWPIPE_ENABLE_OTEL
      if (span) {
        span->End();
      }
#endif
      break;
    } catch (...) {
      FP_LOG_ERROR_FMT("transform stage '{}' threw unknown exception", stage_name);
      if (metrics) {
        metrics->RecordStageError(stage_name.c_str());
      }
      failed = true;
      ctx.request_stop();
      input.queue->close();  // wake peer workers blocked on pop()
#if FLOWPIPE_ENABLE_OTEL
      if (span) {
        span->End();
      }
#endif
      break;
    }
    const uint64_t end_ns = now_ns();

#if FLOWPIPE_ENABLE_OTEL
    if (span) {
      WriteSpanToPayload(span->GetContext(), out_payload.meta);
      span->End();
    }
#endif

    if (metrics) {
      metrics->RecordStageLatency(stage_name.c_str(), end_ns - start_ns);
    }

    if (!ApplyOutputSchema(output, out_payload, stage_name.c_str(), schema_drop_logged)) {
      RecordSchemaDrop(metrics, stage_name);
      continue;
    }

    out_payload.meta.enqueue_ts_ns = now_ns();
    if (!output.queue->push(std::move(out_payload), ctx.stop)) {
      FP_LOG_DEBUG_FMT("transform stage '{}' output queue closed or stop requested", stage_name);
      break;
    }

    if (metrics) {
      metrics->RecordQueueEnqueue(output);
    }
  }

  FP_LOG_DEBUG_FMT("transform stage '{}' runner exiting", stage_name);
  return failed;
}

// ------------------------------------------------------------
// Sink stage runner
// ------------------------------------------------------------
bool RunSinkStage(ISinkStage* stage, StageContext& ctx, QueueRuntime& input,
                  StageMetrics* metrics) {
  const std::string stage_name = SafeStageName(stage, "sink");
  // Set when the plugin throws, so Runtime::run can report the failure.
  bool failed = false;
  bool schema_drop_logged = false;
  FP_LOG_DEBUG_FMT("sink stage '{}' runner started", stage_name);

  while (!ctx.stop.stop_requested()) {
    auto item = input.queue->pop(ctx.stop);
    if (!item.has_value()) {
      if (ctx.stop.stop_requested()) {
        FP_LOG_DEBUG_FMT("sink stage '{}' stop requested", stage_name);
      } else {
        FP_LOG_DEBUG_FMT("sink stage '{}' input queue closed", stage_name);
      }
      break;
    }

    const Payload& payload = *item;

    if (metrics) {
      metrics->RecordQueueDequeue(input, payload);
    }

    if (!ValidateInputSchema(input, payload, stage_name.c_str(), schema_drop_logged)) {
      RecordSchemaDrop(metrics, stage_name);
      continue;
    }

#if FLOWPIPE_ENABLE_OTEL
    opentelemetry::nostd::shared_ptr<opentelemetry::trace::Span> span;
    std::unique_ptr<opentelemetry::trace::Scope> scope;

    if (StageSpansEnabled()) {
      auto tracer = GetTracer();
      auto parent_ctx = SpanContextFromPayload(payload.meta);

      opentelemetry::trace::StartSpanOptions opts;
      if (parent_ctx.IsValid()) {
        opts.parent = parent_ctx;
      }

      span = tracer->StartSpan(stage_name, opts);
      scope = std::make_unique<opentelemetry::trace::Scope>(tracer->WithActiveSpan(span));
    }
#endif

    const uint64_t start_ns = now_ns();
    try {
      stage->consume(ctx, payload);
    } catch (const std::exception& ex) {
      FP_LOG_ERROR_FMT("sink stage '{}' threw exception: {}", stage_name, ex.what());
      if (metrics) {
        metrics->RecordStageError(stage_name.c_str());
      }
      failed = true;
      ctx.request_stop();
#if FLOWPIPE_ENABLE_OTEL
      if (span) {
        span->End();
      }
#endif
      break;
    } catch (...) {
      FP_LOG_ERROR_FMT("sink stage '{}' threw unknown exception", stage_name);
      if (metrics) {
        metrics->RecordStageError(stage_name.c_str());
      }
      failed = true;
      ctx.request_stop();
#if FLOWPIPE_ENABLE_OTEL
      if (span) {
        span->End();
      }
#endif
      break;
    }
    const uint64_t end_ns = now_ns();

#if FLOWPIPE_ENABLE_OTEL
    if (span) {
      span->End();
    }
#endif

    if (metrics) {
      metrics->RecordStageLatency(stage_name.c_str(), end_ns - start_ns);
    }
  }

  FP_LOG_DEBUG_FMT("sink stage '{}' runner exiting", stage_name);
  return failed;
}

}  // namespace flowpipe
