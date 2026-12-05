#include "flowpipe/stage_factory.h"

#include <dlfcn.h>
#include <google/protobuf/struct.pb.h>

#include <cerrno>
#include <cstdlib>
#include <cstring>
#include <filesystem>
#include <memory>
#include <stdexcept>
#include <string>

// Compiled-in plugin directory; CMake sets it to <install prefix>/plugins so
// it matches where the in-tree stages are installed.
#ifndef FLOWPIPE_DEFAULT_PLUGIN_DIR
#define FLOWPIPE_DEFAULT_PLUGIN_DIR "/opt/flow-pipe/plugins"
#endif

namespace flowpipe {

std::string StageFactory::DefaultPluginDir() {
  const char* env = std::getenv("FLOW_PIPE_PLUGIN_PATH");
  if (env != nullptr && *env != '\0') {
    return env;
  }
  return FLOWPIPE_DEFAULT_PLUGIN_DIR;
}

StageFactory::StageFactory(std::string plugin_dir) : plugin_dir_(std::move(plugin_dir)) {}

LoadedPlugin StageFactory::load(const std::string& plugin_name) {
  std::string path = resolve_path(plugin_name);

  dlerror();  // clear any previous error
  // RTLD_NODELETE: keep the plugin mapped after dlclose. Plugins carry
  // protobuf-generated code that registers descriptors in the process-wide
  // pool and cannot be unregistered, so unmapping and later reloading a
  // plugin aborts in protobuf; objects created by plugin code (payload
  // buffers, for one) may also outlive the stage that made them.
  void* handle = dlopen(path.c_str(), RTLD_NOW | RTLD_LOCAL | RTLD_NODELETE);
  if (!handle) {
    throw std::runtime_error(dlerror());
  }

  // ABI handshake before any other symbol is used: a plugin built against
  // different stage headers would otherwise be called with mismatched
  // vtables and struct layouts.
  auto abi_version =
      reinterpret_cast<StageAbiVersionFn>(dlsym(handle, FLOWPIPE_STAGE_ABI_VERSION_SYMBOL));
  if (!abi_version) {
    dlclose(handle);
    throw std::runtime_error("invalid stage plugin ABI: " + path + " does not export " +
                             FLOWPIPE_STAGE_ABI_VERSION_SYMBOL + "() (expected stage ABI version " +
                             std::to_string(kStageAbiVersion) +
                             "; rebuild the plugin against the flow-pipe SDK and use "
                             "FLOWPIPE_DECLARE_STAGE_ABI())");
  }
  const uint32_t actual = abi_version();
  if (actual != kStageAbiVersion) {
    dlclose(handle);
    throw std::runtime_error("incompatible stage plugin ABI: " + path + " has version " +
                             std::to_string(actual) + ", runtime expects " +
                             std::to_string(kStageAbiVersion) +
                             " (rebuild the plugin against this flow-pipe SDK)");
  }

  auto create = reinterpret_cast<CreateStageFn>(dlsym(handle, FLOWPIPE_CREATE_STAGE_SYMBOL));
  auto destroy = reinterpret_cast<DestroyStageFn>(dlsym(handle, FLOWPIPE_DESTROY_STAGE_SYMBOL));

  if (!create || !destroy) {
    dlclose(handle);
    throw std::runtime_error("invalid stage plugin ABI: " + path + " does not export " +
                             FLOWPIPE_CREATE_STAGE_SYMBOL + "/" + FLOWPIPE_DESTROY_STAGE_SYMBOL);
  }

  return LoadedPlugin{
      .handle = handle,
      .create = create,
      .destroy = destroy,
      .path = path,
  };
}

void StageFactory::unload(LoadedPlugin& plugin) {
  if (plugin.handle) {
    dlclose(plugin.handle);
    plugin.handle = nullptr;
  }
}

namespace {

// True if any '/'-separated component of `path` is exactly "..".
bool HasParentComponent(const std::string& path) {
  size_t start = 0;
  while (start <= path.size()) {
    size_t end = path.find('/', start);
    if (end == std::string::npos) {
      end = path.size();
    }
    if (path.compare(start, end - start, "..") == 0 && end - start == 2) {
      return true;
    }
    start = end + 1;
  }
  return false;
}

// FLOWPIPE_ALLOW_ABSOLUTE_PLUGIN_PATHS=0|false|no|off forbids absolute plugin
// paths; anything else (including unset) allows them.
bool AbsolutePluginPathsAllowed() {
  const char* raw = std::getenv("FLOWPIPE_ALLOW_ABSOLUTE_PLUGIN_PATHS");
  if (raw == nullptr) {
    return true;
  }
  const std::string value(raw);
  return !(value == "0" || value == "false" || value == "FALSE" || value == "no" || value == "off");
}

// realpath(3): the canonical absolute path with every symlink resolved, or
// an error naming `what` when the path does not exist or cannot be read.
std::string RealPath(const std::string& path, const char* what) {
  std::unique_ptr<char, decltype(&std::free)> resolved(::realpath(path.c_str(), nullptr),
                                                       &std::free);
  if (!resolved) {
    const int err = errno;
    throw std::runtime_error(std::string(what) + " " + path + ": " + std::strerror(err));
  }
  return resolved.get();
}

}  // namespace

// Plugin names come from the flow spec, so they decide which shared object
// this process dlopen()s and runs. Resolution rules:
//  - ".." path components are rejected everywhere.
//  - Relative names are resolved under plugin_dir_ and, after resolving every
//    symlink (realpath), must still name a file inside the real plugin
//    directory: a symlink in the plugin directory cannot point elsewhere.
//  - Absolute paths are loaded as-is. They are allowed by default because
//    tests and local CLI flows point at freshly built plugins; set
//    FLOWPIPE_ALLOW_ABSOLUTE_PLUGIN_PATHS=0 to restrict a deployment to
//    plugin_dir_.
std::string StageFactory::resolve_path(const std::string& plugin_name) {
  if (plugin_name.empty()) {
    throw std::runtime_error("plugin name must not be empty");
  }

  if (HasParentComponent(plugin_name)) {
    throw std::runtime_error("plugin path must not contain '..': " + plugin_name);
  }

  if (plugin_name[0] == '/') {
    if (!AbsolutePluginPathsAllowed()) {
      throw std::runtime_error(
          "absolute plugin paths are disabled (FLOWPIPE_ALLOW_ABSOLUTE_PLUGIN_PATHS): " +
          plugin_name);
    }
    return plugin_name;
  }

  const std::filesystem::path dir(RealPath(plugin_dir_, "cannot resolve plugin directory"));
  const std::string candidate = (dir / plugin_name).lexically_normal().string();
  const std::filesystem::path resolved(RealPath(candidate, "plugin not found:"));

  // Both paths are canonical, so a component-wise prefix check is exact.
  const std::filesystem::path relative = resolved.lexically_relative(dir);
  if (relative.empty() || *relative.begin() == ".." || *relative.begin() == ".") {
    throw std::runtime_error("plugin path escapes plugin directory " + dir.string() + ": " +
                             plugin_name + " resolves to " + resolved.string());
  }

  return resolved.string();
}

}  // namespace flowpipe
