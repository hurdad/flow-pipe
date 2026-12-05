#include "flowpipe/runtime.h"

#include <google/protobuf/struct.pb.h>
#include <gtest/gtest.h>
#include <spdlog/sinks/base_sink.h>
#include <spdlog/spdlog.h>

#include <atomic>
#include <chrono>
#include <csignal>
#include <cstdlib>
#include <future>
#include <memory>
#include <mutex>
#include <stdexcept>
#include <string>
#include <string_view>
#include <thread>
#include <utility>

#include "flowpipe/observability/local_logging.h"
#include "flowpipe/stage.h"
#include "flowpipe/stage_factory.h"
#include "flowpipe/v1/flow.pb.h"

// Absolute paths to the built stage plugins, injected by CMake.
#ifndef FP_NOOP_SOURCE_PLUGIN
#error "FP_NOOP_SOURCE_PLUGIN must be defined"
#endif

namespace flowpipe {
namespace {

using flowpipe::v1::FlowSpec;
using flowpipe::v1::StageSpec;

class RuntimeTest : public ::testing::Test {
 protected:
  static void SetUpTestSuite() {
    observability::InitLocalLogging(/*debug=*/true);
  }

  static FlowSpec JobSpec() {
    FlowSpec spec;
    spec.set_name("test");
    spec.mutable_execution()->set_mode(flowpipe::v1::EXECUTION_MODE_JOB);
    return spec;
  }

  static void AddQueue(FlowSpec& spec, const std::string& name, uint32_t capacity = 16) {
    auto* q = spec.add_queues();
    q->set_name(name);
    q->set_capacity(capacity);
  }

  static StageSpec* AddStage(FlowSpec& spec, const std::string& name, const std::string& plugin,
                             const std::string& in, const std::string& out, uint32_t threads = 1) {
    auto* s = spec.add_stages();
    s->set_name(name);
    s->set_type(name);
    s->set_plugin(plugin);
    s->set_threads(threads);
    if (!in.empty()) {
      s->set_input_queue(in);
    }
    if (!out.empty()) {
      s->set_output_queue(out);
    }
    return s;
  }

  static void SetNumber(StageSpec* s, const std::string& key, double v) {
    (*s->mutable_config()->mutable_fields())[key].set_number_value(v);
  }
  static void SetString(StageSpec* s, const std::string& key, const std::string& v) {
    (*s->mutable_config()->mutable_fields())[key].set_string_value(v);
  }
  static void SetBool(StageSpec* s, const std::string& key, bool v) {
    (*s->mutable_config()->mutable_fields())[key].set_bool_value(v);
  }

  // source -> q1 -> transform -> q2 -> sink
  static FlowSpec PipelineSpec(uint64_t messages, uint32_t transform_threads = 1) {
    FlowSpec spec = JobSpec();
    AddQueue(spec, "q1");
    AddQueue(spec, "q2");
    auto* src = AddStage(spec, "src", FP_NOOP_SOURCE_PLUGIN, "", "q1");
    SetNumber(src, "max_messages", static_cast<double>(messages));
    SetString(src, "message", "hello");
    auto* xf = AddStage(spec, "xf", FP_NOOP_TRANSFORM_PLUGIN, "q1", "q2", transform_threads);
    SetBool(xf, "verbose", true);
    SetNumber(xf, "delay_ms", 1);
    AddStage(spec, "sink", FP_STDOUT_SINK_PLUGIN, "q2", "");
    return spec;
  }

  static int Run(const FlowSpec& spec) {
    Runtime runtime;
    return runtime.run(spec);
  }

  // Runs the flow expecting std::runtime_error; returns its message.
  static std::string RunError(const FlowSpec& spec) {
    try {
      Run(spec);
    } catch (const std::runtime_error& ex) {
      return ex.what();
    }
    ADD_FAILURE() << "expected std::runtime_error";
    return {};
  }
};

// Sets an environment variable for the lifetime of the object.
class ScopedEnv {
 public:
  ScopedEnv(const char* name, const char* value) : name_(name) {
    setenv(name, value, /*overwrite=*/1);
  }
  ~ScopedEnv() {
    unsetenv(name_);
  }
  ScopedEnv(const ScopedEnv&) = delete;
  ScopedEnv& operator=(const ScopedEnv&) = delete;

