// Minimal stage plugins for the ABI handshake tests (StageFactoryTest),
// built three times with different FP_TEST_ABI_MODE values:
//   0  exports create/destroy but no flowpipe_stage_abi_version()
//   1  a well-formed plugin (FLOWPIPE_DECLARE_STAGE_ABI())
//   2  exports flowpipe_stage_abi_version() returning a foreign version
#include <cstdint>

#include "flowpipe/plugin.h"
#include "flowpipe/stage.h"

#ifndef FP_TEST_ABI_MODE
#error "FP_TEST_ABI_MODE must be defined"
#endif

#if FP_TEST_ABI_MODE == 1
FLOWPIPE_DECLARE_STAGE_ABI();
#elif FP_TEST_ABI_MODE == 2
extern "C" FLOWPIPE_PLUGIN_API uint32_t flowpipe_stage_abi_version() {
  return FLOWPIPE_STAGE_ABI_VERSION + 998;
}
#endif

extern "C" {

FLOWPIPE_PLUGIN_API flowpipe::IStage* flowpipe_create_stage() {
  return nullptr;
}

FLOWPIPE_PLUGIN_API void flowpipe_destroy_stage(flowpipe::IStage* stage) {
  delete stage;
}

}  // extern "C"
