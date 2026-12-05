#include <sys/uio.h>
#include <unistd.h>

#include <cerrno>
#include <cstddef>
#include <cstdint>
#include <mutex>

#include "flowpipe/observability/logging.h"
#include "flowpipe/plugin.h"
#include "flowpipe/stage.h"

using namespace flowpipe;

namespace {

// Writes `data` followed by a newline to fd 1 with one writev() call.
//
// Not through the stdio `stdout` FILE: the runtime's spdlog console logger
// also writes there, and distro spdlog builds use fwrite_unlocked() under a
// mutex of their own, so a concurrent locked fwrite() from this sink can
// corrupt the FILE buffer and drop log lines and payloads. A single writev()
// also keeps payload and newline together when several sink workers
// (threads > 1) write at once. The mutex only matters for a partial write
// (a payload larger than a pipe can take at once), so that the remainder
// of one line is not interleaved with another worker's.
bool WriteLine(const uint8_t* data, size_t size) {
  static std::mutex write_mutex;
  std::lock_guard<std::mutex> lock(write_mutex);

  static const char kNewline = '\n';
  iovec iov[2] = {
      {const_cast<uint8_t*>(data), size},
      {const_cast<char*>(&kNewline), 1},
  };
  int iov_index = 0;
  while (iov_index < 2) {
    const ssize_t written = ::writev(STDOUT_FILENO, &iov[iov_index], 2 - iov_index);
    if (written < 0) {
      if (errno == EINTR) {
        continue;
      }
      return false;
    }
    auto remaining = static_cast<size_t>(written);
    while (iov_index < 2 && remaining >= iov[iov_index].iov_len) {
      remaining -= iov[iov_index].iov_len;
      ++iov_index;
    }
    if (iov_index < 2) {
      iov[iov_index].iov_base = static_cast<char*>(iov[iov_index].iov_base) + remaining;
      iov[iov_index].iov_len -= remaining;
    }
  }
  return true;
}

}  // namespace

class StdoutSink final : public ISinkStage {
 public:
  std::string name() const override {
    return "stdout_sink";
  }

  StdoutSink() {
    FP_LOG_INFO("stdout_sink constructed");
  }

  ~StdoutSink() override {
    FP_LOG_INFO("stdout_sink destroyed");
  }

  // Called once per payload by the runtime
  void consume(StageContext& ctx, const Payload& payload) override {
    if (ctx.stop.stop_requested()) {
      FP_LOG_DEBUG("stdout_sink stop requested, skipping payload");
      return;
    }

    if (payload.empty()) {
      FP_LOG_DEBUG("stdout_sink received empty payload");
      return;
    }

    // ----------------------------------------------------------
    // Write payload bytes + newline to stdout
    // ----------------------------------------------------------
    if (!WriteLine(payload.data(), payload.size)) {
      FP_LOG_WARN("stdout_sink failed to write payload to stdout");
    }
  }
};

extern "C" {

FLOWPIPE_PLUGIN_API IStage* flowpipe_create_stage() {
  FP_LOG_INFO("creating stdout_sink stage");
  return new StdoutSink();
}

FLOWPIPE_PLUGIN_API void flowpipe_destroy_stage(IStage* stage) {
  FP_LOG_INFO("destroying stdout_sink stage");
  delete stage;
}

}  // extern "C"
