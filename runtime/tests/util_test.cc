#include <google/protobuf/struct.pb.h>
#include <gtest/gtest.h>
#include <yaml-cpp/yaml.h>

#include <atomic>
#include <csignal>
#include <cstdlib>
#include <filesystem>
#include <limits>
#include <sstream>
#include <stdexcept>
#include <string>
#include <system_error>

#include "flowpipe/payload.h"
#include "flowpipe/plugin.h"
#include "flowpipe/protobuf_config.h"
#include "flowpipe/signal_handler.h"
#include "flowpipe/stage_factory.h"
#include "flowpipe/util/yaml_to_json.h"
#include "flowpipe/v1/flow.pb.h"

namespace flowpipe {
namespace {

std::string ToJson(const std::string& yaml) {
  std::ostringstream out;
  util::yaml_to_json(YAML::Load(yaml), out);
  return out.str();
}

// ------------------------------------------------------------------
// yaml_to_json
// ------------------------------------------------------------------

TEST(YamlToJsonTest, ConvertsMapsSequencesAndScalars) {
  EXPECT_EQ(ToJson("a: 1\nb: [x, y]\nc: {d: e}"), R"({"a":"1","b":["x","y"],"c":{"d":"e"}})");
}

TEST(YamlToJsonTest, EmptyDocumentIsNull) {
  EXPECT_EQ(ToJson(""), "null");
  EXPECT_EQ(ToJson("a: ~"), R"({"a":null})");
}

TEST(YamlToJsonTest, EmptyCollections) {
  EXPECT_EQ(ToJson("{}"), "{}");
  EXPECT_EQ(ToJson("[]"), "[]");
}

TEST(YamlToJsonTest, BooleanWordsBecomeBareBooleans) {
  for (const char* t : {"true", "True", "TRUE", "yes", "Yes", "YES", "on", "On", "ON"}) {
    EXPECT_EQ(ToJson(std::string("v: ") + t), R"({"v":true})") << t;
  }
  for (const char* f : {"false", "False", "FALSE", "no", "No", "NO", "off", "Off", "OFF"}) {
    EXPECT_EQ(ToJson(std::string("v: ") + f), R"({"v":false})") << f;
  }
}

TEST(YamlToJsonTest, QuotedBooleanWordsStayStrings) {
  // Only a plain scalar is a YAML boolean; quoting makes it a string.
  EXPECT_EQ(ToJson("v: \"on\""), R"({"v":"on"})");
  EXPECT_EQ(ToJson("v: 'yes'"), R"({"v":"yes"})");
  EXPECT_EQ(ToJson("v: \"false\""), R"({"v":"false"})");
  EXPECT_EQ(ToJson("[on, \"on\", 'off', off]"), R"([true,"on","off",false])");
  // An explicit !!bool tag still makes a boolean.
  EXPECT_EQ(ToJson("v: !!bool yes"), R"({"v":true})");
  // Other explicit tags keep the value as a string.
  EXPECT_EQ(ToJson("v: !!str on"), R"({"v":"on"})");
}

TEST(YamlToJsonTest, EscapesQuotesBackslashesAndControlCharacters) {
  std::ostringstream out;
  util::json_escape_string(std::string("q\"b\\n\nr\rt\tbs\bff\f") + '\x01', out);
  EXPECT_EQ(out.str(), R"("q\"b\\n\nr\rt\tbs\u0008ff\u000c\u0001")");
}

// Converts with explicit limits; returns the YamlToJsonError message, or ""
// if conversion succeeded.
std::string ConversionError(const std::string& yaml, util::YamlToJsonLimits limits = {}) {
  std::ostringstream out;
  try {
    util::yaml_to_json(YAML::Load(yaml), out, limits);
  } catch (const util::YamlToJsonError& ex) {
    EXPECT_TRUE(out.str().empty()) << "partial output written";
    return ex.what();
  }
  return {};
}

TEST(YamlToJsonTest, NonScalarKeysAreRejected) {
  // yaml-cpp would throw a bare YAML::BadConversion from as<std::string>().
  EXPECT_NE(ConversionError("? [a, b]\n: 1\n").find("line 1 is not a scalar"), std::string::npos);
  EXPECT_NE(ConversionError("x:\n  ? {k: v}\n  : 1\n").find("not a scalar"), std::string::npos);
}

TEST(YamlToJsonTest, DefaultLimits) {
  const util::YamlToJsonLimits limits;
  EXPECT_EQ(limits.max_depth, 256u);
  EXPECT_EQ(limits.max_output_bytes, std::size_t{64} << 20);
}

TEST(YamlToJsonTest, NestingDepthIsLimited) {
  const std::string ok = std::string(256, '[') + std::string(256, ']');
  EXPECT_EQ(ConversionError(ok), "");
  const std::string deep = std::string(257, '[') + std::string(257, ']');
  EXPECT_NE(ConversionError(deep).find("nests deeper than 256 levels"), std::string::npos);
  EXPECT_NE(ConversionError("a: {b: {c: 1}}", {.max_depth = 2}).find("deeper than 2"),
            std::string::npos);
}

TEST(YamlToJsonTest, AliasExpansionIsBounded) {
  // Each level references the previous one 9 times: 9^6 scalars once fully
  // expanded. Conversion must stop at the output limit, not expand it all.
  std::string yaml = "a: &a [x, x, x, x, x, x, x, x, x]\n";
  const char* prev = "a";
  for (const char* level : {"b", "c", "d", "e", "f"}) {
    yaml += std::string(level) + ": &" + level + " [";
    for (int i = 0; i < 9; ++i) {
      yaml += std::string(i ? ", *" : "*") + prev;
    }
    yaml += "]\n";
    prev = level;
  }
  EXPECT_NE(ConversionError(yaml, {.max_output_bytes = 4096}).find("more than 4096 bytes"),
            std::string::npos);
  // Exactly at the limit is fine.
  EXPECT_EQ(ConversionError("[ab]", {.max_output_bytes = 6}), "");
  EXPECT_NE(ConversionError("[abc]", {.max_output_bytes = 6}).find("more than 6 bytes"),
            std::string::npos);
}

TEST(YamlToJsonTest, ConvertedFlowParsesIntoFlowSpec) {
  const std::string json = ToJson(R"(
name: demo
queues:
  - name: q1
    capacity: 16
stages:
  - name: src
    type: noop_source
    threads: 1
    output_queue: q1
    config:
      message: "hi"
)");
  flowpipe::v1::FlowSpec spec;
  ASSERT_TRUE(google::protobuf::util::JsonStringToMessage(json, &spec).ok()) << json;
  EXPECT_EQ(spec.name(), "demo");
  ASSERT_EQ(spec.queues_size(), 1);
  EXPECT_EQ(spec.queues(0).capacity(), 16u);
  EXPECT_EQ(spec.stages(0).config().fields().at("message").string_value(), "hi");
}

// ------------------------------------------------------------------
// ProtobufConfigParser
// ------------------------------------------------------------------

TEST(ProtobufConfigParserTest, ParsesStructIntoMessage) {
  google::protobuf::Struct config;
  (*config.mutable_fields())["name"].set_string_value("q");
  (*config.mutable_fields())["capacity"].set_number_value(8);

  flowpipe::v1::QueueSpec out;
  std::string error;
  ASSERT_TRUE(ProtobufConfigParser<flowpipe::v1::QueueSpec>::Parse(config, &out, &error)) << error;
  EXPECT_EQ(out.name(), "q");
  EXPECT_EQ(out.capacity(), 8u);
}

TEST(ProtobufConfigParserTest, RejectsUnknownFields) {
  google::protobuf::Struct config;
  (*config.mutable_fields())["no_such_field"].set_bool_value(true);

  flowpipe::v1::QueueSpec out;
  std::string error;
  EXPECT_FALSE(ProtobufConfigParser<flowpipe::v1::QueueSpec>::Parse(config, &out, &error));
  EXPECT_FALSE(error.empty());
  // The error output is optional.
  EXPECT_FALSE(ProtobufConfigParser<flowpipe::v1::QueueSpec>::Parse(config, &out));
}

TEST(ProtobufConfigParserTest, RejectsNullOutput) {
  google::protobuf::Struct config;
  std::string error;
  EXPECT_FALSE(ProtobufConfigParser<flowpipe::v1::QueueSpec>::Parse(config, nullptr, &error));
  EXPECT_EQ(error, "config output pointer is null");
  EXPECT_FALSE(ProtobufConfigParser<flowpipe::v1::QueueSpec>::Parse(config, nullptr));
}

TEST(ProtobufConfigParserTest, ReportsUnserializableStruct) {
  // A NaN number cannot be represented in JSON, so serialisation fails.
  google::protobuf::Struct config;
  (*config.mutable_fields())["capacity"].set_number_value(std::numeric_limits<double>::quiet_NaN());

  flowpipe::v1::QueueSpec out;
  std::string error;
  EXPECT_FALSE(ProtobufConfigParser<flowpipe::v1::QueueSpec>::Parse(config, &out, &error));
  EXPECT_FALSE(error.empty());
  EXPECT_FALSE(ProtobufConfigParser<flowpipe::v1::QueueSpec>::Parse(config, &out));
}

// ------------------------------------------------------------------
// Payload / PayloadMeta
// ------------------------------------------------------------------

TEST(PayloadTest, TraceAndSchemaFlags) {
  PayloadMeta meta;
  EXPECT_FALSE(meta.has_trace());
  EXPECT_FALSE(meta.has_schema_id());
  meta.trace_id[PayloadMeta::trace_id_size - 1] = 1;
  meta.schema_id = "s";
  EXPECT_TRUE(meta.has_trace());
  EXPECT_TRUE(meta.has_schema_id());
}

TEST(PayloadTest, EraseMissingAttrReturnsFalse) {
  PayloadMeta meta;
  EXPECT_FALSE(meta.erase_attr("missing"));
  EXPECT_EQ(meta.get_attr("missing"), nullptr);
  meta.set_attr("k", int64_t{1});
  EXPECT_FALSE(meta.erase_attr("other"));
}

TEST(PayloadTest, DataAndEmpty) {
  Payload empty;
  EXPECT_TRUE(empty.empty());
  EXPECT_EQ(empty.data(), nullptr);

  auto buf = AllocatePayloadBuffer(3);
  buf[0] = 'a';
  Payload p(std::move(buf), 3);
  EXPECT_FALSE(p.empty());
  EXPECT_EQ(p.data()[0], 'a');
  const Payload& cp = p;
  EXPECT_EQ(cp.data()[0], 'a');

  Payload zero(AllocatePayloadBuffer(1), 0);
  EXPECT_TRUE(zero.empty());
}

// ------------------------------------------------------------------
// StageFactory
// ------------------------------------------------------------------

TEST(StageFactoryTest, MissingPluginThrows) {
  StageFactory factory("/nonexistent-plugin-dir");
  EXPECT_THROW(factory.load("libstage_missing.so"), std::runtime_error);
  EXPECT_THROW(factory.load("/nonexistent-plugin-dir/abs.so"), std::runtime_error);
}

// Returns the message of the runtime_error load() throws.
std::string LoadError(StageFactory& factory, const std::string& name) {
  try {
    factory.load(name);
  } catch (const std::runtime_error& ex) {
    return ex.what();
  }
  ADD_FAILURE() << "expected load(" << name << ") to throw";
  return {};
}

TEST(StageFactoryTest, RejectsParentDirectoryComponents) {
  StageFactory factory("/nonexistent-plugin-dir");
  for (const char* name : {"..", "../libevil.so", "sub/../../libevil.so", "sub/..",
                           "/nonexistent-plugin-dir/../libevil.so"}) {
    EXPECT_NE(LoadError(factory, name).find("must not contain '..'"), std::string::npos) << name;
  }
}

TEST(StageFactoryTest, RejectsEmptyPluginName) {
  StageFactory factory("/nonexistent-plugin-dir");
  EXPECT_NE(LoadError(factory, "").find("must not be empty"), std::string::npos);
}

// A fresh directory under $TMPDIR (or /tmp), removed on destruction.
class TempDir {
 public:
  TempDir() {
    const char* tmp = std::getenv("TMPDIR");
    std::string pattern =
        std::string(tmp != nullptr && *tmp != '\0' ? tmp : "/tmp") + "/flowpipe-util-test-XXXXXX";
    if (::mkdtemp(pattern.data()) == nullptr) {
      throw std::runtime_error("mkdtemp failed");
    }
    path_ = std::filesystem::canonical(pattern);
  }
  ~TempDir() {
    std::error_code ec;
    std::filesystem::remove_all(path_, ec);
  }
  TempDir(const TempDir&) = delete;
  TempDir& operator=(const TempDir&) = delete;

