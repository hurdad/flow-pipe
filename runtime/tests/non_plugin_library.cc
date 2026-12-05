// A shared library that deliberately does not export the stage plugin ABI
// (flowpipe_create_stage / flowpipe_destroy_stage).
extern "C" int flowpipe_not_a_plugin() {
  return 0;
}
