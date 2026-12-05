# Quick Start

This quick start walks through building flow-pipe, running a local flow, and
(optionally) deploying the control plane on Kubernetes.

## Prerequisites

- Go (the version in `go.mod`) and a C++ toolchain: CMake, Ninja or Make and a
  C++20 compiler, plus the runtime's system libraries (yaml-cpp, protobuf,
  gRPC, spdlog, libcurl, jemalloc; see `runtime/docker/Dockerfile` for the
  Ubuntu package list).
- Docker (for container-based builds or local clusters).
- `kubectl` and Helm 3 if you plan to deploy to Kubernetes.

## 1) Build the runtime + CLI

From the repository root:

```bash
make configure          # CMake build dir cmake-build/, install prefix /opt/flow-pipe
make runtime            # cmake-build/runtime/flow_runtime + stage plugins
make cli                # cmake-build/bin/flowctl
```

Install the runtime and the built-in stage plugins (`libstage_*.so`) under
`/opt/flow-pipe`, where the runtime looks for plugins by default:

```bash
sudo cmake --install cmake-build
export PATH=/opt/flow-pipe/bin:$PATH
```

To install elsewhere, use `make install PREFIX=$HOME/.local/flow-pipe` and
point the runtime at the plugins with
`export FLOW_PIPE_PLUGIN_PATH=$HOME/.local/flow-pipe/plugins`.

## 2) Run a local flow

`flowctl run` validates the spec and runs `flow_runtime` from your `PATH`:

```bash
./cmake-build/bin/flowctl run flows/noop.yaml
```

or call the runtime directly:

```bash
flow_runtime flows/noop.yaml
```

`flows/noop.yaml` streams forever; stop it with Ctrl-C (the runtime drains
in-flight messages for up to `FLOWPIPE_DRAIN_TIMEOUT_MS`, default 10000).

## 3) (Optional) Deploy to Kubernetes

Create a local cluster (example uses kind):

```bash
kind create cluster --name flow-pipe
```

Install the Helm chart. It creates the `flow-pipe` namespace itself
(`namespace.create=true`), so do not pass `--create-namespace`:

```bash
helm upgrade --install flow-pipe deploy/helm/flow-pipe
kubectl -n flow-pipe rollout status deployment/flow-pipe-controller
kubectl -n flow-pipe rollout status deployment/flow-pipe-api
```

The chart deploys the `main` images (`api.image.tag`, `controller.image.tag`)
and tells the controller to run flows that set no `kubernetes.image` on
`ghcr.io/hurdad/flow-pipe-runtime:main-ubuntu26.04`
(`controller.runtimePolicy.defaultImage`).

Port-forward the API's gRPC port (leave it running in another terminal):

```bash
kubectl -n flow-pipe port-forward svc/flow-pipe-api 9090:9090
```

If you enabled API key auth (`api.auth.enabled=true`, see
[Deployment](deployment.md#api-authentication)), export the key first:

```bash
export FLOW_API_KEY="$(kubectl -n flow-pipe get secret flow-pipe-api-auth \
  -o jsonpath='{.data.api-key}' | base64 -d | cut -d, -f1)"
```

Submit a flow and watch it come up:

```bash
./cmake-build/bin/flowctl submit flows/noop.yaml --api localhost:9090
./cmake-build/bin/flowctl status noop --api localhost:9090
kubectl -n flow-pipe logs -f -l flowpipe.io/flow-name=noop
```

Remove it again:

```bash
./cmake-build/bin/flowctl stop noop --api localhost:9090
```

## Next steps

- Read about the pipeline model in [Core Concepts](concepts.md).
- Explore deployment details in [Deployment](deployment.md).
- Browse example flow specs under [`flows/`](../flows/README.md).
