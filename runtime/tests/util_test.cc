#include <google/protobuf/struct.pb.h>
#include <gtest/gtest.h>
#include <yaml-cpp/yaml.h>

#include <atomic>
#include <csignal>
#include <cstdlib>
#include <limits>
#include <sstream>
#include <stdexcept>
#include <string>

#include "flowpipe/payload.h"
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

TEST(StageFactoryTest, ResolvesRelativeNamesUnderPluginDir) {
  StageFactory factory("/nonexistent-plugin-dir/");
  // dlopen fails (nothing is there), and its message names the resolved path.
  EXPECT_NE(
      LoadError(factory, "sub/./libstage_x.so").find("/nonexistent-plugin-dir/sub/libstage_x.so"),
      std::string::npos);
  // "..x" is an ordinary file name, not a parent reference.
  EXPECT_NE(LoadError(factory, "..libstage_x.so").find("/nonexistent-plugin-dir/..libstage_x.so"),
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
