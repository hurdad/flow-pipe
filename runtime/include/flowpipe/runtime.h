#pragma once

#include <memory>

#include "flowpipe/stage_factory.h"
#include "flowpipe/stage_registry.h"
#include "flowpipe/v1/flow.pb.h"

namespace flowpipe {

class Runtime {
 public:
  Runtime();

  // Uses `loader` to resolve stage plugins instead of the default
  // StageFactory (which dlopen()s from /opt/flow-pipe/plugins). Lets tests
  // run flows built from in-process fake stages.
  explicit Runtime(std::unique_ptr<StageLoader> loader);

  // Validates the flow, starts every stage's workers and blocks until the
  // flow finishes. Returns 0 on a clean shutdown: in job mode once every
  // worker has exited (sources ran dry and all queues drained), in streaming
  // mode after SIGINT/SIGTERM. Returns non-zero if a streaming flow's
  // workers all exit without being asked to stop. Throws std::runtime_error
  // for an invalid flow or a stage that fails to load or configure.
  int run(const flowpipe::v1::FlowSpec& spec);

 private:
  StageRegistry registry_;
};

}  // namespace flowpipe
