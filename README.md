# flow-pipe

[![CI](https://github.com/hurdad/flow-pipe/actions/workflows/ci.yml/badge.svg?branch=main)](https://github.com/hurdad/flow-pipe/actions/workflows/ci.yml)
[![codecov](https://codecov.io/gh/hurdad/flow-pipe/branch/main/graph/badge.svg)](https://codecov.io/gh/hurdad/flow-pipe)

**flow-pipe** is a Kubernetes-native pipeline runtime for **streaming** and **run-to-completion** data flows. It combines a high-performance **C++ data plane** with a **Go-based control plane** that deploys and manages flows declaratively on Kubernetes.

flow-pipe is designed to be simple, predictable, and operationally boring.

---

## Why flow-pipe?

Most data platforms end up maintaining:
- long-running ingestion services
- ad-hoc batch jobs for backfills
- custom glue code between queues, files, and sinks

flow-pipe standardizes this pattern around a single abstraction:

> **A pipe that moves data through stages.**

A pipe can:
- run forever (streaming)
- or run to completion (job)
- without changing the pipeline model

---

## Core Concepts

- **Flow** – Declarative pipeline definition
- **Stage** – Unit of work (source, transform, sink, or side-effect)
- **Queue** – Bounded in-memory channel between stages
- **Runtime** – Stateless C++ process that executes a flow
- **Controller** – Kubernetes reconciler that deploys flows
- **Flow API** – Control-plane API (gRPC + REST) for managing versioned flow specs
- **Schema Registry** – Versioned queue schemas, served by the Flow API

---

## Execution Models

flow-pipe supports two execution modes:

| Mode | Kubernetes Resource | Behavior |
|----|----------------------|---------|
| Streaming | Deployment (default) or DaemonSet | Long-running, continuously processing |
| Job | Job (or CronJob) | Run once, drain, and exit |

The pipeline definition is identical in both cases; only the lifecycle differs.

Delivery is **at most once**: queues are in memory, a stopping runtime drains
in-flight data for up to `FLOWPIPE_DRAIN_TIMEOUT_MS` (default 10s) and
anything still in flight after that, or on a crash, is lost. See
[Delivery semantics](docs/concepts.md#delivery-semantics).

---

## Schema Registry

The Flow API also serves a schema registry for versioned queue schemas (same
pods, ports and etcd; there is no separate registry service). Each
`CreateSchema` adds an immutable version; REST endpoints include
`POST /v1/schemas`, `GET /v1/schemas/{schema_id}/versions/{version}` and
`GET /v1/schemas/{schema_id}/versions`. Queue specs reference a schema via
`QueueSchema.schema_id` and `QueueSchema.version`; the runtime tags and checks
payloads by `schema_id` but does not fetch schema bodies (see
[Core Concepts](docs/concepts.md#schema-registry)).

---

## Example Flow

```yaml
name: trade-ingest
execution:
  mode: EXECUTION_MODE_STREAMING

stages:
  - name: sqs_listener
    type: sqs_listener
    threads: 2
    output_queue: objects

  - name: parser
    type: csv_parser
    threads: 4
    input_queue: objects
    output_queue: trades

  - name: writer
    type: db_writer
    threads: 2
    input_queue: trades

queues:
  - name: objects
    capacity: 1024

  - name: trades
    capacity: 65536
```

```mermaid
flowchart LR
  Spout[Spout: sqs_listener] -->|objects queue| Transform[Transform: csv_parser]
  Transform -->|trades queue| Sink[Sink: db_writer]
```

---

## Architecture Overview (Kubernetes)

```
User / CI / Git
      |
      v
+-------------------------------+
| Flow API (+ schema registry)  |  (Go Deployment + Service)
| - etcd-backed storage         |
| - validate flow spec          |
| - version flows and schemas   |
+-------------------------------+
      |
      v
Flow spec (stored in etcd via Flow API)
      |
      v
+-------------------------------+
| Flow Controller               |  (Go Deployment)
| - reconcile flow specs        |
| - render Kubernetes resources |
+-------------------------------+
      |
      v
Kubernetes API Server
      |
      v
Kubernetes Resources (per flow)
  - Deployment / DaemonSet / Job / CronJob (runtime pods)
  - ConfigMap (rendered flow spec)
      |
      v
Runtime Pods (C++ data plane)
  - build DAG
  - run queues + stages
```

The runtime is **Kubernetes-agnostic**; Kubernetes provides lifecycle, scheduling, and configuration.

Trust model: holders of an API key can run arbitrary images and plugins in
the runtime namespace (within `controller.runtimePolicy`), so treat them as
operators of that namespace; stage plugins run in-process and are fully
trusted. Details in [docs/deployment.md](docs/deployment.md#trust-model).

---

## Design Principles

- Declarative configuration
- Restart-on-change (no hot reload)
- Idempotent reconciliation
- Stateless runtimes
- Clear control plane / data plane separation
- Kubernetes-native lifecycle management

---

## What flow-pipe Is Not

- Not a workflow engine
- Not a general stream processor
- Not a scheduler
- Not an ETL UI

flow-pipe does **not** provide:
- DAG execution semantics
- step retries or branching
- windows or watermarks
- exactly-once guarantees

These exclusions are deliberate.

---

## Repository Layout

```
flow-pipe/
├── api/           # Go control-plane API (gRPC + HTTP)
├── cli/           # flowctl CLI module
├── controller/    # Go Kubernetes controller
├── deploy/        # Helm chart + Argo CD manifests
├── docs/          # Design documentation
├── flows/         # Example flow definitions (YAML/JSON)
├── gen/           # Generated protobuf code
├── pkg/           # Shared Go helpers used by CLI/API/controller
├── proto/         # Protobuf schemas
├── runtime/       # C++ data plane and runtime executable
├── stages/        # Built-in example stage plugins
├── third_party/   # External dependencies vendored for C++ builds
├── tools/         # Build helpers and scripts
```

---

## Building

The repository includes a top-level `Makefile` that wires together CMake and Go builds:

```bash
# Generate protobufs and build all components
make all

# Build just the C++ runtime
make runtime

# Build Go components individually
make api
make controller
make cli        # writes cmake-build/bin/flowctl
```

`make all` runs `git submodule update --init --recursive` for you. If you want to build the runtime with OpenTelemetry enabled, install the system `opentelemetry-cpp-dev` package and configure CMake manually with `-DFLOWPIPE_ENABLE_OTEL=ON` (see `runtime/README.md` for details).

The runtime builds as C++20. `make configure` sets the install prefix to `/opt/flow-pipe` (as in the Docker images), where the runtime looks for stage plugins by default; `make install PREFIX=<dir>` installs elsewhere (then set `FLOW_PIPE_PLUGIN_PATH=<dir>/plugins`). See [docs/quickstart.md](docs/quickstart.md).

---

## Examples and Assets

- Sample flow definitions live in [`flows/`](flows/README.md).
- Example stage plugins live in [`stages/`](stages/).
- Example custom stage repo: https://github.com/hurdad/flow-pipe-stage-example (walkthrough for building your own stage).
- Docker images for the runtime and SDK are documented in [`runtime/docker/README.md`](runtime/docker/README.md).

---

## Tools and End-to-End Testing

The [`tools/`](tools/README.md) directory contains helper scripts for local development:

- `e2e-k3s.sh` provisions a local k3s-based environment via Docker Compose, builds runtime/controller/API/CLI images, installs the Helm chart with observability disabled by default, and deploys sample flows through the API to validate controller-driven reconciliation.
- `gen_go_protos.sh` regenerates Go protobufs used by the API, controller, and CLI.

See [`tools/README.md`](tools/README.md) for prerequisites, environment variables, and expected outputs when running the end-to-end helper.

These assets are intended as reference implementations for building and running your own pipelines.
