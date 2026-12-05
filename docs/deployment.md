# Deployment

This guide covers two common workflows:

- Running a flow locally (single machine, no Kubernetes).
- Deploying the control plane to Kubernetes and submitting flows to it.

## Running locally

Local execution uses the C++ runtime directly and is the fastest way to iterate on
flow definitions and stage plugins.

### 1) Build the runtime + CLI

From the repository root:

```bash
make configure
make runtime
make cli
```

The runtime binary will be under `cmake-build/runtime/flow_runtime`, and `flowctl`
will be built from the CLI module.

### 2) Install or point at stage plugins

The runtime loads plugins from `/opt/flow-pipe/plugins` by default. You can either:

- Install locally (requires write access to `/opt/flow-pipe`):

  ```bash
  sudo make install
  ```

- Or reference absolute plugin paths in your flow YAML via the `plugin` field.

### 3) Run a sample flow

```bash
./flowctl run flows/noop.yaml
```

If the runtime is not on your `PATH`, call it directly instead:

```bash
./cmake-build/runtime/flow_runtime flows/noop.yaml
```

## Running on Kubernetes

Kubernetes deployments use the Go API + controller to manage flows, with runtimes
created as Deployments or DaemonSets for streaming flows and Jobs for run-to-completion
flows.

### 1) Create a cluster

Use your preferred local cluster. Examples:

```bash
kind create cluster --name flow-pipe
```

### 2) Install the Helm chart

From the repository root:

```bash
helm upgrade --install flow-pipe deploy/helm/flow-pipe
```

This installs etcd, the API, and the controller into the `flow-pipe` namespace
(configurable via `values.yaml`).

### 3) Connect to the API

For local clusters, port-forward the API gRPC service:

```bash
kubectl port-forward svc/flow-pipe-api 9090:9090 -n flow-pipe
```

### 4) Submit a flow

```bash
./flowctl submit flows/noop.yaml --api localhost:9090
```

The controller will create the runtime Deployment/Job and mount the rendered
configuration via ConfigMap.

### Scheduled CronJobs

To run a job flow on a schedule, add `kubernetes_options.cron` with a cron
schedule. When `execution.mode` is `EXECUTION_MODE_JOB`, the controller will
create a Kubernetes CronJob instead of a one-off Job.

```yaml
name: nightly-batch
execution:
  mode: EXECUTION_MODE_JOB
kubernetes:
  image: ghcr.io/hurdad/flow-pipe-runtime:latest
kubernetes_options:
  cron:
    schedule: "0 2 * * *"
```

### Streaming as a DaemonSet

Streaming flows default to Deployments. To run one instance per node, set
`kubernetes_options.streaming_workload_kind` to `STREAMING_WORKLOAD_KIND_DAEMONSET`:

```yaml
name: edge-streaming
execution:
  mode: EXECUTION_MODE_STREAMING
kubernetes:
  image: ghcr.io/hurdad/flow-pipe-runtime:latest
kubernetes_options:
  streaming_workload_kind: STREAMING_WORKLOAD_KIND_DAEMONSET
```

### Etcd service exposure

The Helm chart (`deploy/helm/flow-pipe`) runs etcd without authentication or TLS,
so its Service is always `ClusterIP` and, with `networkPolicy.enabled=true` (the
default), only the API and controller pods may reach port 2379. Use
`networkPolicy.etcd.extraIngress` to admit anything else (for example Prometheus
when `etcd.monitor.enabled=true`).

## Resource management

Flows declare resource intent:

```yaml
resources:
  cpu:
    cores: 4
  memory:
    mb: 8192
