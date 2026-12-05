cmake_minimum_required(VERSION 3.22)

enable_testing()

# Prefer a system-installed GTest but fall back to FetchContent if unavailable.
find_package(GTest QUIET)
if(GTest_FOUND)
    set(GTEST_MAIN_TARGET GTest::gtest_main)
else()
    include(FetchContent)
    FetchContent_Declare(
        googletest
        URL https://github.com/google/googletest/archive/refs/tags/v1.14.0.zip
    )
    # For Windows builds inside FetchContent
    set(gtest_force_shared_crt ON CACHE BOOL "" FORCE)
    FetchContent_MakeAvailable(googletest)
    set(GTEST_MAIN_TARGET gtest_main)
endif()

include(GoogleTest)

add_executable(stage_registry_test
    stage_registry_test.cc
)
target_link_libraries(stage_registry_test
    PRIVATE
        flowpipe_runtime
        flowpipe_proto
        ${GTEST_MAIN_TARGET}
)
gtest_discover_tests(stage_registry_test)

add_executable(stage_runner_test
    stage_runner_test.cc
)
target_link_libraries(stage_runner_test
    PRIVATE
        flowpipe_runtime
        flowpipe_proto
        ${GTEST_MAIN_TARGET}
)
gtest_discover_tests(stage_runner_test)

add_executable(queue_test
    queue_test.cc
)
target_link_libraries(queue_test
    PRIVATE
        flowpipe_runtime
        flowpipe_proto
        ${GTEST_MAIN_TARGET}
)
gtest_discover_tests(queue_test)


add_executable(payload_meta_test
    payload_meta_test.cc
)
target_link_libraries(payload_meta_test
    PRIVATE
        flowpipe_runtime
        flowpipe_proto
        ${GTEST_MAIN_TARGET}
)
gtest_discover_tests(payload_meta_test)

# ------------------------------------------------------------
# Absolute paths to the built stage plugins, so tests can load real stages
# through the runtime without installing them.
# ------------------------------------------------------------
set(FLOWPIPE_TEST_PLUGIN_DEFS
    FP_NOOP_SOURCE_PLUGIN="$<TARGET_FILE:stage_noop_source>"
    FP_NOOP_TRANSFORM_PLUGIN="$<TARGET_FILE:stage_noop_transform>"
    FP_STDOUT_SINK_PLUGIN="$<TARGET_FILE:stage_stdout_sink>"
    # A shared library that is not a stage plugin (no flowpipe_create_stage).
    FP_NON_PLUGIN_LIBRARY="$<TARGET_FILE:flowpipe_proto_shared_probe>"
)

# Minimal shared library without the plugin ABI, for the "invalid plugin" path.
add_library(flowpipe_proto_shared_probe SHARED non_plugin_library.cc)

add_executable(util_test
    util_test.cc
)
target_link_libraries(util_test
    PRIVATE
        flowpipe_runtime
        flowpipe_proto
        yaml-cpp
        ${GTEST_MAIN_TARGET}
)
gtest_discover_tests(util_test)

add_executable(runtime_test
    runtime_test.cc
)
target_compile_definitions(runtime_test PRIVATE ${FLOWPIPE_TEST_PLUGIN_DEFS})
target_link_libraries(runtime_test
    PRIVATE
        flowpipe_runtime
        flowpipe_proto
        # The job-drain regression test installs a delaying log sink.
        spdlog::spdlog
        ${GTEST_MAIN_TARGET}
)
add_dependencies(runtime_test
    stage_noop_source stage_noop_transform stage_stdout_sink flowpipe_proto_shared_probe)
gtest_discover_tests(runtime_test PROPERTIES TIMEOUT 120)

add_executable(observability_test
    observability_test.cc
)
target_compile_definitions(observability_test PRIVATE ${FLOWPIPE_TEST_PLUGIN_DEFS})
target_link_libraries(observability_test
    PRIVATE
        flowpipe_runtime
        flowpipe_proto
        ${GTEST_MAIN_TARGET}
)
if(FLOWPIPE_ENABLE_OTEL)
    target_link_libraries(observability_test
        PRIVATE
            opentelemetry-cpp::api
            opentelemetry-cpp::sdk
            opentelemetry-cpp::metrics
            opentelemetry-cpp::trace
            opentelemetry-cpp::logs
    )
endif()
add_dependencies(observability_test stage_noop_source stage_stdout_sink)
gtest_discover_tests(observability_test PROPERTIES TIMEOUT 120)

