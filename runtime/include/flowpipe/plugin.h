#pragma once

#include <cstdint>

#include "flowpipe/stage.h"

namespace flowpipe {

// Export macros for plugin symbols (default visibility)
#if defined(_WIN32) || defined(_WIN64)
#define FLOWPIPE_PLUGIN_API __declspec(dllexport)
#elif defined(__GNUC__) || defined(__clang__)
#define FLOWPIPE_PLUGIN_API __attribute__((visibility("default")))
#else
#define FLOWPIPE_PLUGIN_API
#endif

// Factory functions exported by plugins
using CreateStageFn = IStage* (*)();
using DestroyStageFn = void (*)(IStage*);
using StageAbiVersionFn = uint32_t (*)();

// Required symbol names
constexpr const char* FLOWPIPE_CREATE_STAGE_SYMBOL = "flowpipe_create_stage";
constexpr const char* FLOWPIPE_DESTROY_STAGE_SYMBOL = "flowpipe_destroy_stage";
constexpr const char* FLOWPIPE_STAGE_ABI_VERSION_SYMBOL = "flowpipe_stage_abi_version";

}  // namespace flowpipe

// Every plugin must use this macro exactly once, at namespace scope in one
// source file. It exports
//
//   extern "C" uint32_t flowpipe_stage_abi_version();
//
// returning the FLOWPIPE_STAGE_ABI_VERSION of the headers the plugin was
// compiled against. The runtime compares it with its own before calling into
// the plugin, so a plugin built against incompatible headers fails to load
// with a clear error instead of crashing.
#define FLOWPIPE_DECLARE_STAGE_ABI()                                     \
  extern "C" FLOWPIPE_PLUGIN_API uint32_t flowpipe_stage_abi_version() { \
    return FLOWPIPE_STAGE_ABI_VERSION;                                   \
  }                                                                      \
  static_assert(true, "FLOWPIPE_DECLARE_STAGE_ABI() must be followed by a semicolon")
