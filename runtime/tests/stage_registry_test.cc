#include "flowpipe/stage_registry.h"

#include <google/protobuf/struct.pb.h>
#include <gtest/gtest.h>

#include <atomic>
#include <memory>
#include <stdexcept>
#include <string>
#include <thread>
#include <utility>
#include <vector>

#include "flowpipe/configurable_stage.h"
#include "flowpipe/stage.h"
#include "flowpipe/stage_factory.h"

namespace flowpipe {
namespace {

// The registry owns its loader and deletes it on destruction, so the call
// counters live in a separately owned struct the test can read afterwards.
struct RecordingStats {
  int unload_calls = 0;
  std::string last_unloaded_path;
  std::vector<std::string> load_calls;
};

class RecordingLoader : public StageLoader {
 public:
  LoadedPlugin load(const std::string& plugin_name) override {
    stats->load_calls.push_back(plugin_name);
    if (throw_on_load) {
      throw std::runtime_error("load failure");
    }
    return loaded_plugin;
  }

  void unload(LoadedPlugin& plugin) override {
    ++stats->unload_calls;
    stats->last_unloaded_path = plugin.path;
  }

  LoadedPlugin loaded_plugin{
      .handle = reinterpret_cast<void*>(0x1),
      .create = nullptr,
      .destroy = nullptr,
      .path = "fake.so",
  };

  bool throw_on_load = false;
  std::shared_ptr<RecordingStats> stats = std::make_shared<RecordingStats>();
};

struct ThreadSafeRecordingStats {
  std::atomic<int> load_calls{0};
  std::atomic<int> unload_calls{0};
};

class ThreadSafeRecordingLoader : public StageLoader {
 public:
  LoadedPlugin load(const std::string& plugin_name) override {
    stats->load_calls.fetch_add(1, std::memory_order_relaxed);
    LoadedPlugin plugin = loaded_plugin;
    plugin.path = plugin_name + ".so";
    return plugin;
  }

  void unload(LoadedPlugin&) override {
    stats->unload_calls.fetch_add(1, std::memory_order_relaxed);
  }

  LoadedPlugin loaded_plugin{
      .handle = reinterpret_cast<void*>(0x1),
      .create = nullptr,
      .destroy = nullptr,
      .path = "fake.so",
  };

  std::shared_ptr<ThreadSafeRecordingStats> stats = std::make_shared<ThreadSafeRecordingStats>();
};

class DummyStage : public IStage {
 public:
  explicit DummyStage(std::string name = "dummy") : name_(std::move(name)) {}
  std::string name() const override {
    return name_;
  }

 private:
  std::string name_;
};

class RejectingConfigStage : public ConfigurableStage, public IStage {
 public:
  explicit RejectingConfigStage(bool accept) : accept_(accept) {}

  bool configure(const google::protobuf::Struct&) override {
    ++configure_calls;
    return accept_;
  }

  std::string name() const override {
    return "rejecting";
  }

  int configure_calls = 0;

 private:
  bool accept_;
};

IStage* CreateNullStage() {
  return nullptr;
}
IStage* CreateDummyStage() {
  return new DummyStage();
}
IStage* CreateRejectingStage() {
  return new RejectingConfigStage(false);
}

// configure() that throws, as a buggy plugin might.
class ThrowingConfigStage : public ConfigurableStage, public IStage {
 public:
  explicit ThrowingConfigStage(bool std_exception) : std_exception_(std_exception) {}

  bool configure(const google::protobuf::Struct&) override {
    if (std_exception_) {
      throw std::invalid_argument("bad config value");
    }
    throw 42;  // NOLINT: deliberately not a std::exception
  }

  std::string name() const override {
    return "throwing";
  }