 private:
  const char* name_;
};

#define EXPECT_CONTAINS(haystack, needle)                          \
  EXPECT_NE(std::string(haystack).find(needle), std::string::npos) \
      << "\"" << (haystack) << "\" does not contain \"" << (needle) << "\""

// ------------------------------------------------------------------
// Successful runs
// ------------------------------------------------------------------

TEST_F(RuntimeTest, JobPipelineRunsToCompletion) {
  testing::internal::CaptureStdout();
  EXPECT_EQ(Run(PipelineSpec(5)), 0);
  const std::string out = testing::internal::GetCapturedStdout();
  EXPECT_NE(out.find("hello #0"), std::string::npos);
  EXPECT_NE(out.find("hello #4"), std::string::npos);
}

TEST_F(RuntimeTest, MultiThreadedTransformAndSink) {
  FlowSpec spec = PipelineSpec(20, /*transform_threads=*/3);
  spec.mutable_stages(2)->set_threads(4);
  testing::internal::CaptureStdout();
  EXPECT_EQ(Run(spec), 0);
  const std::string out = testing::internal::GetCapturedStdout();
  // Every payload arrives once, whole, on its own line, even with four sink
  // workers and the runtime's logger all writing to stdout concurrently.
  for (int i = 0; i < 20; ++i) {
    EXPECT_CONTAINS(out, "\nhello #" + std::to_string(i) + "\n");
  }
}

TEST_F(RuntimeTest, DefaultSourceMessageAndSchemaQueues) {
  FlowSpec spec = JobSpec();
  AddQueue(spec, "q1");
  spec.mutable_queues(0)->mutable_schema()->set_schema_id("schema-1");
  auto* src = AddStage(spec, "src", FP_NOOP_SOURCE_PLUGIN, "", "q1");
  SetNumber(src, "max_messages", 2);
  AddStage(spec, "sink", FP_STDOUT_SINK_PLUGIN, "q1", "");
  testing::internal::CaptureStdout();
  EXPECT_EQ(Run(spec), 0);
  EXPECT_NE(testing::internal::GetCapturedStdout().find("noop_source #1"), std::string::npos);
}

TEST_F(RuntimeTest, JobWithNoStagesStopsImmediately) {
  FlowSpec spec = JobSpec();
  AddQueue(spec, "q1");
  EXPECT_EQ(Run(spec), 0);
}

TEST_F(RuntimeTest, CpuPinningAndRealtimePriorityAreApplied) {
  FlowSpec spec = PipelineSpec(3);
  (*spec.mutable_kubernetes()->mutable_cpu_pinning())["src"].add_cpu(0);
  // An empty pinning list is a configuration warning, not an error.
  (*spec.mutable_kubernetes()->mutable_cpu_pinning())["xf"];
  (*spec.mutable_kubernetes()->mutable_cpu_pinning())["sink"].add_cpu(0);
  // Setting SCHED_FIFO usually fails without CAP_SYS_NICE; the runtime warns
  // and keeps going either way.
  spec.mutable_stages(0)->set_realtime_priority(1);
  spec.mutable_stages(1)->set_realtime_priority(1);
  spec.mutable_stages(2)->set_realtime_priority(1);
  testing::internal::CaptureStdout();
  EXPECT_EQ(Run(spec), 0);
  testing::internal::GetCapturedStdout();
}

TEST_F(RuntimeTest, StreamingFlowStopsOnSignal) {
  FlowSpec spec = PipelineSpec(0);  // unlimited messages
  spec.mutable_execution()->set_mode(flowpipe::v1::EXECUTION_MODE_STREAMING);
  SetNumber(spec.mutable_stages(0), "delay_ms", 5);

  testing::internal::CaptureStdout();
  auto result = std::async(std::launch::async, [&spec] { return Run(spec); });
  std::this_thread::sleep_for(std::chrono::milliseconds(300));
  ASSERT_EQ(std::raise(SIGINT), 0);
  ASSERT_EQ(result.wait_for(std::chrono::seconds(10)), std::future_status::ready);
  EXPECT_EQ(result.get(), 0);
  testing::internal::GetCapturedStdout();
}

// ------------------------------------------------------------------
// Queue validation
// ------------------------------------------------------------------

TEST_F(RuntimeTest, RejectsZeroCapacityQueue) {
  FlowSpec spec = JobSpec();
  AddQueue(spec, "q1", 0);
  EXPECT_THROW(Run(spec), std::runtime_error);
}

TEST_F(RuntimeTest, RejectsSchemaWithoutId) {
  FlowSpec spec = JobSpec();
  AddQueue(spec, "q1");
  spec.mutable_queues(0)->mutable_schema();
  EXPECT_THROW(Run(spec), std::runtime_error);
}

TEST_F(RuntimeTest, RejectsDuplicateQueue) {
  FlowSpec spec = JobSpec();
  AddQueue(spec, "q1");
  AddQueue(spec, "q1");
  EXPECT_THROW(Run(spec), std::runtime_error);
}

TEST_F(RuntimeTest, RejectsUnsupportedQueueType) {
  FlowSpec spec = JobSpec();
  AddQueue(spec, "q1");
  // proto3 enums are open: a spec written by a newer (or older) control plane
  // can carry a value this runtime does not know, e.g. the removed durable
  // queue type (2).
  // NOLINTNEXTLINE(clang-analyzer-optin.core.EnumCastOutOfRange)
  spec.mutable_queues(0)->set_type(static_cast<flowpipe::v1::QueueType>(2));
  EXPECT_THROW(Run(spec), std::runtime_error);
}

// ------------------------------------------------------------------
// Stage validation
// ------------------------------------------------------------------

TEST_F(RuntimeTest, RejectsZeroThreads) {
  FlowSpec spec = PipelineSpec(1);
  spec.mutable_stages(1)->set_threads(0);
  EXPECT_THROW(Run(spec), std::runtime_error);
}

TEST_F(RuntimeTest, RejectsMissingPlugin) {
  FlowSpec spec = PipelineSpec(1);
  spec.mutable_stages(0)->set_plugin("/nonexistent/libstage_missing.so");
  EXPECT_THROW(Run(spec), std::runtime_error);
}

TEST_F(RuntimeTest, RejectsLibraryWithoutPluginAbi) {
  FlowSpec spec = PipelineSpec(1);
  spec.mutable_stages(0)->set_plugin(FP_NON_PLUGIN_LIBRARY);
  EXPECT_THROW(Run(spec), std::runtime_error);
}

TEST_F(RuntimeTest, RejectsInvalidStageConfig) {
  FlowSpec spec = PipelineSpec(1);
  SetBool(spec.mutable_stages(0), "no_such_option", true);
  EXPECT_THROW(Run(spec), std::runtime_error);

  FlowSpec spec2 = PipelineSpec(1);
  SetString(spec2.mutable_stages(1), "verbose", "not-a-bool");
  EXPECT_THROW(Run(spec2), std::runtime_error);
}

TEST_F(RuntimeTest, RejectsUnknownQueueReference) {
  FlowSpec spec = PipelineSpec(1);
  spec.mutable_stages(1)->set_input_queue("missing");
  const std::string err = RunError(spec);
  EXPECT_CONTAINS(err, "stage 'xf'");
  EXPECT_CONTAINS(err, "unknown input queue 'missing'");
}

TEST_F(RuntimeTest, RejectsUnknownOutputQueue) {
  FlowSpec spec = PipelineSpec(1);
  spec.mutable_stages(0)->set_output_queue("nope");
  const std::string err = RunError(spec);
  EXPECT_CONTAINS(err, "stage 'src'");
  EXPECT_CONTAINS(err, "unknown output queue 'nope'");
}

TEST_F(RuntimeTest, RejectsDuplicateStageName) {
  FlowSpec spec = PipelineSpec(1);
  spec.mutable_stages(2)->set_name("xf");
  EXPECT_CONTAINS(RunError(spec), "duplicate stage name: xf");
}

TEST_F(RuntimeTest, RejectsStageReadingAndWritingSameQueue) {
  FlowSpec spec = PipelineSpec(1);
  spec.mutable_stages(1)->set_output_queue("q1");
  EXPECT_CONTAINS(RunError(spec), "uses queue 'q1' as both input and output");
}

TEST_F(RuntimeTest, RejectsQueueWithoutConsumer) {
  // In job mode the source would block on a full q1 forever.
  FlowSpec spec = JobSpec();
  AddQueue(spec, "q1");
  AddStage(spec, "src", FP_NOOP_SOURCE_PLUGIN, "", "q1");
  EXPECT_CONTAINS(RunError(spec), "queue has producers but no consumer: q1");
}

TEST_F(RuntimeTest, RejectsQueueWithoutProducer) {
  // Nothing would ever close q1, so the sink would wait forever.
  FlowSpec spec = JobSpec();
  AddQueue(spec, "q1");
  AddStage(spec, "sink", FP_STDOUT_SINK_PLUGIN, "q1", "");
  EXPECT_CONTAINS(RunError(spec), "queue has consumers but no producer: q1");
}

TEST_F(RuntimeTest, RejectsCyclicFlow) {
  // src -> q1 -> a -> q2 -> b -> q1: q1 can only close once b exits, which
  // needs q2 closed, which needs a to exit, which needs q1 closed.
  FlowSpec spec = JobSpec();
  AddQueue(spec, "q1");
  AddQueue(spec, "q2");
  AddStage(spec, "src", FP_NOOP_SOURCE_PLUGIN, "", "q1");
  AddStage(spec, "a", FP_NOOP_TRANSFORM_PLUGIN, "q1", "q2");
  AddStage(spec, "b", FP_NOOP_TRANSFORM_PLUGIN, "q2", "q1");
  EXPECT_CONTAINS(RunError(spec), "flow contains a cycle through queue");
}

TEST_F(RuntimeTest, AcceptsDiamondShapedFlow) {
  // Two transforms read q1 and both write q2: shared queues, no cycle.
  FlowSpec spec = JobSpec();
  AddQueue(spec, "q1");
  AddQueue(spec, "q2");
  auto* src = AddStage(spec, "src", FP_NOOP_SOURCE_PLUGIN, "", "q1");
  SetNumber(src, "max_messages", 4);
  AddStage(spec, "a", FP_NOOP_TRANSFORM_PLUGIN, "q1", "q2");
  AddStage(spec, "b", FP_NOOP_TRANSFORM_PLUGIN, "q1", "q2");
  AddStage(spec, "sink", FP_STDOUT_SINK_PLUGIN, "q2", "");
  testing::internal::CaptureStdout();
  EXPECT_EQ(Run(spec), 0);
  testing::internal::GetCapturedStdout();
}

TEST_F(RuntimeTest, RejectsSourceWithInput) {
  // src2 -> q3 -> src: valid wiring, but src is a source and may not read.
  FlowSpec spec = PipelineSpec(1);
  AddQueue(spec, "q3");
  AddStage(spec, "src2", FP_NOOP_SOURCE_PLUGIN, "", "q3");
  spec.mutable_stages(0)->set_input_queue("q3");
  EXPECT_CONTAINS(RunError(spec), "invalid source stage wiring: src");
}

TEST_F(RuntimeTest, RejectsTransformWithoutOutput) {
  // src -> q1 -> xf (no output)
  FlowSpec spec = JobSpec();
  AddQueue(spec, "q1");
  AddStage(spec, "src", FP_NOOP_SOURCE_PLUGIN, "", "q1");
  AddStage(spec, "xf", FP_NOOP_TRANSFORM_PLUGIN, "q1", "");
  EXPECT_CONTAINS(RunError(spec), "invalid transform stage wiring: xf");
}

TEST_F(RuntimeTest, RejectsSinkWithOutput) {
  // ... -> q2 -> sink -> q3 -> sink2: valid wiring, but sink may not write.
  FlowSpec spec = PipelineSpec(1);
  AddQueue(spec, "q3");
  spec.mutable_stages(2)->set_output_queue("q3");
  AddStage(spec, "sink2", FP_STDOUT_SINK_PLUGIN, "q3", "");
  EXPECT_CONTAINS(RunError(spec), "invalid sink stage wiring: sink");
}

// ------------------------------------------------------------------
// Resource limits
// ------------------------------------------------------------------

TEST_F(RuntimeTest, RejectsTooManyThreads) {
  FlowSpec spec = PipelineSpec(1);
  spec.mutable_stages(1)->set_threads(1025);
  EXPECT_CONTAINS(RunError(spec), "stage threads exceed maximum (1024): xf");
}

TEST_F(RuntimeTest, RejectsTooLargeQueueCapacity) {
  FlowSpec spec = JobSpec();
  AddQueue(spec, "q1", (1u << 24) + 1);
  EXPECT_CONTAINS(RunError(spec), "queue capacity exceeds maximum (16777216): q1");
}

TEST_F(RuntimeTest, LimitsCanBeLoweredFromEnvironment) {
  {
    ScopedEnv env("FLOWPIPE_MAX_STAGE_THREADS", "2");
    FlowSpec spec = PipelineSpec(1, /*transform_threads=*/3);
    EXPECT_CONTAINS(RunError(spec), "stage threads exceed maximum (2): xf");
  }
  {
    ScopedEnv env("FLOWPIPE_MAX_QUEUE_CAPACITY", "8");
    FlowSpec spec = PipelineSpec(1);  // queues have capacity 16
    EXPECT_CONTAINS(RunError(spec), "queue capacity exceeds maximum (8): q1");
  }
}

TEST_F(RuntimeTest, InvalidLimitEnvironmentFallsBackToDefaults) {
  for (const char* bad : {"", "abc", "0", "-5", "12x", "99999999999999999999999"}) {
    ScopedEnv threads("FLOWPIPE_MAX_STAGE_THREADS", bad);
    ScopedEnv capacity("FLOWPIPE_MAX_QUEUE_CAPACITY", bad);
    testing::internal::CaptureStdout();
    EXPECT_EQ(Run(PipelineSpec(1, /*transform_threads=*/2)), 0) << bad;
    testing::internal::GetCapturedStdout();
  }
}

// ------------------------------------------------------------------
// Streaming mode / signal handling
// ------------------------------------------------------------------

TEST_F(RuntimeTest, StreamingFlowFailsWhenAllWorkersExit) {
  // A streaming flow whose source runs dry used to wait for a signal forever.
  FlowSpec spec = PipelineSpec(3);
  spec.mutable_execution()->set_mode(flowpipe::v1::EXECUTION_MODE_STREAMING);
  testing::internal::CaptureStdout();
  auto result = std::async(std::launch::async, [&spec] { return Run(spec); });
  ASSERT_EQ(result.wait_for(std::chrono::seconds(10)), std::future_status::ready);
  EXPECT_NE(result.get(), 0);
  const std::string out = testing::internal::GetCapturedStdout();
  // The data still made it through before the runtime gave up.
  EXPECT_CONTAINS(out, "hello #2");
}

TEST_F(RuntimeTest, RunRestoresSignalDisposition) {
  struct sigaction before{};
  ASSERT_EQ(sigaction(SIGTERM, nullptr, &before), 0);
  testing::internal::CaptureStdout();
  EXPECT_EQ(Run(PipelineSpec(1)), 0);
  testing::internal::GetCapturedStdout();
  struct sigaction after{};
  ASSERT_EQ(sigaction(SIGTERM, nullptr, &after), 0);
  EXPECT_EQ(after.sa_handler, before.sa_handler);

  // Also on the error path.
  FlowSpec bad = PipelineSpec(1);
  bad.mutable_stages(0)->set_plugin("/nonexistent/libstage_missing.so");
  EXPECT_THROW(Run(bad), std::runtime_error);
  ASSERT_EQ(sigaction(SIGTERM, nullptr, &after), 0);
  EXPECT_EQ(after.sa_handler, before.sa_handler);
}

TEST_F(RuntimeTest, RejectsInvalidCpuPinning) {
  FlowSpec spec = PipelineSpec(1);
  (*spec.mutable_kubernetes()->mutable_cpu_pinning())["src"].add_cpu(1u << 20);
  EXPECT_THROW(Run(spec), std::runtime_error);
}

TEST_F(RuntimeTest, RejectsDuplicateCpuPinning) {
  FlowSpec spec = PipelineSpec(1);
  auto& cpus = (*spec.mutable_kubernetes()->mutable_cpu_pinning())["src"];
  cpus.add_cpu(0);
  cpus.add_cpu(0);
  EXPECT_THROW(Run(spec), std::runtime_error);
}

TEST_F(RuntimeTest, RejectsOutOfRangeRealtimePriority) {
  FlowSpec spec = PipelineSpec(1);
  spec.mutable_stages(0)->set_realtime_priority(1000);
  EXPECT_THROW(Run(spec), std::runtime_error);
}

TEST_F(RuntimeTest, DefaultPluginNameUsesStageType) {
  // Without an explicit plugin the runtime looks for libstage_<type>.so in the
  // default plugin directory, which does not exist in the test environment.
  FlowSpec spec = PipelineSpec(1);
  spec.mutable_stages(0)->clear_plugin();
  spec.mutable_stages(0)->set_type("does_not_exist");
  EXPECT_THROW(Run(spec), std::runtime_error);
}

// ------------------------------------------------------------------
// Job completion race (regression)
// ------------------------------------------------------------------
//
// The runtime used to count a worker as active only when its thread was
// spawned, and the worker that brought the count to zero requested stop. A
// source that finished before the next stage's threads were spawned did
// exactly that, and the late transform/sink threads then saw stop already
// requested, exited without reading their input queue, and run() still
// returned 0: every message was silently dropped.
//
// These tests use in-process fake stages (no protobuf Struct config, so they
// can also run under TSan) and slow the main thread down right before each
// late stage is wired, via a log sink that sleeps on the runtime's
// "initializing stage" message. That point is outside the registry lock the
// source worker needs to finish, so with the old counting the source always
// drained, exited and requested stop first.

constexpr int kBurstMessages = 2000;

class BurstSource : public ISourceStage {
 public:
  std::string name() const override {
    return "burst_source";
  }
  bool produce(StageContext&, Payload& out) override {
    if (produced_ >= kBurstMessages) {
      return false;
    }
    ++produced_;
    out = Payload{};
    return true;
  }

