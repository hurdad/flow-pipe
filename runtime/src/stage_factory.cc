#include "flowpipe/stage_factory.h"

#include <dlfcn.h>
#include <google/protobuf/struct.pb.h>

#include <cstdlib>
#include <filesystem>
#include <stdexcept>
#include <string>

namespace flowpipe {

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

  auto create = reinterpret_cast<CreateStageFn>(dlsym(handle, FLOWPIPE_CREATE_STAGE_SYMBOL));
  auto destroy = reinterpret_cast<DestroyStageFn>(dlsym(handle, FLOWPIPE_DESTROY_STAGE_SYMBOL));

  if (!create || !destroy) {
    dlclose(handle);
    throw std::runtime_error("invalid stage plugin ABI");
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

}  // namespace

// Plugin names come from the flow spec, so they decide which shared object
// this process dlopen()s and runs. Resolution rules:
//  - ".." path components are rejected everywhere.
//  - Relative names are resolved under plugin_dir_ and must stay inside it.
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

  // With ".." rejected above a relative name cannot climb out of plugin_dir_
  // lexically; check the normalised result anyway as defence in depth.
  std::filesystem::path dir = std::filesystem::path(plugin_dir_).lexically_normal();
  if (!dir.has_filename() && dir.has_relative_path()) {
    dir = dir.parent_path();  // "/plugins/" -> "/plugins"
  }
  const std::filesystem::path resolved = (dir / plugin_name).lexically_normal();
  const std::filesystem::path relative = resolved.lexically_relative(dir);
  if (relative.empty() || *relative.begin() == "..") {
    throw std::runtime_error("plugin path escapes plugin directory: " + plugin_name);
  }

  return resolved.string();
}

}  // namespace flowpipe
