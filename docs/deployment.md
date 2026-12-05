# Deployment

This guide covers two common workflows:

- Running a flow locally (single machine, no Kubernetes).
- Deploying the control plane to Kubernetes and submitting flows to it.

Chart values are summarised in [`deploy/README.md`](../deploy/README.md) and
documented inline in `deploy/helm/flow-pipe/values.yaml`.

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

The runtime binary is `cmake-build/runtime/flow_runtime` and `flowctl` is
`cmake-build/bin/flowctl`.

### 2) Install or point at stage plugins

A stage's `type` (or its optional `plugin` field) names a plugin that the
runtime resolves inside its plugin directory: `FLOW_PIPE_PLUGIN_PATH`,
default `/opt/flow-pipe/plugins`. Either:

- Install there (the default `make configure` prefix is `/opt/flow-pipe`):

  ```bash
  sudo cmake --install cmake-build
  export PATH=/opt/flow-pipe/bin:$PATH
  ```

- Or install under another prefix and point the runtime at it:

  ```bash
  make install PREFIX=$HOME/.local/flow-pipe
  export PATH=$HOME/.local/flow-pipe/bin:$PATH
  export FLOW_PIPE_PLUGIN_PATH=$HOME/.local/flow-pipe/plugins
  ```

Locally, `plugin` may also be an absolute path to a freshly built `.so`. The
runtime image sets `FLOWPIPE_ALLOW_ABSOLUTE_PLUGIN_PATHS=0` (and the
controller sets it on every runtime pod), so on Kubernetes plugins must live
in the image's plugin directory.

### 3) Run a sample flow

```bash
./cmake-build/bin/flowctl run flows/noop.yaml   # runs flow_runtime from PATH
flow_runtime flows/noop.yaml                    # or directly
```

## Running on Kubernetes

Kubernetes deployments use the Go API + controller to manage flows, with runtimes
created as Deployments or DaemonSets for streaming flows and Jobs (or
CronJobs) for run-to-completion flows.

### 1) Create a cluster

Use your preferred local cluster. Examples:

```bash
kind create cluster --name flow-pipe
```

### 2) Install the Helm chart

From the repository root:

```bash
helm upgrade --install flow-pipe deploy/helm/flow-pipe
kubectl -n flow-pipe rollout status deployment/flow-pipe-controller
kubectl -n flow-pipe rollout status deployment/flow-pipe-api
```

This installs etcd, the API, and the controller into the `flow-pipe` namespace,
which the chart creates (`namespace.create=true`, `namespace.name`); do not
add `--create-namespace` (Helm then fails with `namespaces "flow-pipe" already
exists`). The Helm release record lives in your current namespace. To keep the
release in `flow-pipe` too, let Helm create the namespace instead:
`helm upgrade --install flow-pipe deploy/helm/flow-pipe -n flow-pipe --create-namespace --set namespace.create=false`.