# ------------------------------------------------------------
# flow_runtime CLI: run the real binary against generated flow files.
# ------------------------------------------------------------
set(FP_CLI_DIR ${CMAKE_CURRENT_BINARY_DIR}/cli_flows)
file(GENERATE OUTPUT ${FP_CLI_DIR}/job.yaml CONTENT "\
execution:
  mode: EXECUTION_MODE_JOB
queues:
  - name: q1
    capacity: 8
stages:
  - name: src
    type: noop_source
    plugin: $<TARGET_FILE:stage_noop_source>
    threads: 1
    output_queue: q1
    config:
      message: cli
      max_messages: 3
  - name: sink
    type: stdout_sink
    plugin: $<TARGET_FILE:stage_stdout_sink>
    threads: 1
    input_queue: q1
observability:
  debug: true
  metrics_enabled: false
")
file(GENERATE OUTPUT ${FP_CLI_DIR}/job.json CONTENT "\
{\"execution\": {\"mode\": \"EXECUTION_MODE_JOB\"},
 \"queues\": [{\"name\": \"q1\", \"capacity\": 8}],
 \"stages\": [
  {\"name\": \"src\", \"type\": \"noop_source\", \"plugin\": \"$<TARGET_FILE:stage_noop_source>\",
   \"threads\": 1, \"outputQueue\": \"q1\", \"config\": {\"maxMessages\": 2}},
  {\"name\": \"sink\", \"type\": \"stdout_sink\", \"plugin\": \"$<TARGET_FILE:stage_stdout_sink>\",
   \"threads\": 1, \"inputQueue\": \"q1\"}]}
")
file(GENERATE OUTPUT ${FP_CLI_DIR}/bad_field.yaml CONTENT "no_such_field: 1\n")
file(GENERATE OUTPUT ${FP_CLI_DIR}/bad_syntax.yaml CONTENT "queues: [unclosed\n")
file(GENERATE OUTPUT ${FP_CLI_DIR}/bad_field.json CONTENT "{\"no_such_field\": 1}\n")
file(GENERATE OUTPUT ${FP_CLI_DIR}/flow.txt CONTENT "not a flow\n")
# Valid syntax, invalid flow (duplicate stage names): Runtime::run throws.
file(GENERATE OUTPUT ${FP_CLI_DIR}/invalid_flow.yaml CONTENT "\
execution:
  mode: EXECUTION_MODE_JOB
queues:
  - name: q1
    capacity: 8
stages:
  - name: dup
    type: noop_source
    plugin: $<TARGET_FILE:stage_noop_source>
    threads: 1
    output_queue: q1
  - name: dup
    type: stdout_sink
    plugin: $<TARGET_FILE:stage_stdout_sink>
    threads: 1
    input_queue: q1
")

add_test(NAME flow_runtime_cli.job_yaml COMMAND flow_runtime ${FP_CLI_DIR}/job.yaml)
set_tests_properties(flow_runtime_cli.job_yaml PROPERTIES PASS_REGULAR_EXPRESSION "cli #2")
# The runtime's exception must become a logged error (and exit code 1), not
# std::terminate; only main's catch block prints "runtime failed:".
add_test(NAME flow_runtime_cli.invalid_flow_exits_cleanly COMMAND flow_runtime ${FP_CLI_DIR}/invalid_flow.yaml)
set_tests_properties(flow_runtime_cli.invalid_flow_exits_cleanly PROPERTIES
    PASS_REGULAR_EXPRESSION "runtime failed: .*dup")
add_test(NAME flow_runtime_cli.job_json COMMAND flow_runtime ${FP_CLI_DIR}/job.json)
set_tests_properties(flow_runtime_cli.job_json PROPERTIES PASS_REGULAR_EXPRESSION "noop_source #1")

# Each of these must exit non-zero.
foreach(case IN ITEMS
        "no_args"
        "unsupported_ext:${FP_CLI_DIR}/flow.txt"
        "missing_yaml:${FP_CLI_DIR}/missing.yaml"
        "missing_json:${FP_CLI_DIR}/missing.json"
        "bad_syntax_yaml:${FP_CLI_DIR}/bad_syntax.yaml"
        "bad_field_yaml:${FP_CLI_DIR}/bad_field.yaml"
        "bad_field_json:${FP_CLI_DIR}/bad_field.json")
    string(REPLACE ":" ";" parts "${case}")
    list(GET parts 0 name)
    list(LENGTH parts n)
    if(n GREATER 1)
        list(GET parts 1 arg)
        add_test(NAME flow_runtime_cli.${name} COMMAND flow_runtime ${arg})
    else()
        add_test(NAME flow_runtime_cli.${name} COMMAND flow_runtime)
    endif()
    set_tests_properties(flow_runtime_cli.${name} PROPERTIES WILL_FAIL TRUE)
endforeach()
