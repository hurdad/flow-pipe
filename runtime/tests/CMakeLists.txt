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
        ${GTEST_MAIN_TARGET}
)
gtest_discover_tests(stage_registry_test)

add_executable(stage_runner_test
    stage_runner_test.cc
)
target_link_libraries(stage_runner_test
    PRIVATE
        flowpipe_runtime
        ${GTEST_MAIN_TARGET}
)
gtest_discover_tests(stage_runner_test)

add_executable(queue_test
    queue_test.cc
)
target_link_libraries(queue_test
    PRIVATE
        flowpipe_runtime
        ${GTEST_MAIN_TARGET}
)
gtest_discover_tests(queue_test)


add_executable(payload_meta_test
    payload_meta_test.cc
)
target_link_libraries(payload_meta_test
    PRIVATE
        flowpipe_runtime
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
    FP_NO_ABI_PLUGIN="$<TARGET_FILE:flowpipe_test_plugin_noabi>"
    FP_GOOD_ABI_PLUGIN="$<TARGET_FILE:flowpipe_test_plugin_goodabi>"
    FP_BAD_ABI_PLUGIN="$<TARGET_FILE:flowpipe_test_plugin_badabi>"
)

# Minimal shared library without the plugin ABI, for the "invalid plugin" path.
add_library(flowpipe_proto_shared_probe SHARED non_plugin_library.cc)

# Plugins for the ABI handshake tests: no version symbol, the right
# version, a foreign version (see abi_test_plugin.cc).
foreach(mode_name IN ITEMS "0;noabi" "1;goodabi" "2;badabi")
    list(GET mode_name 0 mode)
    list(GET mode_name 1 name)
    add_library(flowpipe_test_plugin_${name} SHARED abi_test_plugin.cc)
    target_compile_definitions(flowpipe_test_plugin_${name} PRIVATE FP_TEST_ABI_MODE=${mode})
    target_include_directories(flowpipe_test_plugin_${name}
        PRIVATE ${CMAKE_CURRENT_SOURCE_DIR}/../include)
    set_target_properties(flowpipe_test_plugin_${name} PROPERTIES
        CXX_VISIBILITY_PRESET hidden
        VISIBILITY_INLINES_HIDDEN YES)
endforeach()

add_executable(util_test
    util_test.cc
)
target_compile_definitions(util_test PRIVATE ${FLOWPIPE_TEST_PLUGIN_DEFS})
target_link_libraries(util_test
    PRIVATE
        flowpipe_runtime
        yaml-cpp
        ${GTEST_MAIN_TARGET}
)
add_dependencies(util_test flowpipe_proto_shared_probe flowpipe_test_plugin_noabi
    flowpipe_test_plugin_goodabi flowpipe_test_plugin_badabi)
gtest_discover_tests(util_test)

add_executable(runtime_test
    runtime_test.cc
)
target_compile_definitions(runtime_test PRIVATE ${FLOWPIPE_TEST_PLUGIN_DEFS})
target_link_libraries(runtime_test
    PRIVATE
        flowpipe_runtime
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

# Endless flows for the shutdown tests (stopped with SIGTERM).
foreach(mode IN ITEMS JOB STREAMING)
    string(TOLOWER "${mode}" lower)
    file(GENERATE OUTPUT ${FP_CLI_DIR}/endless_${lower}.yaml CONTENT "\
execution:
  mode: EXECUTION_MODE_${mode}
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
      delay_ms: 2
  - name: sink
    type: stdout_sink
    plugin: $<TARGET_FILE:stage_stdout_sink>
    threads: 1
    input_queue: q1
")
endforeach()

# Hostile YAML: a non-scalar mapping key, nesting beyond the 256-level
# limit, and an alias bomb that would expand to gigabytes of JSON.
file(GENERATE OUTPUT ${FP_CLI_DIR}/complex_key.yaml CONTENT "? [a, b]\n: 1\n")
string(REPEAT "[" 300 fp_open)
string(REPEAT "]" 300 fp_close)
file(GENERATE OUTPUT ${FP_CLI_DIR}/deep.yaml CONTENT "queues: ${fp_open}${fp_close}\n")
set(fp_bomb "a: &a [lol, lol, lol, lol, lol, lol, lol, lol, lol]\n")
set(fp_prev a)
foreach(level IN ITEMS b c d e f g h i)
    set(fp_bomb "${fp_bomb}${level}: &${level} [*${fp_prev}, *${fp_prev}, *${fp_prev}, *${fp_prev}, *${fp_prev}, *${fp_prev}, *${fp_prev}, *${fp_prev}, *${fp_prev}]\n")
    set(fp_prev ${level})
endforeach()
file(GENERATE OUTPUT ${FP_CLI_DIR}/alias_bomb.yaml CONTENT "${fp_bomb}")

set(FP_CLI_EXPECT sh ${CMAKE_CURRENT_SOURCE_DIR}/cli_expect.sh)

add_test(NAME flow_runtime_cli.yaml_complex_key
    COMMAND ${FP_CLI_EXPECT} 1 "is not a scalar" -- $<TARGET_FILE:flow_runtime> ${FP_CLI_DIR}/complex_key.yaml)
add_test(NAME flow_runtime_cli.yaml_too_deep
    COMMAND ${FP_CLI_EXPECT} 1 "nests deeper than 256" -- $<TARGET_FILE:flow_runtime> ${FP_CLI_DIR}/deep.yaml)
add_test(NAME flow_runtime_cli.yaml_alias_bomb
    COMMAND ${FP_CLI_EXPECT} 1 "bytes of JSON" -- $<TARGET_FILE:flow_runtime> ${FP_CLI_DIR}/alias_bomb.yaml)
set_tests_properties(flow_runtime_cli.yaml_alias_bomb PROPERTIES TIMEOUT 300)

# SIGTERM: a job cut short exits 143 (128 + SIGTERM); a streaming flow
# drains and exits 0.
add_test(NAME flow_runtime_cli.job_sigterm_exits_143
    COMMAND ${FP_CLI_EXPECT} 143 "output may be incomplete" --signal TERM 2 --
        $<TARGET_FILE:flow_runtime> ${FP_CLI_DIR}/endless_job.yaml)
add_test(NAME flow_runtime_cli.streaming_sigterm_exits_0
    COMMAND ${FP_CLI_EXPECT} 0 "draining queued records" --signal TERM 2 --
        $<TARGET_FILE:flow_runtime> ${FP_CLI_DIR}/endless_streaming.yaml)

# stdout closed before the runtime writes to it: with SIGPIPE ignored the
# sink gets EPIPE and the job still exits 0 (instead of dying of SIGPIPE).
add_test(NAME flow_runtime_cli.closed_stdout_is_not_fatal
    COMMAND sh -c "(sleep 1; \"$0\" \"$1\"; echo \"flow_runtime rc=$?\" >&2) | true"
        $<TARGET_FILE:flow_runtime> ${FP_CLI_DIR}/job.yaml)
set_tests_properties(flow_runtime_cli.closed_stdout_is_not_fatal PROPERTIES
    PASS_REGULAR_EXPRESSION "flow_runtime rc=0")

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