 private:
  bool std_exception_;
};

IStage* CreateThrowingStdStage() {
  return new ThrowingConfigStage(true);
}
IStage* CreateThrowingUnknownStage() {
  return new ThrowingConfigStage(false);
}

struct DestroyCounter {
  void operator()(IStage* stage) {
    ++count;
    delete stage;
  }
  int count = 0;
};

// ------------------------------------------------------------------
// Function-pointer-friendly destroy thunk (no captures).
// ------------------------------------------------------------------
static DestroyCounter* g_destroy_counter = nullptr;

static void DestroyStageThunk(IStage* stage) {
  // In these tests we always set this before using the plugin.
  EXPECT_NE(g_destroy_counter, nullptr);
  (*g_destroy_counter)(stage);
}

TEST(StageRegistryTest, PropagatesPluginLoadFailures) {
  auto loader = std::make_unique<RecordingLoader>();
  loader->throw_on_load = true;
  auto stats = loader->stats;

  StageRegistry registry(std::move(loader));
  EXPECT_THROW(registry.create_stage("missing", nullptr), std::runtime_error);
  EXPECT_EQ(stats->load_calls.size(), 1u);
  EXPECT_EQ(stats->unload_calls, 0);
}

TEST(StageRegistryTest, ThrowsWhenPluginCreateReturnsNull) {
  DestroyCounter destroy_counter;
  g_destroy_counter = &destroy_counter;

  auto loader = std::make_unique<RecordingLoader>();
  loader->loaded_plugin.create = &CreateNullStage;
  loader->loaded_plugin.destroy = &DestroyStageThunk;
  auto stats = loader->stats;

  {
    StageRegistry registry(std::move(loader));
    EXPECT_THROW(registry.create_stage("bad", nullptr), std::runtime_error);
  }

  EXPECT_EQ(stats->unload_calls, 1);
  EXPECT_EQ(stats->last_unloaded_path, "fake.so");
  EXPECT_EQ(destroy_counter.count, 0);

  g_destroy_counter = nullptr;
}

TEST(StageRegistryTest, RejectsConfigurationAndDestroysInstance) {
  DestroyCounter destroy_counter;
  g_destroy_counter = &destroy_counter;

  auto loader = std::make_unique<RecordingLoader>();
  loader->loaded_plugin.create = &CreateRejectingStage;
  loader->loaded_plugin.destroy = &DestroyStageThunk;
  auto stats = loader->stats;

  {
    StageRegistry registry(std::move(loader));
    google::protobuf::Struct cfg;
    (*cfg.mutable_fields())["value"].set_number_value(7.0);
    EXPECT_THROW(registry.create_stage("reject", &cfg), std::runtime_error);
  }

  EXPECT_EQ(destroy_counter.count, 1);
  EXPECT_EQ(stats->unload_calls, 1);

  g_destroy_counter = nullptr;
}

// No Struct is built here (nullptr config): this test must also run under
// TSan, where the system protobuf's Map code is not instrumented.
TEST(StageRegistryTest, ThrowingConfigureDestroysInstanceAndAddsContext) {
  DestroyCounter destroy_counter;
  g_destroy_counter = &destroy_counter;

  for (const auto create : {&CreateThrowingStdStage, &CreateThrowingUnknownStage}) {
    auto loader = std::make_unique<RecordingLoader>();
    loader->loaded_plugin.create = create;
    loader->loaded_plugin.destroy = &DestroyStageThunk;

    StageRegistry registry(std::move(loader));
    try {
      registry.create_stage("libstage_throwing.so", nullptr);
      ADD_FAILURE() << "expected create_stage to throw";
    } catch (const std::runtime_error& ex) {
      const std::string what = ex.what();
      EXPECT_NE(what.find("configure() threw"), std::string::npos) << what;
      EXPECT_NE(what.find("libstage_throwing.so"), std::string::npos) << what;
      if (create == &CreateThrowingStdStage) {
        EXPECT_NE(what.find("bad config value"), std::string::npos) << what;
      }
    }
  }

  // Each half-built stage was destroyed exactly once, before shutdown.
  EXPECT_EQ(destroy_counter.count, 2);
  g_destroy_counter = nullptr;
}

TEST(StageRegistryTest, DestroyAndShutdownReleaseInstances) {
  DestroyCounter destroy_counter;
  g_destroy_counter = &destroy_counter;

  auto loader = std::make_unique<RecordingLoader>();
  loader->loaded_plugin.create = &CreateDummyStage;
  loader->loaded_plugin.destroy = &DestroyStageThunk;
  auto stats = loader->stats;

  {
    StageRegistry registry(std::move(loader));
    IStage* first = registry.create_stage("dummy", nullptr);
    [[maybe_unused]] IStage* second = registry.create_stage("dummy", nullptr);

    registry.destroy_stage(first);
    EXPECT_EQ(destroy_counter.count, 1);

    // Remaining instance should be cleaned up on shutdown
  }

  EXPECT_EQ(destroy_counter.count, 2);
  EXPECT_EQ(stats->unload_calls, 1);

  g_destroy_counter = nullptr;
}

static std::atomic<int>* g_atomic_destroy_counter = nullptr;

static void AtomicDestroyStageThunk(IStage* stage) {
  EXPECT_NE(g_atomic_destroy_counter, nullptr);
  g_atomic_destroy_counter->fetch_add(1, std::memory_order_relaxed);
  delete stage;
}

TEST(StageRegistryTest, ConcurrentCreateDestroyAndShutdownAreSynchronized) {
  std::atomic<int> destroy_count{0};
  g_atomic_destroy_counter = &destroy_count;

  auto loader = std::make_unique<ThreadSafeRecordingLoader>();
  loader->loaded_plugin.create = &CreateDummyStage;
  loader->loaded_plugin.destroy = &AtomicDestroyStageThunk;
  auto stats = loader->stats;

  constexpr int kThreads = 8;
  constexpr int kIterationsPerThread = 200;

  {
    StageRegistry registry(std::move(loader));

    std::vector<std::thread> workers;
    workers.reserve(kThreads);
    for (int i = 0; i < kThreads; ++i) {
      workers.emplace_back([&registry]() {
        for (int j = 0; j < kIterationsPerThread; ++j) {
          IStage* stage = registry.create_stage("dummy", nullptr);
          registry.destroy_stage(stage);
        }
      });
    }

    for (auto& worker : workers) {
      worker.join();
    }

    registry.shutdown();
    registry.shutdown();
  }

  EXPECT_EQ(destroy_count.load(std::memory_order_relaxed), kThreads * kIterationsPerThread);
  EXPECT_EQ(stats->load_calls.load(std::memory_order_relaxed), 1);
  EXPECT_EQ(stats->unload_calls.load(std::memory_order_relaxed), 1);

  g_atomic_destroy_counter = nullptr;
}

}  // namespace
}  // namespace flowpipe
