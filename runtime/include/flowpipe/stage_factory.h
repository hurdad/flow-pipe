#pragma once

#include <google/protobuf/struct.pb.h>

#include <memory>
#include <string>

#include "flowpipe/plugin.h"
#include "flowpipe/stage.h"

namespace flowpipe {

struct LoadedPlugin {
  void* handle = nullptr;
  CreateStageFn create = nullptr;
  DestroyStageFn destroy = nullptr;
  std::string path;
};

class StageLoader {
 public:
  virtual ~StageLoader() = default;

  virtual LoadedPlugin load(const std::string& plugin_name) = 0;
  virtual void unload(LoadedPlugin& plugin) = 0;
};

class StageFactory : public StageLoader {
 public:
  // Plugin directory used when none is given: $FLOW_PIPE_PLUGIN_PATH if set
  // and non-empty, else the compiled-in default (<install prefix>/plugins,
  // i.e. /opt/flow-pipe/plugins in the runtime image).
  static std::string DefaultPluginDir();

  explicit StageFactory(std::string plugin_dir = DefaultPluginDir());

  LoadedPlugin load(const std::string& plugin_name) override;
  void unload(LoadedPlugin& plugin) override;

 private:
  std::string resolve_path(const std::string& plugin_name);

  std::string plugin_dir_;
};

}  // namespace flowpipe
