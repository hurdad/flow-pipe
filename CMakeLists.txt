cmake_minimum_required(VERSION 3.22)

project(flow_pipe
        VERSION 0.1.0
        DESCRIPTION "Kubernetes-native pipeline runtime"
        LANGUAGES CXX
)

# --------------------------------------------------
# Global C++ configuration
# --------------------------------------------------

set(CMAKE_CXX_STANDARD 20)
set(CMAKE_CXX_STANDARD_REQUIRED ON)
set(CMAKE_CXX_EXTENSIONS OFF)

# Position-independent code (shared libs, plugins, etc.)
set(CMAKE_POSITION_INDEPENDENT_CODE ON)

# Export compile_commands.json for tooling
set(CMAKE_EXPORT_COMPILE_COMMANDS ON)

# Default build type
if(NOT CMAKE_BUILD_TYPE)
    set(CMAKE_BUILD_TYPE Release)
endif()

include(CTest)

# --------------------------------------------------
# Compiler warnings
# --------------------------------------------------

if(CMAKE_CXX_COMPILER_ID MATCHES "Clang|GNU")
    add_compile_options(
            -Wall
            -Wextra
            -Wpedantic
    )
endif()

# --------------------------------------------------
# Static analysis / sanitizers / coverage (opt-in)
# --------------------------------------------------

# Sanitizers: "address,undefined" (recommended default for CI) or "thread".
# ASan and TSan cannot be combined.
set(FLOWPIPE_SANITIZERS "" CACHE STRING
        "Comma-separated sanitizers to enable (e.g. address,undefined or thread)")
option(FLOWPIPE_ENABLE_CLANG_TIDY "Run clang-tidy on first-party sources during the build" OFF)
option(FLOWPIPE_ENABLE_COVERAGE "Instrument first-party code for gcov/llvm-cov coverage" OFF)

if(FLOWPIPE_SANITIZERS)
    if(FLOWPIPE_SANITIZERS MATCHES "thread" AND FLOWPIPE_SANITIZERS MATCHES "address")
        message(FATAL_ERROR "FLOWPIPE_SANITIZERS: thread and address sanitizers cannot be combined")
    endif()
    message(STATUS "Sanitizers enabled: ${FLOWPIPE_SANITIZERS}")
    add_compile_options(
            -fsanitize=${FLOWPIPE_SANITIZERS}
            -fno-omit-frame-pointer
            -fno-sanitize-recover=all
            -g
    )
    add_link_options(-fsanitize=${FLOWPIPE_SANITIZERS})
endif()

if(FLOWPIPE_ENABLE_COVERAGE)
    if(NOT CMAKE_CXX_COMPILER_ID MATCHES "Clang|GNU")
        message(FATAL_ERROR "FLOWPIPE_ENABLE_COVERAGE requires GCC or Clang")
    endif()
    message(STATUS "Coverage instrumentation enabled")
    # -fprofile-update=atomic: the runtime's worker threads hit the same
    # counters concurrently; non-atomic updates corrupt them and gcov then
    # reports negative hit counts that gcovr refuses to parse.
    add_compile_options(--coverage -fprofile-update=atomic -O0 -g)
    add_link_options(--coverage)
endif()

if(FLOWPIPE_ENABLE_CLANG_TIDY)
    find_program(CLANG_TIDY_EXE NAMES clang-tidy REQUIRED)
    message(STATUS "clang-tidy enabled: ${CLANG_TIDY_EXE}")
    # Configuration lives in .clang-tidy at the repository root. Generated
    # protobuf targets opt out (see proto/ and stages/).
    set(CMAKE_CXX_CLANG_TIDY ${CLANG_TIDY_EXE})
endif()

# --------------------------------------------------
# Optional components
# --------------------------------------------------

option(FLOWPIPE_ENABLE_OTEL "Enable OpenTelemetry integration" OFF)
add_compile_definitions($<$<BOOL:${FLOWPIPE_ENABLE_OTEL}>:FLOWPIPE_ENABLE_OTEL>)

if(FLOWPIPE_ENABLE_OTEL)
    # Use the system-installed opentelemetry-cpp (e.g. Ubuntu's
    # opentelemetry-cpp-dev package).
    find_package(opentelemetry-cpp CONFIG REQUIRED
            COMPONENTS
            api
            sdk
            ext_common
            ext_http_curl
            exporters_otlp_common
            exporters_otlp_grpc
            exporters_otlp_http
    )
    message(STATUS "Found opentelemetry-cpp ${opentelemetry-cpp_VERSION}")
endif()

# --------------------------------------------------
# Formatting: `format` rewrites in place, `format-check` reports and fails (CI)
# --------------------------------------------------

find_program(CLANG_FORMAT_EXE NAMES clang-format)
if(CLANG_FORMAT_EXE)
    add_custom_target(format
            COMMAND ${CMAKE_COMMAND}
                -DCLANG_FORMAT_EXE=${CLANG_FORMAT_EXE}
                -DSOURCE_DIR=${CMAKE_SOURCE_DIR}
                -P ${CMAKE_SOURCE_DIR}/cmake/RunClangFormat.cmake
            WORKING_DIRECTORY ${CMAKE_SOURCE_DIR}
            COMMENT "Running clang-format using ${CMAKE_SOURCE_DIR}/.clang-format")
    add_custom_target(format-check
            COMMAND ${CMAKE_COMMAND}
                -DCLANG_FORMAT_EXE=${CLANG_FORMAT_EXE}
                -DSOURCE_DIR=${CMAKE_SOURCE_DIR}
                -DCHECK=ON
                -P ${CMAKE_SOURCE_DIR}/cmake/RunClangFormat.cmake
            WORKING_DIRECTORY ${CMAKE_SOURCE_DIR}
            COMMENT "Checking formatting against ${CMAKE_SOURCE_DIR}/.clang-format")
endif()

# --------------------------------------------------
# Hardening (stack protector, _FORTIFY_SOURCE, full RELRO) for the runtime
# and stage plugins: see cmake/Hardening.cmake
# --------------------------------------------------

include(${CMAKE_CURRENT_SOURCE_DIR}/cmake/Hardening.cmake)

# --------------------------------------------------
# Install layout (CMAKE_INSTALL_LIBDIR etc.), used by the runtime's and the
# stages' install rules and RPATHs.
# --------------------------------------------------

include(GNUInstallDirs)

# --------------------------------------------------
# Subdirectories
# --------------------------------------------------

add_subdirectory(proto)
add_subdirectory(runtime)
add_subdirectory(stages/noop_source)
add_subdirectory(stages/noop_transform)
add_subdirectory(stages/stdout_sink)
