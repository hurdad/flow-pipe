#include "flowpipe/runtime.h"

#include <atomic>
#include <cerrno>
#include <chrono>
#include <cstdint>
#include <cstdlib>
#include <cstring>
#include <limits>
#include <memory>
#include <optional>
#ifdef __linux__
#include <pthread.h>
#include <sched.h>
#endif
#include <sstream>
#include <stdexcept>
#include <string>
#include <thread>
#include <unordered_map>
#include <unordered_set>
#include <utility>
#include <vector>

#include "flowpipe/bounded_queue.h"
#include "flowpipe/queue_runtime.h"
#include "flowpipe/signal_handler.h"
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
    FP_LOG_WARN_FMT("stage '{}' worker {} failed to set real-time priority {}: {}", stage_name,
                    worker_index, priority, std::strerror(result));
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
// (threads: 100000) from exhausting the node. Both can be raised per process
// with the environment variables below.
constexpr uint64_t kDefaultMaxStageThreads = 1024;
constexpr uint64_t kDefaultMaxQueueCapacity = uint64_t{1} << 24;  // 16M payloads
constexpr const char* kMaxStageThreadsEnv = "FLOWPIPE_MAX_STAGE_THREADS";
constexpr const char* kMaxQueueCapacityEnv = "FLOWPIPE_MAX_QUEUE_CAPACITY";

// Reads a positive integer limit from the environment, falling back to
// `fallback` (with a warning) when the variable is set but not a valid
// positive decimal number. Read on every run() so tests can override it.
uint64_t LimitFromEnv(const char* env_name, uint64_t fallback) {
  const char* raw = std::getenv(env_name);
  if (raw == nullptr || *raw == '\0') {
    return fallback;
  }

  char* end = nullptr;
  errno = 0;
  const unsigned long long value = std::strtoull(raw, &end, 10);
  if (errno != 0 || end == raw || *end != '\0' || raw[0] == '-' || value == 0) {
    FP_LOG_WARN_FMT("ignoring invalid {}='{}' (expected a positive integer); using {}", env_name,
                    raw, fallback);
    return fallback;
  }
  return static_cast<uint64_t>(value);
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
    uint64_t max_stage_threads) {
  std::unordered_set<std::string> stage_names;
  // uint64_t accumulators: the per-queue sum of worker threads is checked
  // against uint32_t below instead of silently wrapping.
  std::unordered_map<std::string, uint64_t> producers;
  std::unordered_map<std::string, uint64_t> consumers;
  // Queue graph: input queue -> output queue for every stage with both.
  std::unordered_map<std::string, std::vector<std::string>> edges;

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

}  // namespace

Runtime::Runtime() = default;

Runtime::Runtime(std::unique_ptr<StageLoader> loader) : registry_(std::move(loader)) {}

