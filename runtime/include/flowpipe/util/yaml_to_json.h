#pragma once

#include <yaml-cpp/yaml.h>

#include <cstddef>
#include <cstdio>
#include <ostream>
#include <stdexcept>
#include <string>

/*
 * Minimal YAML → JSON emitter.
 *
 * Purpose:
 *   - Convert YAML syntax into JSON text
 *   - Let Protobuf JSON parser handle schema + validation
 *
 * Supported:
 *   - maps
 *   - sequences
 *   - scalars (string)
 *   - null
 *
 * NOTE:
 *   Plain (unquoted) YAML boolean words (true/false/yes/no/on/off) are
 *   emitted as JSON true/false — protobuf JSON rejects quoted booleans for
 *   bool fields. Quoted scalars ("on", 'yes') always stay strings.
 *   All other scalars are emitted as strings; protobuf JSON accepts
 *   quoted integers/floats for numeric fields.
 *
 * LIMITS:
 *   The input is untrusted. YAML aliases are references, so a small file
 *   ("billion laughs") can expand into an enormous document, and a
 *   self-referencing anchor into an endless one. Conversion therefore stops
 *   with YamlToJsonError once the JSON output would exceed
 *   YamlToJsonLimits::max_output_bytes (64 MiB) or nesting exceeds
 *   max_depth (256). Mapping keys must be scalars.
 */

namespace flowpipe::util {

// Thrown when the input cannot be represented as JSON or exceeds the limits.
class YamlToJsonError : public std::runtime_error {
 public:
  using std::runtime_error::runtime_error;
};

struct YamlToJsonLimits {
  std::size_t max_depth = 256;
  std::size_t max_output_bytes = std::size_t{64} << 20;  // 64 MiB
};

namespace detail {

// Accumulates the JSON text and enforces the limits as it grows, so an
// alias bomb is stopped after max_output_bytes, not after expanding fully.
class JsonWriter {
 public:
  explicit JsonWriter(const YamlToJsonLimits& limits) : limits_(limits) {}

  void append(const char* data, std::size_t size) {
    if (size > limits_.max_output_bytes - out_.size()) {
      throw YamlToJsonError("YAML document expands to more than " +
                            std::to_string(limits_.max_output_bytes) +
                            " bytes of JSON (alias expansion?)");
    }
    out_.append(data, size);
  }
  void append(const std::string& s) {
    append(s.data(), s.size());
  }
  void append(char c) {
    append(&c, 1);
  }

  void enter(const YAML::Node& node) {
    if (++depth_ > limits_.max_depth) {
      const YAML::Mark mark = node.Mark();
      throw YamlToJsonError("YAML document nests deeper than " + std::to_string(limits_.max_depth) +
                            " levels (line " + std::to_string(mark.line + 1) + ")");
    }
  }
  void leave() {
    --depth_;
  }

  const std::string& str() const {
    return out_;
  }

 private:
  const YamlToJsonLimits& limits_;
  std::string out_;
  std::size_t depth_ = 0;
};

// Emit a JSON-escaped quoted string. Handles all characters requiring escaping
// per RFC 8259 §7: backslash, double-quote, and control characters (U+0000–U+001F).
inline void json_escape_string(const std::string& s, JsonWriter& out) {
  std::string escaped;
  escaped.reserve(s.size() + 2);
  escaped += '"';
  for (unsigned char c : s) {
    switch (c) {
      case '"':
        escaped += "\\\"";
        break;
      case '\\':
        escaped += "\\\\";
        break;
      case '\n':
        escaped += "\\n";
        break;
      case '\r':
        escaped += "\\r";
        break;
      case '\t':
        escaped += "\\t";
        break;
      default:
        if (c < 0x20) {
          char buf[7];
          // Always fits: c < 0x20, so exactly 6 chars + NUL.
          (void)std::snprintf(buf, sizeof(buf), "\\u%04x", c);
          escaped += buf;
        } else {
          escaped += static_cast<char>(c);
        }
    }
  }
  escaped += '"';
  out.append(escaped);
}

inline void yaml_to_json(const YAML::Node& node, JsonWriter& out);

inline void yaml_map_to_json(const YAML::Node& node, JsonWriter& out) {
  out.append('{');
  bool first = true;
  for (const auto& it : node) {
    if (!first)
      out.append(',');
    first = false;

    // A complex key ("? [a, b]") has no JSON equivalent; as<std::string>()
    // would throw a bare YAML::BadConversion.
    if (!it.first.IsScalar()) {
      const YAML::Mark mark = it.first.Mark();
      throw YamlToJsonError("YAML mapping key at line " + std::to_string(mark.line + 1) +
                            " is not a scalar");
    }
    json_escape_string(it.first.Scalar(), out);
    out.append(':');

    yaml_to_json(it.second, out);
  }
  out.append('}');
}

inline void yaml_seq_to_json(const YAML::Node& node, JsonWriter& out) {
  out.append('[');
  bool first = true;
  for (const auto& item : node) {
    if (!first)
      out.append(',');
    first = false;
    yaml_to_json(item, out);
  }
  out.append(']');
}

inline void yaml_scalar_to_json(const YAML::Node& node, JsonWriter& out) {
  const std::string& val = node.Scalar();

  // yaml-cpp tags plain (unquoted) scalars "?" and quoted ones "!". Only a
  // plain scalar (or one explicitly tagged !!bool) can be a YAML boolean:
  // `key: "on"` is the string "on".
  const std::string& tag = node.Tag();
  if (tag != "?" && tag != "tag:yaml.org,2002:bool") {
    json_escape_string(val, out);
    return;
  }

  // Emit plain YAML boolean words as bare JSON true/false.
  // Protobuf JSON does not accept quoted booleans for bool fields.
  if (val == "true" || val == "True" || val == "TRUE" || val == "yes" || val == "Yes" ||
      val == "YES" || val == "on" || val == "On" || val == "ON") {
    out.append("true");
    return;
  }
  if (val == "false" || val == "False" || val == "FALSE" || val == "no" || val == "No" ||
      val == "NO" || val == "off" || val == "Off" || val == "OFF") {
    out.append("false");
    return;
  }

  json_escape_string(val, out);
}

inline void yaml_to_json(const YAML::Node& node, JsonWriter& out) {
  out.enter(node);
  switch (node.Type()) {
    case YAML::NodeType::Map:
      yaml_map_to_json(node, out);
      break;

    case YAML::NodeType::Sequence:
      yaml_seq_to_json(node, out);
      break;

    case YAML::NodeType::Scalar:
      yaml_scalar_to_json(node, out);
      break;

    case YAML::NodeType::Null:
    default:
      out.append("null");
      break;
  }
  out.leave();
}

}  // namespace detail

// Emit a JSON-escaped quoted string (no size limit).
inline void json_escape_string(const std::string& s, std::ostream& out) {
  const YamlToJsonLimits unlimited{.max_depth = 0,
                                   .max_output_bytes = static_cast<std::size_t>(-1)};
  detail::JsonWriter writer(unlimited);
  detail::json_escape_string(s, writer);
  out << writer.str();
}

// Converts `node` to JSON text and writes it to `out`. Throws
// YamlToJsonError (nothing is written) when the document exceeds `limits`
// or has a non-scalar mapping key.
inline void yaml_to_json(const YAML::Node& node, std::ostream& out,
                         const YamlToJsonLimits& limits = {}) {
  detail::JsonWriter writer(limits);
  detail::yaml_to_json(node, writer);
  out << writer.str();
}

}  // namespace flowpipe::util
