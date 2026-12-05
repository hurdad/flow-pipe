# Flows

This directory contains **flow definitions** for **flow-pipe**.

Flows are written in **YAML** (or JSON) and describe:
- queues
- stages
- wiring between stages

There is **no code** in this directory.

---

## Running a Flow

### Local binary

From the project root (after `make configure`, `make runtime` and installing
the plugins with `sudo cmake --install cmake-build`):

```bash
/opt/flow-pipe/bin/flow_runtime flows/noop.yaml
```

The runtime loads stage plugins from `FLOW_PIPE_PLUGIN_PATH` (default
`/opt/flow-pipe/plugins`). With another install prefix
(`make install PREFIX=<dir>`), set `FLOW_PIPE_PLUGIN_PATH=<dir>/plugins`.

### Docker runtime image

Prebuilt runtime images live in [`runtime/docker`](../runtime/docker/README.md) and expose `flow_runtime` as the container entrypoint. Tags are `<branch>-ubuntu26.04` (e.g. `main-ubuntu26.04`) and, for releases, `X.Y.Z-ubuntu26.04`; there is no `latest`. To run a flow without installing the binary locally:

```bash
IMAGE=ghcr.io/hurdad/flow-pipe-runtime:main-ubuntu26.04

# Mount the sample flows read-only
docker run --rm -v "$(pwd)/flows:/flows:ro" "${IMAGE}" /flows/noop.yaml
```

The runtime image bundles the built-in stage plugins under `/opt/flow-pipe/plugins` and only loads plugins from that directory (`FLOWPIPE_ALLOW_ABSOLUTE_PLUGIN_PATHS=0`). To use custom plugins, mount a directory and point `FLOW_PIPE_PLUGIN_PATH` at it (it then replaces the built-in plugins, so include any you still need), or build an image `FROM` the `flow-pipe-base` image that adds them to `/opt/flow-pipe/plugins`:

```bash
docker run --rm \
  -v "$(pwd)/flows:/flows:ro" \
  -v "$(pwd)/my-plugins:/plugins:ro" \
  -e FLOW_PIPE_PLUGIN_PATH=/plugins \
  "${IMAGE}" /flows/simple.pipeline.yaml
```

### On Kubernetes

Submit through the API (see [docs/quickstart.md](../docs/quickstart.md)). Flows without `kubernetes.image` (`noop.yaml`, `simple.pipeline.yaml`, ...) run the controller's default runtime image (Helm `controller.runtimePolicy.defaultImage`); the `*.k3s.yaml` variants pin `ghcr.io/hurdad/flow-pipe-runtime:main-ubuntu26.04` explicitly.

---

## Plugin Requirements

Each stage in a flow references a **stage type**:

```yaml
type: noop_source
```

At runtime, this maps to a shared library:

```
libstage_noop_source.so
```

The following plugins are expected for the flows in this directory:

| Stage type | Plugin file |
|----------|-------------|
| `noop_source` | `libstage_noop_source.so` |
| `noop_transform` | `libstage_noop_transform.so` |
| `stdout_sink` | `libstage_stdout_sink.so` |

---

## Flow Structure

All flows follow the same structure:

```yaml
queues:
  - name: q1
    capacity: 128

stages:
  - name: src
    type: noop_source
    threads: 1
    output_queue: q1

  - name: sink
    type: stdout_sink
    threads: 1
    input_queue: q1
```

### Queues

Queues define bounded, in-memory channels between stages.

- `name` must be unique
- `capacity` controls backpressure

### Stages

Stages describe how data flows through the pipeline.

Common fields:
- `name` – unique stage identifier
- `type` – stage implementation (plugin)
- `threads` – number of worker threads

Optional fields:
- `input_queue`
- `output_queue`
- `config`
- `plugin`

---

## Available Flows

| File | Description |
|----|------------|
| `noop.yaml` | Minimal source → sink pipeline |
| `noop.json` | JSON form of the minimal source → sink pipeline |
| `noop.observability.yaml` | No-op pipeline with observability enabled |
| `noop.k3s.yaml` | No-op pipeline tailored for k3s defaults |
| `noop.observability.k3s.yaml` | No-op pipeline for k3s with observability enabled |
| `simple.pipeline.yaml` | Source → transform → sink |
| `simple.pipeline.observability.k3s.yaml` | Job-mode simple pipeline for k3s with observability enabled |
| `fanout.yaml` | Competing-consumer/load-balanced topology (not broadcast fan-out) |
| `schema.registry.yaml` | Source → transform → sink with queue schema references (schemas live in the Flow API's registry) |

---

## Notes

- Stage plugins are loaded **once per stage type**
- Each stage definition creates a new stage instance
- Stages may run with multiple threads
- YAML is converted to an internal protobuf representation at startup
- A single queue with multiple consumers is **load-balanced**: each record is consumed by one downstream consumer, not duplicated to all consumers

---

## Troubleshooting

### Plugin not found

If you see:

```
dlopen failed: libstage_xxx.so: cannot open shared object file
```

Ensure the plugin exists in `FLOW_PIPE_PLUGIN_PATH` (default `/opt/flow-pipe/plugins`) and has the correct name. In the runtime image absolute `plugin` paths are refused (`FLOWPIPE_ALLOW_ABSOLUTE_PLUGIN_PATHS=0`).

### Invalid wiring

If a stage has incompatible inputs or outputs, the runtime will fail to start. Verify queues, inputs, and outputs line up between stages.