int Runtime::run(const flowpipe::v1::FlowSpec& spec) {
  FP_LOG_INFO_FMT("runtime starting: {} stages, {} queues", spec.stages_size(), spec.queues_size());

  // Shared stop flag toggled by the signal handler for coordinated shutdown.
  std::atomic<bool> stop_flag{false};
  StopToken stop{&stop_flag};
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
  const uint64_t max_queue_capacity = LimitFromEnv(kMaxQueueCapacityEnv, kDefaultMaxQueueCapacity);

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
  const auto producer_threads = ValidateStageWiring(spec, queues, max_stage_threads);

  std::vector<std::shared_ptr<IQueue<Payload>>> runtime_queues;
  runtime_queues.reserve(queues.size());
  for (const auto& kv : queues) {
    // Track the concrete queues so we can close them on shutdown.
    runtime_queues.push_back(kv.second->queue);
  }

  ScopedSignalHandler signal_guard(stop_flag);

  // ------------------------------------------------------------
  // Shared context + metrics
  // ------------------------------------------------------------
  // Runtime-owned context and metrics facade shared by all stage workers.
  StageContext ctx{stop};
  StageMetrics metrics;

  std::vector<std::thread> threads;
  std::unordered_map<std::string, std::shared_ptr<std::atomic<uint32_t>>> queue_producer_workers;
  for (const auto& [queue, count] : producer_threads) {
    queue_producer_workers.emplace(queue, std::make_shared<std::atomic<uint32_t>>(count));
  }

  // Called by every worker thread as its last action. In job mode the worker
  // that brings the count to zero ends the run; because the count starts at
  // the total, that is only the case once every worker of every stage has
  // finished (consumers finish only when their input is closed and drained).
  auto on_worker_exit = [&active_workers, &stop, auto_shutdown]() {
    if (active_workers.fetch_sub(1) == 1 && auto_shutdown) {
      stop.request_stop();
    }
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
      const auto stage_pinning = ResolveCpuPinning(spec, stage_name);
      std::vector<uint32_t> pinning_cpus;
      if (stage_pinning.has_value()) {
        pinning_cpus = stage_pinning.value();
        if (pinning_cpus.empty()) {
          FP_LOG_WARN_FMT("cpu pinning configured for stage '{}' but no CPUs specified",
                          stage_name);
        }
        ValidateCpuPinning(stage_name, pinning_cpus);
      }
      const bool should_pin = !pinning_cpus.empty();
      const auto realtime_priority = ResolveRealtimePriority(s);
      if (realtime_priority.has_value()) {
        ValidateRealtimePriority(stage_name, realtime_priority.value());
      }
      const bool should_set_realtime = realtime_priority.has_value();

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

          threads.emplace_back([&, src, worker_stage, out, i, stage_name, should_pin, pinning_cpus,
                                should_set_realtime, realtime_priority,
                                queue_remaining_producers]() {
            if (should_pin) {
              ApplyCpuPinning(stage_name, i, pinning_cpus);
            }
            if (should_set_realtime) {
              ApplyRealtimePriority(stage_name, i, realtime_priority.value());
            }
            FP_LOG_DEBUG_FMT("stage '{}' source worker {} started", stage_name, i);

            if (RunSourceStage(src, ctx, *out, &metrics)) {
              stage_failed.store(true);
            }

            if (queue_remaining_producers->fetch_sub(1) == 1) {
              FP_LOG_DEBUG_FMT("stage '{}' source worker {} closing shared output queue",
                               stage_name, i);
              out->queue->close();
            }

            registry_.destroy_stage(worker_stage);

            FP_LOG_DEBUG_FMT("stage '{}' source worker {} stopped", stage_name, i);
            on_worker_exit();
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

          threads.emplace_back([&, xf, worker_stage, in, out, i, stage_name, should_pin,
                                pinning_cpus, should_set_realtime, realtime_priority,
                                queue_remaining_producers]() {
            if (should_pin) {
              ApplyCpuPinning(stage_name, i, pinning_cpus);
            }
            if (should_set_realtime) {
              ApplyRealtimePriority(stage_name, i, realtime_priority.value());
            }
            FP_LOG_DEBUG_FMT("stage '{}' transform worker {} started", stage_name, i);

            if (RunTransformStage(xf, ctx, *in, *out, &metrics)) {
              stage_failed.store(true);
            }

            if (queue_remaining_producers->fetch_sub(1) == 1) {
              FP_LOG_DEBUG_FMT("stage '{}' transform worker {} closing shared output queue",
                               stage_name, i);
              out->queue->close();
            }

            registry_.destroy_stage(worker_stage);

            FP_LOG_DEBUG_FMT("stage '{}' transform worker {} stopped", stage_name, i);
            on_worker_exit();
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

          threads.emplace_back([&, sink, worker_stage, in, i, stage_name, should_pin, pinning_cpus,
                                should_set_realtime, realtime_priority]() {
            if (should_pin) {
              ApplyCpuPinning(stage_name, i, pinning_cpus);
            }
            if (should_set_realtime) {
              ApplyRealtimePriority(stage_name, i, realtime_priority.value());
            }
            FP_LOG_DEBUG_FMT("stage '{}' sink worker {} started", stage_name, i);

            if (RunSinkStage(sink, ctx, *in, &metrics)) {
              stage_failed.store(true);
            }

            registry_.destroy_stage(worker_stage);

            FP_LOG_DEBUG_FMT("stage '{}' sink worker {} stopped", stage_name, i);
            on_worker_exit();
          });
        }
      }
    }

    FP_LOG_INFO_FMT("runtime started {} worker threads", threads.size());

    if (auto_shutdown && active_workers.load() == 0) {
      stop.request_stop();
    }

    // ------------------------------------------------------------
    // Join
    // ------------------------------------------------------------
    while (!stop.stop_requested()) {
      // Relay any OS signal (SIGINT/SIGTERM) received since the last iteration
      // to the stop flag. This is the only place where the sig_atomic_t flag
      // written by the signal handler is bridged to the atomic<bool> stop flag,
      // keeping the signal handler itself async-signal-safe.
      SignalHandler::relay();

      // A streaming flow is meant to run until it is signalled. If every
      // worker has exited on its own (sources ran dry, or there are no
      // stages) nothing is left to do: report it as an error rather than
      // idling forever. A worker that failed requests stop before it exits,
      // so re-checking stop_requested() tells the two apart.
      if (!auto_shutdown && active_workers.load() == 0 && !stop.stop_requested()) {
        FP_LOG_ERROR(
            "streaming flow: all stage workers exited without a stop request; shutting down");
        exit_code = 1;
        stop.request_stop();
        break;
      }

      std::this_thread::sleep_for(std::chrono::milliseconds(50));
    }

    close_runtime_queues();
    join_workers();
  } catch (...) {
    stop.request_stop();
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

  if (exit_code != 0) {
    FP_LOG_ERROR_FMT("runtime exited with code {}", exit_code);
    return exit_code;
  }

  FP_LOG_INFO("runtime exited cleanly");
  return 0;
}

}  // namespace flowpipe
