# flow-pipe Runtime

The **runtime** is the high-performance C++ data plane that executes flow stages. It focuses on predictable throughput and low-latency queueing while remaining stateless and easy to scale.

## Responsibilities
- Load compiled flow graphs and run stages (sources, transforms, sinks).
- Manage bounded in-memory queues between stages.
- Emit metrics and traces for observability without storing user data.

## Layout
- `cmd/` – Runtime entrypoints and launch wrappers.
- `src/` – Core execution engine, schedulers, and stage implementations.
- `include/` – Public headers shared across runtime components.
- `docker/` – Container build context for distributing the runtime image.
- `CMakeLists.txt` – Build definition used by the top-level `make` targets.

## Building
Use the top-level make targets (they run CMake/Ninja under the hood):

```bash
make configure   # one-time CMake configure (creates build directory)
make runtime     # build the runtime binaries
make install     # optional: install runtime artifacts
```

All build artifacts are produced under the top-level `cmake-build/` directory created by `make configure`.

### Optional: OpenTelemetry support

To compile with OpenTelemetry exporters, install the system opentelemetry-cpp package (found with `find_package(opentelemetry-cpp CONFIG)`) and configure CMake with `FLOWPIPE_ENABLE_OTEL=ON`. On Ubuntu 26.04:

```bash
sudo apt-get install opentelemetry-cpp-dev
cmake -S . -B cmake-build -DFLOWPIPE_ENABLE_OTEL=ON
cmake --build cmake-build --target flow_runtime
```

This replaces `make configure` for that build configuration.

## Flow validation and limits

Before loading any plugin, `flow_runtime` rejects a flow with duplicate stage names, a stage that references an unknown queue or reads and writes the same queue, a queue that has producers but no consumer (or the reverse), or a cycle between queues.

| Environment variable | Default | Effect |
| --- | --- | --- |
| `FLOWPIPE_MAX_STAGE_THREADS` | `1024` | Maximum `threads` per stage. |
| `FLOWPIPE_MAX_TOTAL_THREADS` | `4096` | Maximum sum of `threads` over all stages. |
| `FLOWPIPE_MAX_QUEUE_CAPACITY` | `16777216` | Maximum queue `capacity`. |
| `FLOWPIPE_DRAIN_TIMEOUT_MS` | `10000` | How long the first SIGINT/SIGTERM waits for queued records to drain (see below); `0` stops immediately. |
| `FLOW_PIPE_PLUGIN_PATH` | `<install prefix>/plugins` | Directory relative plugin names (and the default `libstage_<type>.so`) are loaded from. The compiled-in default is `/opt/flow-pipe/plugins` in the runtime image; override it at build time with `-DFLOWPIPE_DEFAULT_PLUGIN_DIR=...`. |
| `FLOWPIPE_ALLOW_ABSOLUTE_PLUGIN_PATHS` | allowed | Set to `0`/`false`/`no`/`off` to only load plugins from the plugin directory. |

The numeric variables accept plain decimal digits only (no sign, spaces or suffix); any other value is ignored with a warning and the default applies.

Plugin names with `..` components are always rejected. A relative name is resolved under the plugin directory with every symlink followed (`realpath`), and the result must still be inside the (resolved) plugin directory, so a symlink cannot point a plugin name elsewhere.

YAML flow files are converted to JSON before protobuf parsing. Mapping keys must be scalars, nesting is limited to 256 levels and the converted document to 64 MiB, so an alias bomb or a self-referencing anchor fails with an error instead of exhausting memory.

## Exit codes and shutdown

| Situation | Exit code |
| --- | --- |
| Job: every stage finished, all queues drained | `0` |
| Streaming flow stopped by SIGINT/SIGTERM | `0` |
| Job stopped by a signal before all of its stages finished | `128 + signo` (`143` SIGTERM, `130` SIGINT); the output may be incomplete |
| A stage threw, a job dropped records for a schema mismatch, a streaming flow whose workers all exited on their own, or an invalid flow | `1` |

The first SIGINT/SIGTERM starts a **graceful drain**: the sources are stopped (each finishes the `produce()` call in progress and exits), their output queues are closed once their last producer has exited, and transforms and sinks keep processing what is already queued until they see end-of-stream. When every worker has exited the runtime shuts down; if workers are still running after `FLOWPIPE_DRAIN_TIMEOUT_MS`, the remaining ones are stopped at once and whatever is still queued is discarded. A second SIGINT/SIGTERM terminates the process immediately. In Kubernetes the controller gives runtime pods a 30 s `terminationGracePeriodSeconds`, which leaves room for the 10 s default drain.

**Delivery is at-most-once.** Queues are in memory and sources have no acknowledgement mechanism: records still queued or in flight when the drain deadline passes, the record a source was blocked handing to a full queue when it was stopped, and everything in the process when it is killed (second signal, SIGKILL, OOM, node loss) are lost and are not replayed.

Records whose `schema_id` does not match their queue's schema are dropped and counted per stage (and in the `flowpipe.stage.errors` metric). A job that dropped any record logs a per-stage summary and exits `1`; a streaming flow logs a warning with the counts at most every 10 s.

`Runtime::run()` handles signals process-wide, so only one flow can run per process at a time; a concurrent second `run()` throws.

## Real-time priority

`realtime_priority` asks for `SCHED_FIFO` on the stage's worker threads, which needs `CAP_SYS_NICE` (or an `RLIMIT_RTPRIO` allowance). The restricted pod `securityContext` the controller applies to runtime pods drops all capabilities, so in Kubernetes the request fails: the runtime logs a warning per worker and keeps the threads at normal priority. Only run with real-time priority where the container is granted `CAP_SYS_NICE` deliberately. CPU pinning (`kubernetes.cpu_pinning`) needs no capability.

## Writing stage plugins

A plugin is a shared library exporting three `extern "C"` functions: `flowpipe_create_stage()`, `flowpipe_destroy_stage(IStage*)` and `flowpipe_stage_abi_version()`. Define the last one with the macro from `flowpipe/plugin.h`, once per plugin:

```cpp
#include "flowpipe/plugin.h"

FLOWPIPE_DECLARE_STAGE_ABI();

extern "C" {
FLOWPIPE_PLUGIN_API flowpipe::IStage* flowpipe_create_stage() { return new MyStage(); }
FLOWPIPE_PLUGIN_API void flowpipe_destroy_stage(flowpipe::IStage* s) { delete s; }
}
```

The runtime refuses to load a plugin that does not export `flowpipe_stage_abi_version()` or reports a version other than its own `FLOWPIPE_STAGE_ABI_VERSION` (currently `1`), naming both versions in the error.

The ABI check only covers flow-pipe's own headers. Stages exchange C++ objects (`std::string`, `std::shared_ptr`, `google::protobuf::Struct`, vtables) with the runtime, so a plugin must be built with the **same compiler, C++ standard library (libstdc++) and protobuf version as the runtime**. Build plugins in the SDK image (the `dev` target of `runtime/docker/Dockerfile`) or the same distribution release and packages the runtime image uses. Build them with hidden visibility (`CXX_VISIBILITY_PRESET hidden`), as the in-tree stages do; `FLOWPIPE_PLUGIN_API` keeps the entry points exported.
