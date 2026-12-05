cmake_minimum_required(VERSION 3.20)

project(stage_stdout_sink LANGUAGES CXX)

add_library(stage_stdout_sink SHARED
        stdout_sink.cc
)

# Hidden visibility: only the extern "C" entry points marked
# FLOWPIPE_PLUGIN_API (create/destroy/ABI version) are exported, so the
# plugin's internals (and its statically linked protobuf code) cannot clash
# with symbols of the runtime or of other plugins. The runtime still
# dynamic_casts the returned IStage* to the stage interfaces and to
# ConfigurableStage: libstdc++ compares type_info by name, which works across
# hidden copies of the same class.
# INSTALL_RPATH: plugins are installed to <prefix>/plugins and link
# libflowpipe_runtime.so from <prefix>/<libdir>.
set_target_properties(stage_stdout_sink PROPERTIES
        OUTPUT_NAME stage_stdout_sink
        PREFIX "lib"
        CXX_VISIBILITY_PRESET hidden
        VISIBILITY_INLINES_HIDDEN YES
        INSTALL_RPATH "$ORIGIN/../${CMAKE_INSTALL_LIBDIR}"
)

target_include_directories(stage_stdout_sink
        PRIVATE
        ${PROJECT_SOURCE_DIR}/../../runtime/include
)

target_link_libraries(stage_stdout_sink
        PRIVATE
        flowpipe_runtime
)

target_compile_features(stage_stdout_sink
        PRIVATE cxx_std_20
)

if(COMMAND flowpipe_harden)
    flowpipe_harden(stage_stdout_sink)
endif()

install(TARGETS stage_stdout_sink
        LIBRARY DESTINATION ${CMAKE_INSTALL_PREFIX}/plugins
)