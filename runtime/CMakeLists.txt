# ============================================================
# flowpipe runtime
# ============================================================

# ------------------------------------------------------------
# Guard against double inclusion (VERY IMPORTANT)
# ------------------------------------------------------------
if(TARGET flowpipe_runtime)
    return()
endif()

include(GNUInstallDirs)

# ------------------------------------------------------------
# Dependencies
# ------------------------------------------------------------
find_package(Protobuf REQUIRED)
find_package(spdlog REQUIRED)
find_library(JEMALLOC_LIB
        NAMES jemalloc
        REQUIRED
)

# ------------------------------------------------------------
# Runtime shared library
# ------------------------------------------------------------
add_library(flowpipe_runtime SHARED
        src/runtime.cc
        src/signal_handler.cc

        # Plugin infrastructure
        src/stage_factory.cc
        src/stage_registry.cc

        # Stage execution
        src/stage_metrics.cc
        src/stage_runner.cc

        # Observability
        src/observability/defaults.cc
        src/observability/observability.cc
        src/observability/observability_state.cc
        src/observability/metrics.cc
        src/observability/tracing.cc
        src/observability/logging.cc
        src/observability/logging_runtime.cc
        src/observability/local_logging.cc
        src/observability/jemalloc_stats.cc
)

# ------------------------------------------------------------
# Runtime dependencies
# ------------------------------------------------------------
# flowpipe_proto is a static library holding the generated FlowSpec /
# ObservabilityConfig code. It is linked into this shared library ONLY:
# executables and tests get the symbols from libflowpipe_runtime.so. Linking
# the archive into both would put two copies of the generated code (and two
# descriptor registrations for flowpipe/v1/*.proto) into one process.
# Its headers are part of the runtime's public API (runtime.h includes
# flow.pb.h), so the include directory is propagated explicitly.
target_link_libraries(flowpipe_runtime
        PUBLIC
        protobuf::libprotobuf

        PRIVATE
        flowpipe_proto
        dl
        ${JEMALLOC_LIB}
        spdlog::spdlog
)
target_include_directories(flowpipe_runtime
        PUBLIC
        $<BUILD_INTERFACE:$<TARGET_PROPERTY:flowpipe_proto,INTERFACE_INCLUDE_DIRECTORIES>>
)

# ------------------------------------------------------------
# Optional OpenTelemetry
# ------------------------------------------------------------
if(FLOWPIPE_ENABLE_OTEL)
    target_link_libraries(flowpipe_runtime
            PRIVATE
            opentelemetry-cpp::api
            opentelemetry-cpp::sdk
            opentelemetry-cpp::metrics
            opentelemetry-cpp::trace
            opentelemetry-cpp::logs
            opentelemetry-cpp::resources

            opentelemetry-cpp::otlp_grpc_exporter
            opentelemetry-cpp::otlp_grpc_metrics_exporter
            opentelemetry-cpp::otlp_grpc_log_record_exporter

            opentelemetry-cpp::ext
            opentelemetry-cpp::otlp_http_exporter
            opentelemetry-cpp::otlp_http_metric_exporter
            opentelemetry-cpp::otlp_http_log_record_exporter
    )
endif()

# Directory StageFactory loads relative plugin names from when
# FLOW_PIPE_PLUGIN_PATH is unset: where the in-tree stages are installed
# (/opt/flow-pipe/plugins in the runtime image, which installs to /opt/flow-pipe).
set(FLOWPIPE_DEFAULT_PLUGIN_DIR "${CMAKE_INSTALL_PREFIX}/plugins" CACHE PATH
        "Compiled-in default plugin directory (overridden at run time by FLOW_PIPE_PLUGIN_PATH)")

target_compile_definitions(flowpipe_runtime
        PUBLIC $<$<BOOL:${FLOWPIPE_ENABLE_OTEL}>:FLOWPIPE_ENABLE_OTEL>
        PRIVATE FLOWPIPE_DEFAULT_PLUGIN_DIR="${FLOWPIPE_DEFAULT_PLUGIN_DIR}"
)

# Installed RPATH: <prefix>/<libdir>, so libraries installed alongside the
# runtime resolve without LD_LIBRARY_PATH (as for flow_runtime below).
set_target_properties(flowpipe_runtime PROPERTIES
        INSTALL_RPATH "$ORIGIN/../${CMAKE_INSTALL_LIBDIR}"
)

