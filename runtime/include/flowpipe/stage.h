#pragma once

#include <cstdint>
#include <string>

#include "payload.h"
#include "stop_token.h"

// Version of the stage plugin ABI: the layout and semantics of every type in
// this header (StageContext, StopToken, Payload, the stage interfaces) and of
// the extern "C" entry points in plugin.h. Plugins export it through
// FLOWPIPE_DECLARE_STAGE_ABI() (plugin.h); StageFactory refuses to load a
// plugin that does not export it or reports a different value. Bump it on any
// change that would make a plugin built against the old headers misbehave.
#define FLOWPIPE_STAGE_ABI_VERSION 1u

namespace flowpipe {

constexpr uint32_t kStageAbiVersion = FLOWPIPE_STAGE_ABI_VERSION;

/**
 * Execution context passed to all stages.
 * Contains cooperative cancellation only.
 *
 * Runtime concerns (metrics, queues, timing)
 * are intentionally NOT exposed here.
 */
struct StageContext {
  StopToken stop;

  void request_stop() {
    stop.request_stop();
  }
};

/**
 * Base stage interface.
 */
struct IStage {
  virtual ~IStage() = default;
  virtual std::string name() const = 0;
};

/**
 * Source stage
 *
 * Produces payloads.
 * Return false to indicate end-of-stream.
 */
struct ISourceStage : IStage {
  virtual bool produce(StageContext& ctx, Payload& out) = 0;
};

/**
 * Transform stage
 *
 * Transforms one input payload into one output payload.
 */
struct ITransformStage : IStage {
  virtual void process(StageContext& ctx, const Payload& input, Payload& output) = 0;
};

/**
 * Sink stage
 *
 * Consumes payloads.
 */
struct ISinkStage : IStage {
  virtual void consume(StageContext& ctx, const Payload& input) = 0;
};

}  // namespace flowpipe
