# Tools

This directory contains helper tooling for development and CI.

## End-to-end k3s flow validation

Use [`e2e-k3s.sh`](./e2e-k3s.sh) to provision a local k3s-based Kubernetes cluster, build and load Flow Pipe images, install the Helm chart (observability disabled by default), and exercise flows end-to-end via the API using the `flow-pipe-cli` container image.

### Prerequisites
- Docker (with Buildx)
- Docker Compose
- `curl` and `tar` for automatic tool installation

The script will auto-install `kubectl` and Helm 3 into `./.bin` if they are missing. You can override the Helm version with `HELM_VERSION` (default: `v3.14.4`).

### Usage
The script accepts a few environment variables to customize the run:

- `IMAGE_NAMESPACE`: Registry/namespace for local images (default: `ghcr.io/${USER:-local}`)
- `IMAGE_TAG`: Tag applied to all locally built images (default: `local-<timestamp>`)
- `NAMESPACE`: Kubernetes namespace for the release and flows (default: `flow-pipe`)
- `K3S_IMAGE`: k3s image for the compose cluster (default: `rancher/k3s:v1.28.8-k3s1` pinned by digest, the same default as `k3s-compose.yaml`)
- `OBSERVABILITY_ENABLED`: Enables observability exports when set to `true` (default: `false`)
- `KEEP_CLUSTER`: If set, skips cluster teardown for inspection after the run
- `K3S_KUBECONFIG_DIR`: Directory for the compose-based kubeconfig (default: `${REPO_ROOT}/.k3s-kubeconfig`)
- `COMPOSE_PROJECT_NAME`: Overrides the compose project name (default: `flow-pipe`)
- `NO_CACHE`: If set, forces Docker buildx to ignore cached layers (`--no-cache`)

Run the end-to-end suite:

```bash
./tools/e2e-k3s.sh
```

### What the script does
1. Provisions a k3s cluster via Docker Compose and waits for nodes to become ready.
2. Builds the runtime image (`runtime` target) along with controller, API, and `flow-pipe-cli` images, tagging them with `IMAGE_NAMESPACE/flow-pipe-<component>:IMAGE_TAG` and importing them into the cluster runtime.
3. Installs the Helm chart from `deploy/helm/flow-pipe` with API key auth on, the built images, and the built runtime image as the controller's default runtime image (`controller.runtimePolicy.defaultImage`), with observability disabled by default (set `OBSERVABILITY_ENABLED=true` to enable exports), then waits for the control plane pods.
4. Generates sample streaming, DaemonSet and job flow specs (one of them without `kubernetes.image`, to exercise the default runtime image), exercises the schema registry, port-forwards the API service, and submits the flows via the `flow-pipe-cli` container so the controller creates the runtime workloads.
5. Waits for the controller-created runtimes to become ready/complete, asserts the runtimes emit expected payloads, checks update/rollback/stop, and appends the results plus Helm status/resources to the GitHub Actions step summary when available.
6. On failure, prints pod state, recent events and control-plane logs, then the failing command as the last line (CI publishes the tail of the output as an annotation).

### Outputs and cleanup
- Flow runtime logs are written to `stream.log` and `job.log` in the repository root.
- If `KEEP_CLUSTER` is **not** set, the script tears down the compose stack on exit.