# ------------------------------------------------------------
# Headers
# ------------------------------------------------------------
target_include_directories(flowpipe_runtime
        PUBLIC
        $<BUILD_INTERFACE:${CMAKE_CURRENT_SOURCE_DIR}/include>
        $<INSTALL_INTERFACE:include>
)

# ------------------------------------------------------------
# C++ standard & warnings
# ------------------------------------------------------------
target_compile_features(flowpipe_runtime
        PUBLIC cxx_std_20
)

target_compile_options(flowpipe_runtime
        PRIVATE
        -Wall
        -Wextra
        -Wpedantic
)

if(COMMAND flowpipe_harden)
    flowpipe_harden(flowpipe_runtime)
endif()

# ------------------------------------------------------------
# Runtime executable
# ------------------------------------------------------------
add_executable(flow_runtime
        cmd/flow_runtime/main.cc
)

# No flowpipe_proto here: the generated code lives in libflowpipe_runtime.so
# (see above).
target_link_libraries(flow_runtime
        PRIVATE
        flowpipe_runtime
        yaml-cpp
        spdlog::spdlog
)

# jemalloc must be a direct dependency of the executable, not only of
# libflowpipe_runtime.so: symbol lookup searches the executable's own
# DT_NEEDED list first, so only then does jemalloc's malloc/free win over
# glibc's for the whole process. Otherwise malloc binds to glibc while
# plugins that call jemalloc's extra entry points (libarrow_s3 uses
# sdallocx) hand glibc memory to jemalloc and crash. --no-as-needed keeps
# the dependency although main.cc calls no allocator symbol directly; it is
# a link option (not a push/pop pair around the library) because CMake may
# reorder and deduplicate link-line items.
target_link_options(flow_runtime PRIVATE "LINKER:--no-as-needed")
target_link_libraries(flow_runtime PRIVATE ${JEMALLOC_LIB})

# <prefix>/bin/flow_runtime finds <prefix>/<libdir>/libflowpipe_runtime.so
# without LD_LIBRARY_PATH.
set_target_properties(flow_runtime PROPERTIES
        INSTALL_RPATH "$ORIGIN/../${CMAKE_INSTALL_LIBDIR}"
)

if(COMMAND flowpipe_harden)
    flowpipe_harden(flow_runtime)
endif()

if(BUILD_TESTING)
    add_subdirectory(tests)
endif()

# ============================================================
# Install + CMake package config
# ============================================================
include(CMakePackageConfigHelpers)

# ------------------------------------------------------------
# Install runtime executable
# ------------------------------------------------------------
install(TARGETS flow_runtime
        RUNTIME DESTINATION ${CMAKE_INSTALL_BINDIR}
)

# ------------------------------------------------------------
# Install runtime shared library
# ------------------------------------------------------------
install(TARGETS flowpipe_runtime
        EXPORT flowpipeTargets
        LIBRARY DESTINATION ${CMAKE_INSTALL_LIBDIR}
)

# ------------------------------------------------------------
# Install public headers
# ------------------------------------------------------------
install(
        DIRECTORY ${CMAKE_CURRENT_SOURCE_DIR}/include/
        DESTINATION ${CMAKE_INSTALL_INCLUDEDIR}
)

# ------------------------------------------------------------
# Export targets
# ------------------------------------------------------------
install(EXPORT flowpipeTargets
        NAMESPACE flowpipe::
        DESTINATION ${CMAKE_INSTALL_LIBDIR}/cmake/flowpipe
)

# ------------------------------------------------------------
# Generate package config files
# ------------------------------------------------------------
configure_package_config_file(
        ${CMAKE_SOURCE_DIR}/cmake/flowpipeConfig.cmake.in
        ${CMAKE_CURRENT_BINARY_DIR}/flowpipeConfig.cmake
        INSTALL_DESTINATION ${CMAKE_INSTALL_LIBDIR}/cmake/flowpipe
)

write_basic_package_version_file(
        ${CMAKE_CURRENT_BINARY_DIR}/flowpipeConfigVersion.cmake
        VERSION ${PROJECT_VERSION}
        COMPATIBILITY SameMajorVersion
)

# ------------------------------------------------------------
# Install package config files
# ------------------------------------------------------------
install(FILES
        ${CMAKE_CURRENT_BINARY_DIR}/flowpipeConfig.cmake
        ${CMAKE_CURRENT_BINARY_DIR}/flowpipeConfigVersion.cmake
        DESTINATION ${CMAKE_INSTALL_LIBDIR}/cmake/flowpipe
)