Images: `api.image.tag` and `controller.image.tag` default to `main`, the
main-branch build, because no release images exist yet. Flows that set no
`kubernetes.image` run `controller.runtimePolicy.defaultImage`
(`ghcr.io/hurdad/flow-pipe-runtime:main-ubuntu26.04`). Runtime images are
tagged `<branch>-ubuntu26.04` and, for a release, `X.Y.Z-ubuntu26.04`; there
is no `latest`. See [Releases](#releases) for pinning a release.

### 3) Connect to the API

For local clusters, port-forward the API gRPC port (keep it running):

```bash
kubectl -n flow-pipe port-forward svc/flow-pipe-api 9090:9090
```

The HTTP/REST gateway is on 8080 (`svc/flow-pipe-api 8080:8080`), e.g.
`curl localhost:8080/v1/flows`.

With API key auth enabled, export the key for `flowctl` (it reads
`FLOW_API_KEY`, or pass `--api-key` / `--api-key-file`); REST clients send it
as `Authorization: Bearer <key>`. `FLOW_API_ADDR` sets flowctl's default
`--api`:

```bash
export FLOW_API_KEY="$(kubectl -n flow-pipe get secret flow-pipe-api-auth \
  -o jsonpath='{.data.api-key}' | base64 -d | cut -d, -f1)"
```

### 4) Submit a flow

```bash
./cmake-build/bin/flowctl submit flows/noop.yaml --api localhost:9090
./cmake-build/bin/flowctl status noop --api localhost:9090
kubectl -n flow-pipe get deploy,pods -l flowpipe.io/flow-name=noop
```

The controller creates the runtime Deployment/Job (in `runtime.namespace`,
default the control-plane namespace) and mounts the rendered flow spec from
a ConfigMap. `flowctl stop noop` deletes the flow and its workload.

### Scheduled CronJobs

To run a job flow on a schedule, add `kubernetes_options.cron` with a cron
schedule. When `execution.mode` is `EXECUTION_MODE_JOB`, the controller will
create a Kubernetes CronJob instead of a one-off Job.

```yaml
name: nightly-batch
execution:
  mode: EXECUTION_MODE_JOB
kubernetes:
  image: ghcr.io/hurdad/flow-pipe-runtime:main-ubuntu26.04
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
kubernetes_options:
  streaming_workload_kind: STREAMING_WORKLOAD_KIND_DAEMONSET
```

## Resource management

Flows declare resource intent under `kubernetes.resources`:

```yaml
kubernetes:
  resources:
    cpu_cores: 4        # container CPU request (no CPU limit)
    memory_mb: 8192     # container memory request and limit
    profile: large      # annotation flowpipe.io/resource-profile on the pods
  replicas: 2           # Deployment streaming flows only; independent copies
```

`replicas` runs independent copies of the whole flow (queues are in-process);
see [Delivery semantics](concepts.md#delivery-semantics).

## API authentication

Enable API key auth with a Secret you create yourself, so the key never lands
in Helm values:

```bash
kubectl -n flow-pipe create secret generic flow-pipe-api-auth \
  --from-literal=api-key="$(openssl rand -hex 32)"
helm upgrade --install flow-pipe deploy/helm/flow-pipe \
  --set api.auth.enabled=true --set api.auth.existingSecret=flow-pipe-api-auth
```

The Secret value may hold several keys (comma-separated, or one per line
with `#` comments); every key in it is accepted. To rotate: set it to
`new,old`, move clients to `new`, then set it to `new`. By default
(`api.auth.mountAsFile=true`) the Secret key is mounted as a file and passed
as `FLOW_API_KEY_FILE`; with `mountAsFile=false` it is passed as the env var
`FLOW_API_KEY` (comma-separated only). Restart the API after changing the
Secret (`kubectl -n flow-pipe rollout restart deployment/flow-pipe-api`)
unless you have confirmed your API version re-reads the file.

The health endpoints (`/healthz`, `/readyz`, gRPC `grpc.health.v1`) are
unauthenticated.

## Trust model

- **API key holders ≈ operators of the runtime namespace.** A flow spec
  chooses what runs in the runtime pods it creates (image, stage plugins and
  their config, env, labels, resources). `controller.runtimePolicy` bounds it: allowed image prefixes, service
  accounts, image pull secrets and runtime classes; reserved labels
  (`app`, `flowpipe.io/*`, `app.kubernetes.io/*`, plus `reservedLabelKeys`)
  and denied env prefixes (`deniedEnvPrefixes`) are dropped. Give the key
  only to people you would let create pods in that namespace, and keep
  runtime pods in their own namespace (`runtime.namespace`) with Pod Security
  `restricted` (`runtime.createNamespace=true`).
- **Plugin authors are fully trusted.** A stage plugin is a shared library
  loaded into the runtime process: it can do anything the pod can. Only
  ship plugins you trust in runtime images, and keep `allowedImagePrefixes`
  limited to registries you control.
- etcd holds all flow specs and schemas without auth or TLS; only the API,
  controller and backup pods may reach it (NetworkPolicy, below).

## Health probes

| Component | Liveness | Readiness | Values |
|-----------|----------|-----------|--------|
| API | `GET /healthz` on the http port (HTTPS with `api.tls.enabled`) | `GET /readyz` (etcd reachable), or gRPC `grpc.health.v1` on the grpc port with `api.probes.grpc.enabled` (no TLS only) | `api.probes` |
| Controller | `GET /healthz` on port 8081 (`health`) | `GET /readyz` | `controller.probes`, `controller.healthPort` |
| etcd (single node) | `GET /livez` on 2379 (+ startup probe) | `GET /readyz` | `etcd.probes` |
| etcd (HA) | TCP 2379 | TCP 2379 | `etcd.probes` |

HA etcd members serve HTTP only once the cluster has quorum and the
StatefulSet starts members one at a time, so HTTP probes there would block
the first install and restart members during a quorum loss. Set
`<component>.probes.enabled=false` to drop a component's probes.

## Etcd

### Service exposure

The Helm chart runs etcd without authentication or TLS, so its Service is
always `ClusterIP` and, with `networkPolicy.enabled=true` (the default), only
the API, controller and etcd backup pods of the release may reach port 2379.
Pods are matched on `app.kubernetes.io/{name,instance,component}` labels,
which the controller refuses from flow specs, so a runtime pod cannot pose as
the API. Use `networkPolicy.etcd.extraIngress` to admit anything else (for
example Prometheus when `etcd.monitor.enabled=true`).

### Compaction and quota

etcd keeps every revision of every key until it is compacted. The chart runs
it with `--auto-compaction-mode=periodic --auto-compaction-retention=1h`
(`etcd.autoCompaction`) and `--quota-backend-bytes=2147483648`
(`etcd.quotaBackendBytes`, keep it below `etcd.storage.size`). If the quota
is still reached, etcd raises a NOSPACE alarm and rejects writes; compaction
alone does not shrink the file, so defragment and clear the alarm:

```bash
kubectl -n flow-pipe exec deploy/flow-pipe-etcd -- etcdctl defrag
kubectl -n flow-pipe exec deploy/flow-pipe-etcd -- etcdctl alarm disarm
```

The data PVC (`flow-pipe-etcd-data`) is annotated
`helm.sh/resource-policy: keep`: `helm uninstall` leaves it (and the flows in
it) behind. Delete it by hand to start from scratch. HA PVCs
(`data-flow-pipe-etcd-N`) are never deleted by Helm.

### Backup

`etcd.backup.enabled=true` adds a CronJob (`etcd.backup.schedule`, default
every 6 hours) that runs `etcdctl snapshot save` against the client Service
and writes `etcd-snapshot-<UTC timestamp>.db` to the PVC
`flow-pipe-etcd-backup` (`etcd.backup.storage`, also kept on uninstall),
keeping the newest `etcd.backup.retention` (14) snapshots. Run one now and
list them:

```bash
kubectl -n flow-pipe create job --from=cronjob/flow-pipe-etcd-backup etcd-backup-manual
kubectl -n flow-pipe logs job/etcd-backup-manual -c rotate
```

The PVC is in the cluster: copy snapshots off it (e.g. `kubectl cp` from a
pod that mounts it) to survive the loss of the cluster or its storage.

### Restore (single-node etcd)

1. Stop the writers and etcd:

   ```bash
   kubectl -n flow-pipe scale deploy/flow-pipe-api deploy/flow-pipe-controller deploy/flow-pipe-etcd --replicas=0
   ```

2. Restore the snapshot into the data volume with a one-off pod (replace
   `SNAPSHOT`; with Argo CD, pause auto-sync first):

   ```bash
   SNAPSHOT=etcd-snapshot-20260101T000000Z.db
   kubectl -n flow-pipe apply -f - <<EOF
   apiVersion: v1
   kind: Pod
   metadata:
     name: etcd-restore
   spec:
     restartPolicy: Never
     securityContext: {runAsNonRoot: true, runAsUser: 65532, runAsGroup: 65532, fsGroup: 65532, seccompProfile: {type: RuntimeDefault}}
     initContainers:
       - name: restore
         image: quay.io/coreos/etcd:v3.5.15
         command: [etcdutl, snapshot, restore, /backup/${SNAPSHOT}, --data-dir=/data/restored]
         securityContext: {allowPrivilegeEscalation: false, capabilities: {drop: [ALL]}}
         volumeMounts: [{name: data, mountPath: /data}, {name: backup, mountPath: /backup, readOnly: true}]
     containers:
       - name: swap
         image: busybox:1.37
         command: [sh, -ec, "rm -rf /data/member && mv /data/restored/member /data/member && rmdir /data/restored"]
         securityContext: {allowPrivilegeEscalation: false, capabilities: {drop: [ALL]}}
         volumeMounts: [{name: data, mountPath: /data}]
     volumes:
       - {name: data, persistentVolumeClaim: {claimName: flow-pipe-etcd-data}}
       - {name: backup, persistentVolumeClaim: {claimName: flow-pipe-etcd-backup}}
   EOF
   kubectl -n flow-pipe wait --for=jsonpath='{.status.phase}'=Succeeded pod/etcd-restore --timeout=5m
   kubectl -n flow-pipe delete pod etcd-restore
   ```

   Both PVCs are ReadWriteOnce: on a multi-node cluster they must be
   attachable to the same node.

3. Start etcd, then the API and controller (the controller re-applies every
   restored flow and removes workloads of flows the snapshot does not
   contain):

   ```bash
   kubectl -n flow-pipe scale deploy/flow-pipe-etcd --replicas=1
   kubectl -n flow-pipe rollout status deploy/flow-pipe-etcd
   kubectl -n flow-pipe scale deploy/flow-pipe-api deploy/flow-pipe-controller --replicas=1
   ```

For HA etcd, restore the same snapshot into every member's volume with
`etcdutl snapshot restore --name flow-pipe-etcd-N
--initial-cluster <the value of the StatefulSet's --initial-cluster>
--initial-advertise-peer-urls http://flow-pipe-etcd-N.flow-pipe-etcd-headless:2380`
(see the etcd disaster-recovery guide), with the StatefulSet scaled to 0.

## Disruption budgets

`pdb.enabled=true` adds PodDisruptionBudgets for the API, controller and etcd
(`pdb.<component>.maxUnavailable`, default 1, or `minAvailable`). Only useful
with two or more API/controller replicas and HA etcd.

## Releases

Images are published by the image workflows: `main` and `sha-<commit>` for
the main branch, and `X.Y.Z` for a GitHub release `vX.Y.Z` (runtime:
`main-ubuntu26.04`, `X.Y.Z-ubuntu26.04`). Each pushed image carries an SBOM,
SLSA provenance and a signed GitHub build-provenance attestation
(`gh attestation verify oci://ghcr.io/hurdad/flow-pipe-api:main -R hurdad/flow-pipe`),
and is scanned with Trivy before it is pushed.

To cut a release, set `appVersion` (and bump `version`) in
`deploy/helm/flow-pipe/Chart.yaml` to `X.Y.Z` in the commit you tag `vX.Y.Z`;
the chart packaging workflow fails a release whose `appVersion` does not match
the tag. To deploy a release, pin all three images:

```bash
helm upgrade --install flow-pipe deploy/helm/flow-pipe \
  --set api.image.tag="" --set controller.image.tag="" \
  --set controller.runtimePolicy.defaultImage=ghcr.io/hurdad/flow-pipe-runtime:X.Y.Z-ubuntu26.04
```

(`tag: ""` resolves to the chart's `appVersion`.)

## Upgrading

- Services, NetworkPolicies and PDBs select pods on
  `app.kubernetes.io/{name,instance,component}`; Deployment/StatefulSet
  selectors keep the original `app` label (they are immutable). During the
  first upgrade to these labels, pods that have not been replaced yet drop out
  of the Services and lose etcd access until they are rolled.
- `helm upgrade --reuse-values` keeps the values stored with the previous
  release, so new keys are missing from them; the chart falls back to the
  `values.yaml` defaults for those. A release installed with an empty
  `image.tag` keeps it (and so `appVersion`); pass `--set
  api.image.tag=main --set controller.image.tag=main` or use
  `--reset-then-reuse-values`.
