#include "flowpipe/runtime.h"

#include <google/protobuf/struct.pb.h>
#include <gtest/gtest.h>

#include <chrono>
#include <csignal>
#include <future>
#include <stdexcept>
#include <string>
#include <thread>

#include "flowpipe/observability/local_logging.h"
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
};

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
  spec.mutable_stages(2)->set_threads(2);
  testing::internal::CaptureStdout();
  EXPECT_EQ(Run(spec), 0);
  testing::internal::GetCapturedStdout();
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
  EXPECT_ANY_THROW(Run(spec));
}

TEST_F(RuntimeTest, RejectsSourceWithInput) {
  FlowSpec spec = PipelineSpec(1);
  spec.mutable_stages(0)->set_input_queue("q2");
  EXPECT_THROW(Run(spec), std::runtime_error);
}

TEST_F(RuntimeTest, RejectsTransformWithoutOutput) {
  FlowSpec spec = PipelineSpec(1);
  spec.mutable_stages(1)->clear_output_queue();
  EXPECT_THROW(Run(spec), std::runtime_error);
}

TEST_F(RuntimeTest, RejectsSinkWithOutput) {
  FlowSpec spec = PipelineSpec(1);
  spec.mutable_stages(2)->set_output_queue("q1");
  EXPECT_THROW(Run(spec), std::runtime_error);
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

}  // namespace
}  // namespace flowpipe
