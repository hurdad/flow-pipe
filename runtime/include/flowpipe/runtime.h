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
  // flow finishes. Returns:
  //  - 0 on a clean shutdown: in job mode once every worker has exited
  //    (sources ran dry and all queues drained), in streaming mode after
  //    SIGINT/SIGTERM (following the graceful drain, see README).
  //  - 128 + signo (143 for SIGTERM, 130 for SIGINT) for a job stopped by a
  //    signal before all of its stages finished: its output may be
  //    incomplete.
  //  - 1 if a stage failed, if a job dropped records for a schema mismatch,
  //    or if a streaming flow's workers all exit without being asked to stop.
  // Throws std::runtime_error for an invalid flow or a stage that fails to
  // load or configure.
  //
  // Only one run() may be active per process at a time (signal handling is
  // process-wide); a concurrent call throws std::runtime_error.
  int run(const flowpipe::v1::FlowSpec& spec);

 private:
  StageRegistry registry_;
};

}  // namespace flowpipe
