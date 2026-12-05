#include "flowpipe/runtime.h"

#include <algorithm>
#include <atomic>
#include <cerrno>
#include <chrono>
#include <cstdint>
#include <cstdio>
#include <cstdlib>
#include <cstring>
#include <exception>
#include <functional>
#include <limits>
#include <map>
#include <memory>
#include <mutex>
#include <optional>
#ifdef __linux__
#include <pthread.h>
#include <sched.h>
#endif
#include <sstream>
#include <stdexcept>
#include <string>
#include <string_view>
#include <thread>
#include <unordered_map>
#include <unordered_set>
#include <utility>
#include <vector>

#include "flowpipe/bounded_queue.h"
#include "flowpipe/queue_runtime.h"
#include "flowpipe/signal_handler.h"
#include "flowpipe/stage_metrics.h"
#include "flowpipe/stage_runner.h"

// Logging
#include "flowpipe/observability/logging_runtime.h"

namespace flowpipe {
namespace {

std::optional<std::vector<uint32_t>> ResolveCpuPinning(const flowpipe::v1::FlowSpec& spec,
                                                       const std::string& stage_name) {
  // CPU pinning is only configurable when a Kubernetes execution context is present.
  if (!spec.has_kubernetes()) {
    return std::nullopt;
  }

  const auto& settings = spec.kubernetes();
  const auto& pinning = settings.cpu_pinning();
  const auto it = pinning.find(stage_name);
  if (it == pinning.end()) {
    return std::nullopt;
  }

  std::vector<uint32_t> cpus;
  cpus.reserve(it->second.cpu_size());
  for (const auto cpu : it->second.cpu()) {
    cpus.push_back(cpu);
  }

  return cpus;
}

std::string FormatCpuList(const std::vector<uint32_t>& cpus) {
  std::ostringstream oss;
  for (size_t i = 0; i < cpus.size(); ++i) {
    if (i > 0) {
      oss << ",";
    }
    oss << cpus[i];
  }
  return oss.str();
}

std::optional<int> ResolveRealtimePriority(const flowpipe::v1::StageSpec& stage) {
  if (!stage.has_realtime_priority()) {
    return std::nullopt;
  }

  return static_cast<int>(stage.realtime_priority());
}

void ValidateRealtimePriority(const std::string& stage_name, int priority) {
#ifdef __linux__
  const int policy = SCHED_FIFO;
  const int min_priority = sched_get_priority_min(policy);
  const int max_priority = sched_get_priority_max(policy);
  if (min_priority == -1 || max_priority == -1) {
    FP_LOG_WARN_FMT("unable to resolve real-time priority range for stage '{}'", stage_name);
    return;
  }

  if (priority < min_priority || priority > max_priority) {
    FP_LOG_ERROR_FMT("real-time priority configured for stage '{}' is {} but valid range is {}-{}",
                     stage_name, priority, min_priority, max_priority);
    throw std::runtime_error("invalid real-time priority for stage: " + stage_name);
  }
#else
  (void)stage_name;
  (void)priority;
#endif
}

void ApplyRealtimePriority(const std::string& stage_name, uint32_t worker_index, int priority) {
#ifdef __linux__
  const int policy = SCHED_FIFO;
  sched_param params{};
  params.sched_priority = priority;
  const int result = pthread_setschedparam(pthread_self(), policy, &params);
  if (result != 0) {
    // Typically EPERM: SCHED_FIFO needs CAP_SYS_NICE (or an RLIMIT_RTPRIO
    // allowance), which the restricted pod securityContext the controller
    // applies drops. The worker keeps running at normal priority.
    FP_LOG_WARN_FMT(
        "stage '{}' worker {} failed to set real-time priority {}: {} (SCHED_FIFO needs "
        "CAP_SYS_NICE; continuing at normal priority)",
        stage_name, worker_index, priority, std::strerror(result));
    return;
  }

  FP_LOG_INFO_FMT("stage '{}' worker {} set real-time priority {} (policy=FIFO)", stage_name,
                  worker_index, priority);
#else
  (void)stage_name;
  (void)worker_index;
  (void)priority;
  FP_LOG_WARN_FMT("real-time priority requested but not supported on this platform");
#endif
}

void ValidateCpuPinning(const std::string& stage_name, const std::vector<uint32_t>& cpus) {
#ifdef __linux__
  if (cpus.empty()) {
    return;
  }

  long configured_cpus = sysconf(_SC_NPROCESSORS_CONF);
  uint32_t max_cpu_id = CPU_SETSIZE;
  if (configured_cpus > 0 && configured_cpus < static_cast<long>(CPU_SETSIZE)) {
    max_cpu_id = static_cast<uint32_t>(configured_cpus);
  }

  std::unordered_set<uint32_t> seen;
  seen.reserve(cpus.size());
  for (const auto cpu : cpus) {
    if (cpu >= max_cpu_id) {
      FP_LOG_ERROR_FMT(
          "cpu pinning configured for stage '{}' includes invalid CPU id {} (valid range 0-{})",
          stage_name, cpu, max_cpu_id - 1);
      throw std::runtime_error("invalid cpu pinning for stage: " + stage_name);
    }

    if (!seen.insert(cpu).second) {
      FP_LOG_ERROR_FMT("cpu pinning configured for stage '{}' includes duplicate CPU id {}",
                       stage_name, cpu);
      throw std::runtime_error("duplicate cpu pinning for stage: " + stage_name);
    }
  }
#else
  (void)stage_name;
  (void)cpus;
#endif
}

void ApplyCpuPinning(const std::string& stage_name, uint32_t worker_index,
                     const std::vector<uint32_t>& cpus) {
#ifdef __linux__
  // Empty pinning lists indicate configuration errors, but the worker can still run.
  if (cpus.empty()) {
    FP_LOG_WARN_FMT("cpu pinning requested for stage '{}' but no CPUs configured", stage_name);
    return;
  }

  cpu_set_t mask;
  CPU_ZERO(&mask);
  for (const auto cpu : cpus) {
    CPU_SET(cpu, &mask);
  }

  const int result = pthread_setaffinity_np(pthread_self(), sizeof(mask), &mask);
  if (result != 0) {
    FP_LOG_WARN_FMT("stage '{}' worker {} failed to set cpu affinity: {}", stage_name, worker_index,
                    std::strerror(result));
    return;
  }

  FP_LOG_INFO_FMT("stage '{}' worker {} pinned to CPUs [{}]", stage_name, worker_index,
                  FormatCpuList(cpus));
#else
  (void)stage_name;
  (void)worker_index;
  (void)cpus;
  FP_LOG_WARN_FMT("cpu pinning requested but not supported on this platform");
#endif
}

// ------------------------------------------------------------
// Resource limits
// ------------------------------------------------------------
// A flow spec comes from the control plane (or a user's YAML) and is not
// trusted to be sane: each stage thread is a real OS thread and a queue's
// capacity bounds how many payloads it may buffer. These caps keep a typo
// (threads: 100000) from exhausting the node. All can be raised per process
// with the environment variables below.
constexpr uint64_t kDefaultMaxStageThreads = 1024;
constexpr uint64_t kDefaultMaxTotalThreads = 4096;
constexpr uint64_t kDefaultMaxQueueCapacity = uint64_t{1} << 24;  // 16M payloads
constexpr const char* kMaxStageThreadsEnv = "FLOWPIPE_MAX_STAGE_THREADS";
constexpr const char* kMaxTotalThreadsEnv = "FLOWPIPE_MAX_TOTAL_THREADS";
constexpr const char* kMaxQueueCapacityEnv = "FLOWPIPE_MAX_QUEUE_CAPACITY";

// Graceful shutdown: how long the first SIGINT/SIGTERM waits for stages to
// drain the queues after the sources have been stopped (0 = no drain).
// The default fits inside the 30s terminationGracePeriodSeconds the
// controller gives runtime pods.
constexpr uint64_t kDefaultDrainTimeoutMs = 10000;
constexpr const char* kDrainTimeoutEnv = "FLOWPIPE_DRAIN_TIMEOUT_MS";

// Streaming flows log dropped-record warnings at most this often.
constexpr std::chrono::seconds kSchemaDropWarnInterval{10};

// Reads a non-negative decimal integer from the environment. Only plain
// ASCII digits are accepted (no sign, whitespace, or trailing junk: strtoull
// alone would take " +12"), and the value must fit in uint64_t and, unless
// `allow_zero`, be positive. Anything else, including an empty value, logs a
// warning and returns `fallback`. Read on every run() so tests can override
// it.
uint64_t DecimalFromEnv(const char* env_name, uint64_t fallback, bool allow_zero) {
  const char* raw = std::getenv(env_name);
  if (raw == nullptr) {
    return fallback;
  }

  const std::string_view text(raw);
  const bool all_digits = !text.empty() && std::all_of(text.begin(), text.end(),
                                                       [](char c) { return c >= '0' && c <= '9'; });
  uint64_t value = 0;
  bool valid = all_digits;
  if (valid) {
    errno = 0;
    char* end = nullptr;
    const unsigned long long parsed = std::strtoull(raw, &end, 10);
    valid = errno == 0 && end == raw + text.size() &&
            parsed <= std::numeric_limits<uint64_t>::max() && (allow_zero || parsed != 0);
    value = static_cast<uint64_t>(parsed);
  }
  if (!valid) {
    FP_LOG_WARN_FMT("ignoring invalid {}='{}' (expected a {} decimal integer); using {}", env_name,
                    raw, allow_zero ? "non-negative" : "positive", fallback);
    return fallback;
  }
  return value;
}

uint64_t LimitFromEnv(const char* env_name, uint64_t fallback) {
  return DecimalFromEnv(env_name, fallback, /*allow_zero=*/false);
}

// ------------------------------------------------------------
// Stage wiring validation
// ------------------------------------------------------------
// Runs before any plugin is loaded or thread started, so a malformed flow
// fails with an error naming the stage and queue instead of an
// unordered_map::at exception or, in job mode, a flow that never finishes.
//
// Returns the number of producer worker threads per queue; the runtime uses
// it to close each queue once its last producer has exited.
std::unordered_map<std::string, uint32_t> ValidateStageWiring(
    const flowpipe::v1::FlowSpec& spec,
    const std::unordered_map<std::string, std::shared_ptr<QueueRuntime>>& queues,
    uint64_t max_stage_threads, uint64_t max_total_threads) {
  std::unordered_set<std::string> stage_names;
  // uint64_t accumulators: the per-queue sum of worker threads is checked
  // against uint32_t below instead of silently wrapping.
  std::unordered_map<std::string, uint64_t> producers;
  std::unordered_map<std::string, uint64_t> consumers;
  // Queue graph: input queue -> output queue for every stage with both.
  std::unordered_map<std::string, std::vector<std::string>> edges;
  // Sum over all stages; each stage is capped at max_stage_threads first, so
  // this cannot overflow for any realistic number of stages.
  uint64_t total_threads = 0;

  for (const auto& s : spec.stages()) {
    const std::string& name = s.name();

    if (!stage_names.insert(name).second) {
      FP_LOG_ERROR_FMT("duplicate stage name '{}'", name);
      throw std::runtime_error("duplicate stage name: " + name);
    }

    if (s.threads() < 1) {
      FP_LOG_ERROR_FMT("invalid stage '{}': threads must be >= 1", name);
      throw std::runtime_error("stage threads must be >= 1: " + name);
    }

    if (s.threads() > max_stage_threads) {
      FP_LOG_ERROR_FMT("invalid stage '{}': threads={} exceeds the maximum of {} (set {} to raise)",
                       name, s.threads(), max_stage_threads, kMaxStageThreadsEnv);
      throw std::runtime_error("stage threads exceed maximum (" +
                               std::to_string(max_stage_threads) + "): " + name);
    }

    total_threads += s.threads();
    if (total_threads > max_total_threads) {
      FP_LOG_ERROR_FMT(
          "invalid flow: stages request more than the maximum of {} threads in total (at stage "
          "'{}'; set {} to raise)",
          max_total_threads, name, kMaxTotalThreadsEnv);
      throw std::runtime_error("total stage threads exceed maximum (" +
                               std::to_string(max_total_threads) + ") at stage: " + name);
    }

    if (s.has_input_queue() && queues.find(s.input_queue()) == queues.end()) {
      FP_LOG_ERROR_FMT("stage '{}' references unknown input queue '{}'", name, s.input_queue());
      throw std::runtime_error("stage '" + name + "' references unknown input queue '" +
                               s.input_queue() + "'");
    }

    if (s.has_output_queue() && queues.find(s.output_queue()) == queues.end()) {
      FP_LOG_ERROR_FMT("stage '{}' references unknown output queue '{}'", name, s.output_queue());
      throw std::runtime_error("stage '" + name + "' references unknown output queue '" +
                               s.output_queue() + "'");
    }

    if (s.has_input_queue() && s.has_output_queue() && s.input_queue() == s.output_queue()) {
      FP_LOG_ERROR_FMT("stage '{}' uses queue '{}' as both input and output", name,
                       s.input_queue());
      throw std::runtime_error("stage '" + name + "' uses queue '" + s.input_queue() +
                               "' as both input and output");
    }

    if (s.has_input_queue()) {
      consumers[s.input_queue()] += s.threads();
    }
    if (s.has_output_queue()) {
      producers[s.output_queue()] += s.threads();
    }
    if (s.has_input_queue() && s.has_output_queue()) {
      edges[s.input_queue()].push_back(s.output_queue());
    }
  }

  // Every queue a stage touches needs both ends: a queue nobody reads fills
  // up and blocks its producers forever, and a queue nobody writes is never
  // closed, so its consumers never see end-of-stream. Queues no stage
  // references are harmless and allowed.
  for (const auto& [queue, count] : producers) {
    if (consumers.find(queue) == consumers.end()) {
      FP_LOG_ERROR_FMT("queue '{}' has producers but no consuming stage", queue);
      throw std::runtime_error("queue has producers but no consumer: " + queue);
    }
    if (count > std::numeric_limits<uint32_t>::max()) {
      FP_LOG_ERROR_FMT("queue '{}' has too many producer threads ({})", queue, count);
      throw std::runtime_error("too many producer threads for queue: " + queue);
    }
  }
  for (const auto& [queue, count] : consumers) {
    (void)count;
    if (producers.find(queue) == producers.end()) {
      FP_LOG_ERROR_FMT("queue '{}' has consumers but no producing stage", queue);
      throw std::runtime_error("queue has consumers but no producer: " + queue);
    }
  }

  // Reject cycles (q1 -> A -> q2 -> B -> q1): every queue on a cycle is
  // closed only when its producers exit, and they in turn wait for it, so a
  // cyclic flow can never complete. Iterative DFS with three colours.
  enum class Mark : uint8_t { kUnvisited, kInProgress, kDone };
  std::unordered_map<std::string, Mark> marks;
  for (const auto& [start, unused] : edges) {
    (void)unused;
    if (marks[start] != Mark::kUnvisited) {
      continue;
    }
    // Stack of (queue, index of next edge to explore).
    std::vector<std::pair<std::string, size_t>> stack;
    stack.emplace_back(start, 0);
    marks[start] = Mark::kInProgress;
    while (!stack.empty()) {
      auto& [queue, next] = stack.back();
      const auto it = edges.find(queue);
      if (it == edges.end() || next >= it->second.size()) {
        marks[queue] = Mark::kDone;
        stack.pop_back();
        continue;
      }
      const std::string target = it->second[next++];
      const Mark mark = marks[target];
      if (mark == Mark::kInProgress) {
        FP_LOG_ERROR_FMT("flow contains a cycle through queue '{}'", target);
        throw std::runtime_error("flow contains a cycle through queue: " + target);
      }
      if (mark == Mark::kUnvisited) {
        marks[target] = Mark::kInProgress;
        stack.emplace_back(target, 0);
      }
    }
  }

  std::unordered_map<std::string, uint32_t> producer_threads;
  producer_threads.reserve(producers.size());
  for (const auto& [queue, count] : producers) {
    producer_threads.emplace(queue, static_cast<uint32_t>(count));
  }
  return producer_threads;
}

// Installs the SIGINT/SIGTERM handlers for the duration of Runtime::run()
// and restores the previous dispositions on every exit path, so the process
// (or the next run()) is not left pointing at a dead stop flag.
class ScopedSignalHandler {
 public:
  explicit ScopedSignalHandler(std::atomic<bool>& stop_flag) {
    SignalHandler::install(stop_flag);
  }
  ~ScopedSignalHandler() {
    SignalHandler::uninstall();
  }
  ScopedSignalHandler(const ScopedSignalHandler&) = delete;
  ScopedSignalHandler& operator=(const ScopedSignalHandler&) = delete;
};

// Runtime::run() is single-instance per process: SignalHandler keeps the
// signal state and the stop flag in globals. A second run() started while
// one is active (from another thread, or another Runtime object) would
// replace the first run's handlers and flag, so it is refused instead.
std::atomic<bool> g_run_active{false};

class ScopedRunGuard {
 public:
  ScopedRunGuard() {
    if (g_run_active.exchange(true)) {
      throw std::runtime_error(
          "Runtime::run() is already active in this process; only one flow can run at a time "
          "(signal handling is process-wide)");
    }
  }
  ~ScopedRunGuard() {
    g_run_active.store(false);
  }
  ScopedRunGuard(const ScopedRunGuard&) = delete;
  ScopedRunGuard& operator=(const ScopedRunGuard&) = delete;
};

// The StageMetrics the runtime hands to its workers: the OTel metrics of the
// base class plus a per-stage count of records dropped for a schema
// mismatch, which decides the job's exit code and the streaming warnings.
class RuntimeStageMetrics final : public StageMetrics {
 public:
  void RecordSchemaDrop(const char* stage_name) noexcept override {
    total_.fetch_add(1, std::memory_order_relaxed);
    try {
      std::lock_guard<std::mutex> lock(mu_);
      ++per_stage_[stage_name];
    } catch (...) {
      // Allocation failure: the total above is still right, only the
      // per-stage breakdown misses this record.
      unattributed_.fetch_add(1, std::memory_order_relaxed);
    }
  }

