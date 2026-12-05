cmake_minimum_required(VERSION 3.20)

project(stage_noop_transform LANGUAGES CXX)

# ------------------------------------------------------------
# Dependencies
# ------------------------------------------------------------
find_package(Protobuf REQUIRED)

# ------------------------------------------------------------
# Proto
# ------------------------------------------------------------
set(PROTO_FILES
        noop_transform.proto
)

protobuf_generate_cpp(PROTO_SRCS PROTO_HDRS ${PROTO_FILES})

add_library(stage_noop_transform_proto STATIC
        ${PROTO_SRCS}
        ${PROTO_HDRS}
)

# Generated code: never run clang-tidy on it.
set_target_properties(stage_noop_transform_proto PROPERTIES
        CXX_CLANG_TIDY ""
        # Linked only into the plugin: keep its symbols out of the plugin's
        # dynamic symbol table too (see the plugin target below).
        CXX_VISIBILITY_PRESET hidden
        VISIBILITY_INLINES_HIDDEN YES
)

target_link_libraries(stage_noop_transform_proto
        PUBLIC protobuf::libprotobuf
)

target_include_directories(stage_noop_transform_proto
        PUBLIC
        ${CMAKE_CURRENT_BINARY_DIR}
)

target_compile_features(stage_noop_transform_proto
        PUBLIC cxx_std_20
)

# ------------------------------------------------------------
# Stage plugin
# ------------------------------------------------------------
add_library(stage_noop_transform SHARED
        noop_transform.cc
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
set_target_properties(stage_noop_transform PROPERTIES
        OUTPUT_NAME stage_noop_transform
        PREFIX "lib"
        CXX_VISIBILITY_PRESET hidden
        VISIBILITY_INLINES_HIDDEN YES
        INSTALL_RPATH "$ORIGIN/../${CMAKE_INSTALL_LIBDIR}"
)

target_include_directories(stage_noop_transform
        PRIVATE
        ${PROJECT_SOURCE_DIR}/../../runtime/include
        ${CMAKE_CURRENT_BINARY_DIR}   # for generated .pb.h
)

target_link_libraries(stage_noop_transform
        PRIVATE
        flowpipe_runtime
        stage_noop_transform_proto
)

target_compile_features(stage_noop_transform
        PRIVATE cxx_std_20
)

if(COMMAND flowpipe_harden)
    flowpipe_harden(stage_noop_transform)
endif()

install(TARGETS stage_noop_transform
        LIBRARY DESTINATION ${CMAKE_INSTALL_PREFIX}/plugins
)