#include <google/protobuf/struct.pb.h>
#include <gtest/gtest.h>
#include <yaml-cpp/yaml.h>

#include <atomic>
#include <csignal>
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
}

}  // namespace
}  // namespace flowpipe