  uint64_t total_schema_drops() const noexcept {
    return total_.load(std::memory_order_relaxed);
  }

  // "stage 'a': 3, stage 'b': 1", in stage-name order.
  std::string SchemaDropSummary() const {
    std::lock_guard<std::mutex> lock(mu_);
    std::string out;
    for (const auto& [stage, count] : per_stage_) {
      if (!out.empty()) {
        out += ", ";
      }
      out += "stage '" + stage + "': " + std::to_string(count);
    }
    if (const uint64_t n = unattributed_.load(std::memory_order_relaxed); n > 0) {
      out += (out.empty() ? "" : ", ") + std::string("unattributed: ") + std::to_string(n);
    }
    return out;
  }

 private:
  std::atomic<uint64_t> total_{0};
  std::atomic<uint64_t> unattributed_{0};
  mutable std::mutex mu_;
  std::map<std::string, uint64_t> per_stage_;
};

// Runs `log` (an FP_LOG_* call) where an exception must not escape: the
// worker bookkeeping in Runtime::run(). Formatting a message allocates and
// can throw; losing that one message is the lesser evil.
template <typename F>
void LogNoThrow(F&& log) noexcept {
  try {
    std::forward<F>(log)();
  } catch (...) {
    (void)std::fputs("flowpipe: failed to emit a log message\n", stderr);
  }
}

// Thread placement settings applied by every worker of a stage.
struct WorkerPlacement {
  std::vector<uint32_t> pinning_cpus;  // empty: no pinning
  std::optional<int> realtime_priority;
};

}  // namespace

Runtime::Runtime() = default;

Runtime::Runtime(std::unique_ptr<StageLoader> loader) : registry_(std::move(loader)) {}

int Runtime::run(const flowpipe::v1::FlowSpec& spec) {
  // Must be first: throws, touching nothing, if another run() is active.
  ScopedRunGuard run_guard;

  FP_LOG_INFO_FMT("runtime starting: {} stages, {} queues", spec.stages_size(), spec.queues_size());

  // Hard stop: every worker exits at its next check and blocked queue calls
  // return. Requested when a job finishes, when a stage fails, and when the
  // drain after a signal is skipped or times out.
  std::atomic<bool> stop_flag{false};
  StopToken stop{&stop_flag};
  // Source-only stop: the first SIGINT/SIGTERM sets just this flag, so the
  // sources stop producing while transforms and sinks keep draining what is
  // already queued (graceful drain). Sources get their own StageContext
  // around this flag; the plugin ABI (StageContext/StopToken) is unchanged.
  // It is always set together with (after) a hard stop as well.
  std::atomic<bool> source_stop_flag{false};
  StopToken source_stop{&source_stop_flag};
  const bool auto_shutdown =
      spec.has_execution() && spec.execution().mode() == flowpipe::v1::EXECUTION_MODE_JOB;
  // Number of worker threads that have not finished yet. Set to the total
  // before the first thread starts (see below), never incremented per
  // thread: otherwise a fast job could drive it to zero, and request stop,
  // before later stages' threads exist, and those would exit at once
  // without draining their input queues.
  std::atomic<size_t> active_workers{0};
  // Set by any worker whose plugin threw; run() then exits non-zero so a
  // failed job is not reported as a success.
  std::atomic<bool> stage_failed{false};
  const uint64_t max_stage_threads = LimitFromEnv(kMaxStageThreadsEnv, kDefaultMaxStageThreads);
  const uint64_t max_total_threads = LimitFromEnv(kMaxTotalThreadsEnv, kDefaultMaxTotalThreads);
  const uint64_t max_queue_capacity = LimitFromEnv(kMaxQueueCapacityEnv, kDefaultMaxQueueCapacity);
  const uint64_t drain_timeout_ms =
      DecimalFromEnv(kDrainTimeoutEnv, kDefaultDrainTimeoutMs, /*allow_zero=*/true);

  // ------------------------------------------------------------
  // Create runtime queues (QueueRuntime)
  // ------------------------------------------------------------
  std::unordered_map<std::string, std::shared_ptr<QueueRuntime>> queues;

  for (const auto& q : spec.queues()) {
    // Validate queue configuration before allocating runtime structures.
    FP_LOG_DEBUG_FMT("configuring queue '{}' capacity={}", q.name(), q.capacity());

    if (q.capacity() == 0) {
      FP_LOG_ERROR_FMT("invalid queue '{}': capacity must be > 0", q.name());
      throw std::runtime_error("queue capacity must be > 0: " + q.name());
    }

    if (q.capacity() > max_queue_capacity) {
      FP_LOG_ERROR_FMT(
          "invalid queue '{}': capacity={} exceeds the maximum of {} (set {} to raise)", q.name(),
          q.capacity(), max_queue_capacity, kMaxQueueCapacityEnv);
      throw std::runtime_error("queue capacity exceeds maximum (" +
                               std::to_string(max_queue_capacity) + "): " + q.name());
    }

    if (q.has_schema() && q.schema().schema_id().empty()) {
      FP_LOG_ERROR_FMT("invalid queue '{}': schema_id is required when schema is set", q.name());
      throw std::runtime_error("queue schema_id is required: " + q.name());
    }

    if (queues.find(q.name()) != queues.end()) {
      FP_LOG_ERROR_FMT("duplicate queue name '{}'", q.name());
      throw std::runtime_error("duplicate queue name: " + q.name());
    }

    auto qr = std::make_shared<QueueRuntime>();
    qr->name = q.name();
    qr->capacity = q.capacity();
    if (q.has_schema()) {
      qr->schema_id = q.schema().schema_id();
    }

    auto queue_type = q.type();
    if (queue_type == flowpipe::v1::QUEUE_TYPE_UNSPECIFIED) {
      queue_type = flowpipe::v1::QUEUE_TYPE_IN_MEMORY;
    }

    if (queue_type != flowpipe::v1::QUEUE_TYPE_IN_MEMORY) {
      FP_LOG_ERROR_FMT("unsupported queue type {} for queue '{}'", static_cast<int>(queue_type),
                       q.name());
      throw std::runtime_error("unsupported queue type for queue: " + q.name());
    }

    qr->queue = std::make_shared<BoundedQueue<Payload>>(q.capacity());

    queues.emplace(qr->name, std::move(qr));
  }

  FP_LOG_INFO_FMT("initialized {} runtime queues", queues.size());

  // Validate names, thread counts and queue wiring before loading any plugin.
  const auto producer_threads =
      ValidateStageWiring(spec, queues, max_stage_threads, max_total_threads);

  std::vector<std::shared_ptr<IQueue<Payload>>> runtime_queues;
  runtime_queues.reserve(queues.size());
  for (const auto& kv : queues) {
    // Track the concrete queues so we can close them on shutdown.
    runtime_queues.push_back(kv.second->queue);
  }

  // relay() (main loop below) turns the first SIGINT/SIGTERM into a source
  // stop, i.e. the start of a graceful drain.
  ScopedSignalHandler signal_guard(source_stop_flag);

  // ------------------------------------------------------------
  // Shared context + metrics
  // ------------------------------------------------------------
  // Runtime-owned contexts and metrics facade shared by all stage workers:
  // transforms and sinks observe the hard stop, sources the source stop.
  StageContext ctx{stop};
  StageContext source_ctx{source_stop};
  RuntimeStageMetrics metrics;

  std::vector<std::thread> threads;
  std::unordered_map<std::string, std::shared_ptr<std::atomic<uint32_t>>> queue_producer_workers;
  for (const auto& [queue, count] : producer_threads) {
    queue_producer_workers.emplace(queue, std::make_shared<std::atomic<uint32_t>>(count));
  }

  // Called by every worker thread as its last action. In job mode the worker
  // that brings the count to zero ends the run; because the count starts at
  // the total, that is only the case once every worker of every stage has
  // finished (consumers finish only when their input is closed and drained).
  auto on_worker_exit = [&active_workers, &stop, auto_shutdown]() noexcept {
    if (active_workers.fetch_sub(1) == 1 && auto_shutdown) {
      stop.request_stop();
    }
  };

  // Body of every worker thread. `body` runs the stage loop and returns true
  // if the stage failed. Everything else a worker does (placement, logging,
  // closing its output queue, destroying its stage instance) can throw too,
  // and an exception escaping a std::thread calls std::terminate; so every
  // step is guarded and the exit accounting always runs: the output queue
  // is closed by the last producer and on_worker_exit() is always called,
  // otherwise downstream stages, or the whole job, would wait forever.
  auto run_worker = [&](const char* kind, const std::string& stage_name, uint32_t index,
                        IStage* worker_stage, const WorkerPlacement& placement,
                        const std::shared_ptr<QueueRuntime>& out,
                        const std::shared_ptr<std::atomic<uint32_t>>& remaining_producers,
                        const std::function<bool()>& body) noexcept {
    bool failed = false;
    try {
      if (!placement.pinning_cpus.empty()) {
        ApplyCpuPinning(stage_name, index, placement.pinning_cpus);
      }
      if (placement.realtime_priority.has_value()) {
        ApplyRealtimePriority(stage_name, index, placement.realtime_priority.value());
      }
      FP_LOG_DEBUG_FMT("stage '{}' {} worker {} started", stage_name, kind, index);
      failed = body();
    } catch (const std::exception& ex) {
      failed = true;
      LogNoThrow([&] {
        FP_LOG_ERROR_FMT("stage '{}' {} worker {} failed: {}", stage_name, kind, index, ex.what());
      });
    } catch (...) {
      failed = true;
      LogNoThrow([&] {
        FP_LOG_ERROR_FMT("stage '{}' {} worker {} failed with an unknown exception", stage_name,
                         kind, index);
      });
    }
    if (failed) {
      stage_failed.store(true);
      // The runners already stop the flow for transforms and sinks; a
      // source's runner only sees its own (source) stop token.
      stop.request_stop();
    }

    if (remaining_producers && remaining_producers->fetch_sub(1) == 1) {
      LogNoThrow([&] {
        FP_LOG_DEBUG_FMT("stage '{}' {} worker {} closing shared output queue", stage_name, kind,
                         index);
      });
      try {
        out->queue->close();
      } catch (...) {
        // close() only fails if its mutex does; the main thread closes
        // every queue on shutdown anyway.
        stop.request_stop();
      }
    }

    try {
      registry_.destroy_stage(worker_stage);
    } catch (...) {
      stage_failed.store(true);
      LogNoThrow([&] {
        FP_LOG_ERROR_FMT("stage '{}' {} worker {}: destroying the stage instance threw", stage_name,
                         kind, index);
      });
    }

    LogNoThrow(
        [&] { FP_LOG_DEBUG_FMT("stage '{}' {} worker {} stopped", stage_name, kind, index); });
    on_worker_exit();
  };

  auto join_workers = [&threads]() {
    for (auto& t : threads) {
      if (t.joinable()) {
        t.join();
      }
    }
  };

  auto close_runtime_queues = [&runtime_queues]() {
    for (const auto& queue : runtime_queues) {
      queue->close();
    }
  };

  // Payload buffers are allocated inside stage plugins (AllocatePayloadBuffer
  // is inline), so their shared_ptr control blocks live in plugin code. Drop
  // every queued payload while the plugins are still loaded; destroying them
  // after registry_.shutdown() would call into unloaded code.
  auto release_queues = [&runtime_queues, &queues]() {
    runtime_queues.clear();
    queues.clear();
  };

  // ------------------------------------------------------------
  // Wire stages (runtime owns execution)
  // ------------------------------------------------------------
  int exit_code = 0;
  // Signal that stopped the flow (0: none), and whether workers were still
  // running when it arrived (a job that had already finished is complete).
  int stop_signal = 0;
  bool signal_interrupted_work = false;
  try {
    // Count every worker up front, before any thread can start and exit.
    size_t total_workers = 0;
    for (const auto& stage_spec : spec.stages()) {
      total_workers += stage_spec.threads();
    }
    active_workers.store(total_workers);

    for (const auto& s : spec.stages()) {
      const std::string& stage_name = s.name();
      FP_LOG_INFO_FMT("initializing stage '{}' type={} threads={}", stage_name, s.type(),
                      s.threads());

      const bool has_input = s.has_input_queue();
      const bool has_output = s.has_output_queue();
      WorkerPlacement placement;
      const auto stage_pinning = ResolveCpuPinning(spec, stage_name);
      if (stage_pinning.has_value()) {
        placement.pinning_cpus = stage_pinning.value();
        if (placement.pinning_cpus.empty()) {
          FP_LOG_WARN_FMT("cpu pinning configured for stage '{}' but no CPUs specified",
                          stage_name);
        }
        ValidateCpuPinning(stage_name, placement.pinning_cpus);
      }
      placement.realtime_priority = ResolveRealtimePriority(s);
      if (placement.realtime_priority.has_value()) {
        ValidateRealtimePriority(stage_name, placement.realtime_priority.value());
      }

      // Resolve plugin name: explicit plugin wins, otherwise default to type-based naming.
      const std::string plugin_name = s.has_plugin() ? s.plugin() : "libstage_" + s.type() + ".so";
      IStage* stage = registry_.create_stage(plugin_name, &s.config());
      enum class StageKind { kSource, kTransform, kSink };
      StageKind kind;

      // ----------------------------
      // Source stage
      // ----------------------------
      if (dynamic_cast<ISourceStage*>(stage)) {
        kind = StageKind::kSource;
        FP_LOG_DEBUG_FMT("stage '{}' detected as SOURCE", stage_name);

        if (has_input || !has_output) {
          FP_LOG_ERROR_FMT("invalid source stage wiring for '{}'", stage_name);
          registry_.destroy_stage(stage);
          throw std::runtime_error("invalid source stage wiring: " + stage_name);
        }

      } else if (dynamic_cast<ITransformStage*>(stage)) {
        kind = StageKind::kTransform;
        FP_LOG_DEBUG_FMT("stage '{}' detected as TRANSFORM", stage_name);

        if (!has_input || !has_output) {
          FP_LOG_ERROR_FMT("invalid transform stage wiring for '{}'", stage_name);
          registry_.destroy_stage(stage);
          throw std::runtime_error("invalid transform stage wiring: " + stage_name);
        }
      } else if (dynamic_cast<ISinkStage*>(stage)) {
        kind = StageKind::kSink;
        FP_LOG_DEBUG_FMT("stage '{}' detected as SINK", stage_name);

        if (!has_input || has_output) {
          FP_LOG_ERROR_FMT("invalid sink stage wiring for '{}'", stage_name);
          registry_.destroy_stage(stage);
          throw std::runtime_error("invalid sink stage wiring: " + stage_name);
        }
      } else {
        FP_LOG_ERROR_FMT("stage '{}' does not implement a valid interface", stage_name);
        registry_.destroy_stage(stage);
        throw std::runtime_error("stage does not implement a valid interface: " + stage_name);
      }

      std::vector<IStage*> worker_stages;
      worker_stages.reserve(s.threads());
      worker_stages.push_back(stage);

      try {
        for (uint32_t i = 1; i < s.threads(); ++i) {
          worker_stages.push_back(registry_.create_stage(plugin_name, &s.config()));
        }
      } catch (...) {
        for (auto* worker_stage : worker_stages) {
          registry_.destroy_stage(worker_stage);
        }
        throw;
      }

      if (kind == StageKind::kSource) {
        const auto& out = queues.at(s.output_queue());
        const auto& queue_remaining_producers = queue_producer_workers.at(s.output_queue());
        for (uint32_t i = 0; i < worker_stages.size(); ++i) {
          auto* worker_stage = worker_stages[i];
          auto* src = dynamic_cast<ISourceStage*>(worker_stage);
          if (!src) {
            FP_LOG_ERROR_FMT("source worker stage '{}' does not implement source interface",
                             stage_name);
            throw std::runtime_error("worker stage is not a source: " + stage_name);
          }

          threads.emplace_back([&run_worker, &source_ctx, &metrics, src, worker_stage, out, i,
                                stage_name, placement, queue_remaining_producers]() {
            run_worker("source", stage_name, i, worker_stage, placement, out,
                       queue_remaining_producers,
                       [&] { return RunSourceStage(src, source_ctx, *out, &metrics); });
          });
        }
      } else if (kind == StageKind::kTransform) {
        const auto& in = queues.at(s.input_queue());
        const auto& out = queues.at(s.output_queue());
        const auto& queue_remaining_producers = queue_producer_workers.at(s.output_queue());
        for (uint32_t i = 0; i < worker_stages.size(); ++i) {
          auto* worker_stage = worker_stages[i];
          auto* xf = dynamic_cast<ITransformStage*>(worker_stage);
          if (!xf) {
            FP_LOG_ERROR_FMT("transform worker stage '{}' does not implement transform interface",
                             stage_name);
            throw std::runtime_error("worker stage is not a transform: " + stage_name);
          }

          threads.emplace_back([&run_worker, &ctx, &metrics, xf, worker_stage, in, out, i,
                                stage_name, placement, queue_remaining_producers]() {
            run_worker("transform", stage_name, i, worker_stage, placement, out,
                       queue_remaining_producers,
                       [&] { return RunTransformStage(xf, ctx, *in, *out, &metrics); });
          });
        }
      } else if (kind == StageKind::kSink) {
        const auto& in = queues.at(s.input_queue());
        for (uint32_t i = 0; i < worker_stages.size(); ++i) {
          auto* worker_stage = worker_stages[i];
          auto* sink = dynamic_cast<ISinkStage*>(worker_stage);
          if (!sink) {
            FP_LOG_ERROR_FMT("sink worker stage '{}' does not implement sink interface",
                             stage_name);
            throw std::runtime_error("worker stage is not a sink: " + stage_name);
          }

          threads.emplace_back(
              [&run_worker, &ctx, &metrics, sink, worker_stage, in, i, stage_name, placement]() {
                run_worker("sink", stage_name, i, worker_stage, placement, nullptr, nullptr,
                           [&] { return RunSinkStage(sink, ctx, *in, &metrics); });
              });
        }
      }
    }

    FP_LOG_INFO_FMT("runtime started {} worker threads", threads.size());

    if (auto_shutdown && active_workers.load() == 0) {
      stop.request_stop();
    }

    // ------------------------------------------------------------
    // Supervise until done
    // ------------------------------------------------------------
    // Shutdown on SIGINT/SIGTERM is a graceful drain:
    //  1. The first signal stops the sources (source_stop): they finish the
    //     produce() call in progress and exit; the last producer of each
    //     queue closes it, so downstream stages see end-of-stream once they
    //     have processed everything already queued, and exit in turn.
    //  2. When every worker has exited the run ends. A worker still running
    //     after FLOWPIPE_DRAIN_TIMEOUT_MS triggers a hard stop (all queues
    //     closed, queued records dropped); 0 skips the drain entirely.
    //  3. A second signal kills the process at once (SignalHandler).
    // Delivery is at-most-once: whatever is queued or in flight when the
    // deadline passes (or the pod is killed) is lost.
    std::optional<std::chrono::steady_clock::time_point> drain_deadline;
    uint64_t reported_schema_drops = 0;
    std::optional<std::chrono::steady_clock::time_point> last_schema_warning;
    while (!stop.stop_requested()) {
      const auto now = std::chrono::steady_clock::now();

      // Relay any OS signal (SIGINT/SIGTERM) received since the last
      // iteration to the source stop flag. This is the only place where the
      // sig_atomic_t written by the signal handler is bridged to an atomic,
      // keeping the signal handler itself async-signal-safe.
      if (stop_signal == 0 && SignalHandler::relay()) {
        stop_signal = SignalHandler::received_signal();
        const size_t running = active_workers.load();
        signal_interrupted_work = running > 0;
        if (drain_timeout_ms == 0) {
          FP_LOG_WARN_FMT("received signal {}; stopping immediately ({}=0, no drain)", stop_signal,
                          kDrainTimeoutEnv);
          stop.request_stop();
          break;
        }
        FP_LOG_INFO_FMT(
            "received signal {}; sources stopped, draining queued records ({} worker(s) running, "
            "timeout {} ms)",
            stop_signal, running, drain_timeout_ms);
        drain_deadline = now + std::chrono::milliseconds(drain_timeout_ms);
      }

      if (drain_deadline.has_value() && now >= *drain_deadline) {
        FP_LOG_WARN_FMT(
            "drain timeout ({} ms) expired with {} worker(s) still running; stopping them, records "
            "still queued or in flight are lost",
            drain_timeout_ms, active_workers.load());
        stop.request_stop();
        break;
      }

      // A streaming flow is meant to run until it is signalled. If every
      // worker has exited on its own (sources ran dry, or there are no
      // stages) nothing is left to do: report it as an error rather than
      // idling forever. A worker that failed requests stop before it exits,
      // so re-checking stop_requested() tells the two apart; a drain (or a
      // source asking to stop) ending with every worker gone is a clean
      // shutdown.
      if (!auto_shutdown && active_workers.load() == 0 && !stop.stop_requested()) {
        if (source_stop.stop_requested()) {
          FP_LOG_INFO("streaming flow: all stage workers drained and exited");
          break;
        }
        FP_LOG_ERROR(
            "streaming flow: all stage workers exited without a stop request; shutting down");
        exit_code = 1;
        stop.request_stop();
        break;
      }

      // Records dropped for a schema mismatch: a job reports them when it
      // ends (and fails); a streaming flow never ends, so warn as they
      // happen, at most once per kSchemaDropWarnInterval.
      if (!auto_shutdown) {
        const uint64_t drops = metrics.total_schema_drops();
        if (drops > reported_schema_drops &&
            (!last_schema_warning.has_value() ||
             now - *last_schema_warning >= kSchemaDropWarnInterval)) {
          FP_LOG_WARN_FMT(
              "{} record(s) dropped for schema mismatch since the last report ({} total: {})",
              drops - reported_schema_drops, drops, metrics.SchemaDropSummary());
          reported_schema_drops = drops;
          last_schema_warning = now;
        }
      }

      std::this_thread::sleep_for(std::chrono::milliseconds(50));
    }

    // Hard stop for whatever is still running: sources see their own flag,
    // everything else the global one; closing the queues wakes blocked
    // push()/pop() calls.
    stop.request_stop();
    source_stop.request_stop();
    close_runtime_queues();
    join_workers();
  } catch (...) {
    stop.request_stop();
    source_stop.request_stop();
    close_runtime_queues();
    join_workers();
    release_queues();
    registry_.shutdown();
    throw;
  }

  FP_LOG_INFO("runtime shutting down");

  release_queues();
  registry_.shutdown();

  if (exit_code == 0 && stage_failed.load()) {
    FP_LOG_ERROR("a stage failed with an exception");
    exit_code = 1;
  }

  // A job cut short by a signal did not process all of its input: exit like
  // a process killed by that signal (128 + signo: 143 for SIGTERM, 130 for
  // SIGINT) so it is not mistaken for a completed job. For a streaming flow
  // a signal is the normal way to stop.
  if (exit_code == 0 && auto_shutdown && stop_signal != 0 && signal_interrupted_work) {
    FP_LOG_WARN_FMT(
        "job stopped by signal {} before all stages finished; its output may be incomplete",
        stop_signal);
    exit_code = 128 + stop_signal;
  }

  const uint64_t schema_drops = metrics.total_schema_drops();
  if (schema_drops > 0) {
    FP_LOG_ERROR_FMT("{} record(s) were dropped for schema mismatch ({})", schema_drops,
                     metrics.SchemaDropSummary());
    if (exit_code == 0 && auto_shutdown) {
      exit_code = 1;
    }
  }

  if (exit_code != 0) {
    FP_LOG_ERROR_FMT("runtime exited with code {}", exit_code);
    return exit_code;
  }

  FP_LOG_INFO("runtime exited cleanly");
  return 0;
}

}  // namespace flowpipe