  const std::filesystem::path& path() const {
    return path_;
  }

 private:
  std::filesystem::path path_;
};

TEST(StageFactoryTest, ResolvesRelativeNamesUnderPluginDir) {
  TempDir dir;
  StageFactory factory(dir.path().string() + "/");
  // Nothing is there: the error names the resolved path.
  EXPECT_NE(LoadError(factory, "sub/./libstage_x.so")
                .find("plugin not found: " + dir.path().string() + "/sub/libstage_x.so"),
            std::string::npos);
  // "..x" is an ordinary file name, not a parent reference.
  EXPECT_NE(LoadError(factory, "..libstage_x.so")
                .find("plugin not found: " + dir.path().string() + "/..libstage_x.so"),
            std::string::npos);
}

TEST(StageFactoryTest, MissingPluginDirectoryIsReported) {
  StageFactory factory("/nonexistent-plugin-dir");
  EXPECT_NE(LoadError(factory, "libstage_x.so")
                .find("cannot resolve plugin directory /nonexistent-plugin-dir"),
            std::string::npos);
}

TEST(StageFactoryTest, SymlinksMustStayInsidePluginDir) {
  TempDir outside;
  TempDir dir;
  namespace fs = std::filesystem;
  fs::copy_file(FP_GOOD_ABI_PLUGIN, dir.path() / "libstage_real.so");
  fs::copy_file(FP_GOOD_ABI_PLUGIN, outside.path() / "libstage_evil.so");
  // In-directory symlink: allowed, loads the canonical target.
  fs::create_symlink(dir.path() / "libstage_real.so", dir.path() / "libstage_link.so");
  // Symlinks leading out of the directory, to a file or via a directory.
  fs::create_symlink(outside.path() / "libstage_evil.so", dir.path() / "libstage_out.so");
  fs::create_symlink(outside.path(), dir.path() / "sub");

  StageFactory factory(dir.path().string());
  LoadedPlugin plugin = factory.load("libstage_link.so");
  EXPECT_EQ(plugin.path, (dir.path() / "libstage_real.so").string());
  EXPECT_NE(plugin.create, nullptr);
  factory.unload(plugin);

  EXPECT_NE(LoadError(factory, "libstage_out.so").find("escapes plugin directory"),
            std::string::npos);
  EXPECT_NE(LoadError(factory, "sub/libstage_evil.so").find("escapes plugin directory"),
            std::string::npos);
}

TEST(StageFactoryTest, PluginDirectoryFromEnvironment) {
  unsetenv("FLOW_PIPE_PLUGIN_PATH");
  const std::string compiled_in = StageFactory::DefaultPluginDir();
  EXPECT_FALSE(compiled_in.empty());

  TempDir dir;
  std::filesystem::copy_file(FP_GOOD_ABI_PLUGIN, dir.path() / "libstage_env.so");
  setenv("FLOW_PIPE_PLUGIN_PATH", dir.path().c_str(), 1);
  EXPECT_EQ(StageFactory::DefaultPluginDir(), dir.path().string());
  StageFactory factory;  // picks the directory up from the environment
  LoadedPlugin plugin = factory.load("libstage_env.so");
  EXPECT_EQ(plugin.path, (dir.path() / "libstage_env.so").string());
  factory.unload(plugin);

  // Empty means unset.
  setenv("FLOW_PIPE_PLUGIN_PATH", "", 1);
  EXPECT_EQ(StageFactory::DefaultPluginDir(), compiled_in);
  unsetenv("FLOW_PIPE_PLUGIN_PATH");
}

TEST(StageFactoryTest, AbiVersionHandshake) {
  StageFactory factory("/nonexistent-plugin-dir");

  LoadedPlugin plugin = factory.load(FP_GOOD_ABI_PLUGIN);
  EXPECT_NE(plugin.create, nullptr);
  EXPECT_NE(plugin.destroy, nullptr);
  factory.unload(plugin);

  const std::string expected = "expected stage ABI version " + std::to_string(kStageAbiVersion);
  const std::string missing = LoadError(factory, FP_NO_ABI_PLUGIN);
  EXPECT_NE(missing.find("does not export flowpipe_stage_abi_version()"), std::string::npos)
      << missing;
  EXPECT_NE(missing.find(expected), std::string::npos) << missing;

  const std::string mismatch = LoadError(factory, FP_BAD_ABI_PLUGIN);
  EXPECT_NE(mismatch.find("has version 999, runtime expects 1"), std::string::npos) << mismatch;

  // A library that is not a plugin at all is still rejected.
  EXPECT_NE(LoadError(factory, FP_NON_PLUGIN_LIBRARY).find("invalid stage plugin ABI"),
            std::string::npos);
}

TEST(StageFactoryTest, AbsolutePathsCanBeDisabled) {
  StageFactory factory("/nonexistent-plugin-dir");
  // Allowed by default: the error comes from dlopen, not the path check.
  EXPECT_EQ(LoadError(factory, "/nonexistent/abs.so").find("disabled"), std::string::npos);

  for (const char* off : {"0", "false", "FALSE", "no", "off"}) {
    setenv("FLOWPIPE_ALLOW_ABSOLUTE_PLUGIN_PATHS", off, 1);
    EXPECT_NE(LoadError(factory, "/nonexistent/abs.so").find("absolute plugin paths are disabled"),
              std::string::npos)
        << off;
  }
  setenv("FLOWPIPE_ALLOW_ABSOLUTE_PLUGIN_PATHS", "1", 1);
  EXPECT_EQ(LoadError(factory, "/nonexistent/abs.so").find("disabled"), std::string::npos);
  unsetenv("FLOWPIPE_ALLOW_ABSOLUTE_PLUGIN_PATHS");
}

TEST(StageFactoryTest, UnloadIsIdempotentOnEmptyHandle) {
  StageFactory factory;
  LoadedPlugin plugin{};
  factory.unload(plugin);
  EXPECT_EQ(plugin.handle, nullptr);
}

// ------------------------------------------------------------------
// SignalHandler
// ------------------------------------------------------------------

TEST(SignalHandlerTest, RelaysSignalToStopFlag) {
  std::atomic<bool> stop{false};
  SignalHandler::install(stop);
  EXPECT_FALSE(SignalHandler::relay());
  EXPECT_FALSE(stop.load());

  ASSERT_EQ(std::raise(SIGTERM), 0);
  EXPECT_TRUE(SignalHandler::relay());
  EXPECT_TRUE(stop.load());
  SignalHandler::uninstall();
}

TEST(SignalHandlerTest, ReportsWhichSignalArrived) {
  for (const int sig : {SIGINT, SIGTERM}) {
    std::atomic<bool> stop{false};
    SignalHandler::install(stop);
    EXPECT_EQ(SignalHandler::received_signal(), 0);
    ASSERT_EQ(std::raise(sig), 0);
    EXPECT_EQ(SignalHandler::received_signal(), sig);
    SignalHandler::uninstall();
  }
}

TEST(SignalHandlerTest, InstallClearsSignalFromPreviousRun) {
  std::atomic<bool> first{false};
  SignalHandler::install(first);
  ASSERT_EQ(std::raise(SIGINT), 0);
  EXPECT_TRUE(SignalHandler::relay());
  SignalHandler::uninstall();

  // After uninstall the stop flag is forgotten.
  EXPECT_FALSE(SignalHandler::relay());

  std::atomic<bool> second{false};
  SignalHandler::install(second);
  EXPECT_FALSE(SignalHandler::relay());
  EXPECT_FALSE(second.load());
  SignalHandler::uninstall();
}

void CustomHandler(int) {}

TEST(SignalHandlerTest, UninstallRestoresPreviousHandlers) {
  struct sigaction custom{};
  custom.sa_handler = CustomHandler;
  sigemptyset(&custom.sa_mask);
  struct sigaction old_int{};
  struct sigaction old_term{};
  ASSERT_EQ(sigaction(SIGINT, &custom, &old_int), 0);
  ASSERT_EQ(sigaction(SIGTERM, &custom, &old_term), 0);

  std::atomic<bool> stop{false};
  SignalHandler::install(stop);
  // A nested install keeps the original dispositions for uninstall().
  SignalHandler::install(stop);
  struct sigaction current{};
  ASSERT_EQ(sigaction(SIGINT, nullptr, &current), 0);
  EXPECT_NE(current.sa_handler, &CustomHandler);

  SignalHandler::uninstall();
  ASSERT_EQ(sigaction(SIGINT, nullptr, &current), 0);
  EXPECT_EQ(current.sa_handler, &CustomHandler);
  ASSERT_EQ(sigaction(SIGTERM, nullptr, &current), 0);
  EXPECT_EQ(current.sa_handler, &CustomHandler);
  // Idempotent.
  SignalHandler::uninstall();

  ASSERT_EQ(sigaction(SIGINT, &old_int, nullptr), 0);
  ASSERT_EQ(sigaction(SIGTERM, &old_term, nullptr), 0);
}

TEST(SignalHandlerDeathTest, SecondSignalTerminatesProcess) {
  GTEST_FLAG_SET(death_test_style, "threadsafe");
  for (const int sig : {SIGINT, SIGTERM}) {
    EXPECT_EXIT(
        {
          std::atomic<bool> stop{false};
          SignalHandler::install(stop);
          (void)std::raise(sig);  // first: recorded for a graceful stop
          (void)std::raise(sig);  // second: default disposition, process dies
          std::_Exit(0);
        },
        testing::KilledBySignal(sig), "")
        << sig;
  }
}

}  // namespace
}  // namespace flowpipe