 private:
  int produced_ = 0;
};

class PassThroughTransform : public ITransformStage {
 public:
  std::string name() const override {
    return "pass_through";
  }
  void process(StageContext&, const Payload& input, Payload& output) override {
    output = input;
  }
};

std::atomic<int> g_sink_consumed{0};

class CountingSink : public ISinkStage {
 public:
  std::string name() const override {
    return "counting_sink";
  }
  void consume(StageContext&, const Payload&) override {
    g_sink_consumed.fetch_add(1, std::memory_order_relaxed);
  }
};

class ThrowingSink : public ISinkStage {
 public:
  std::string name() const override {
    return "throwing_sink";
  }
  void consume(StageContext&, const Payload&) override {
    throw std::runtime_error("sink failure");
  }
};

template <typename T>
IStage* CreateFake() {
  return new T();
}
void DestroyFake(IStage* stage) {
  delete stage;
}

// Resolves "source", "transform" and "sink" to the fake stages above.
class FakeStageLoader : public StageLoader {
 public:
  LoadedPlugin load(const std::string& plugin_name) override {
    LoadedPlugin plugin{
        .handle = reinterpret_cast<void*>(0x1),
        .create = nullptr,
        .destroy = &DestroyFake,
        .path = plugin_name,
    };
    if (plugin_name == "source") {
      plugin.create = &CreateFake<BurstSource>;
    } else if (plugin_name == "transform") {
      plugin.create = &CreateFake<PassThroughTransform>;
    } else if (plugin_name == "sink") {
      plugin.create = &CreateFake<CountingSink>;
    } else if (plugin_name == "throwing_sink") {
      plugin.create = &CreateFake<ThrowingSink>;
    } else {
      throw std::runtime_error("unknown fake plugin: " + plugin_name);
    }
    return plugin;
  }
  void unload(LoadedPlugin& plugin) override {
    plugin.handle = nullptr;
  }
};

// Sleeps whenever the runtime logs that it is about to wire a "late_*" stage.
class DelayingSink : public spdlog::sinks::base_sink<std::mutex> {
 protected:
  void sink_it_(const spdlog::details::log_msg& msg) override {
    const std::string_view text(msg.payload.data(), msg.payload.size());
    if (text.find("initializing stage 'late_") != std::string_view::npos) {
      std::this_thread::sleep_for(std::chrono::milliseconds(100));
    }
  }
  void flush_() override {}
};

class RuntimeJobDrainTest : public ::testing::Test {
 protected:
  void SetUp() override {
    auto logger =
        std::make_shared<spdlog::logger>("flowpipe-delay", std::make_shared<DelayingSink>());
    // Info, not debug: workers only log at debug, so they never contend for
    // the (sleeping) sink.
    logger->set_level(spdlog::level::info);
    spdlog::set_default_logger(logger);
    g_sink_consumed.store(0);
  }
  void TearDown() override {
    observability::InitLocalLogging(/*debug=*/false);
  }

