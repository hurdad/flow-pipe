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
| `FLOWPIPE_MAX_QUEUE_CAPACITY` | `16777216` | Maximum queue `capacity`. |
| `FLOWPIPE_ALLOW_ABSOLUTE_PLUGIN_PATHS` | allowed | Set to `0`/`false`/`no`/`off` to only load plugins from the plugin directory. Plugin names with `..` components are always rejected. |

A job flow exits 0 once every stage worker has finished and every queue has drained. A streaming flow runs until SIGINT/SIGTERM; if all its workers exit on their own first, the runtime logs an error and exits non-zero. A second SIGINT/SIGTERM during shutdown terminates the process immediately.