  static FlowSpec Spec(bool with_transform, uint32_t consumer_threads) {
    FlowSpec spec;
    spec.set_name("drain");
    spec.mutable_execution()->set_mode(flowpipe::v1::EXECUTION_MODE_JOB);
    for (const char* name : {"q1", "q2"}) {
      auto* q = spec.add_queues();
      q->set_name(name);
      // Large enough that the source never blocks: it finishes long before
      // the late stages exist.
      q->set_capacity(2 * kBurstMessages);
    }
    auto add = [&spec](const std::string& name, const std::string& plugin, const std::string& in,
                       const std::string& out, uint32_t threads) {
      auto* s = spec.add_stages();
      s->set_name(name);
      s->set_type(plugin);
      s->set_plugin(plugin);
      s->set_threads(threads);
      if (!in.empty()) {
        s->set_input_queue(in);
      }
      if (!out.empty()) {
        s->set_output_queue(out);
      }
    };
    add("src", "source", "", "q1", 1);
    if (with_transform) {
      add("late_transform", "transform", "q1", "q2", consumer_threads);
      add("late_sink", "sink", "q2", "", consumer_threads);
    } else {
      add("late_sink", "sink", "q1", "", consumer_threads);
    }
    return spec;
  }

  static int Run(const FlowSpec& spec) {
    Runtime runtime(std::make_unique<FakeStageLoader>());
    return runtime.run(spec);
  }
};

TEST_F(RuntimeJobDrainTest, LateSinkDrainsQueueBeforeJobCompletes) {
  EXPECT_EQ(Run(Spec(/*with_transform=*/false, /*consumer_threads=*/1)), 0);
  EXPECT_EQ(g_sink_consumed.load(), kBurstMessages);
}

TEST_F(RuntimeJobDrainTest, LateTransformAndSinkDrainBeforeJobCompletes) {
  EXPECT_EQ(Run(Spec(/*with_transform=*/true, /*consumer_threads=*/2)), 0);
  EXPECT_EQ(g_sink_consumed.load(), kBurstMessages);
}

// A stage that throws stops the flow; run() must report that as a failure
// instead of a clean exit, or a broken job looks successful.
TEST_F(RuntimeJobDrainTest, ThrowingStageMakesRunFail) {
  FlowSpec spec = Spec(/*with_transform=*/false, /*consumer_threads=*/1);
  spec.mutable_stages(1)->set_plugin("throwing_sink");
  EXPECT_EQ(Run(spec), 1);
  EXPECT_EQ(g_sink_consumed.load(), 0);
}

}  // namespace
}  // namespace flowpipe
