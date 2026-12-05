# Deployment

flow-pipe is deployed via Helm. The manifests in this directory package the control plane (API + controller) and runtime dependencies.

Argo CD is the recommended installation mechanism, but Helm can also be used directly.

- `helm/flow-pipe` contains the platform chart (API, controller, and supporting config)
- `argocd/` contains Argo CD `Application` definitions wiring the chart into a GitOps workflow

To install with plain Helm from the repository root (the chart creates the `flow-pipe` namespace; see [docs/deployment.md](../docs/deployment.md) for connecting, submitting flows, backups and restore):

```bash
helm upgrade --install flow-pipe deploy/helm/flow-pipe
kubectl -n flow-pipe rollout status deployment/flow-pipe-api
kubectl -n flow-pipe port-forward svc/flow-pipe-api 9090:9090 &
flowctl submit flows/noop.yaml --api localhost:9090
```

`flows/noop.yaml` sets no `kubernetes.image`, so it runs `controller.runtimePolicy.defaultImage`.

Override values as needed for image tags, etcd endpoints, and Kubernetes namespaces. To run etcd in HA mode, set `etcd.ha.enabled=true` and increase `etcd.replicas` (recommended odd number like 3). The chart will switch to a StatefulSet with a headless service for peer discovery while keeping the client service name (`flow-pipe-etcd`).

The chart does not bundle an OpenTelemetry collector. Point `observability.exporterOtlpGrpcEndpoint` at your collector to forward telemetry.

### Images

`controller.image` and `api.image` take `repository`, `tag`, `digest` and `pullPolicy`. The tag defaults to `main` (the main-branch build) because no release images exist yet; `tag: ""` selects the chart's `appVersion`, which must equal the release tag (`vX.Y.Z` publishes images `X.Y.Z`; CI checks the chart on release). An empty `pullPolicy` resolves to `Always` for mutable branch tags (`main`, `master`, `develop`, `latest`) and `IfNotPresent` otherwise. Runtime images are tagged `<branch>-ubuntu26.04` / `X.Y.Z-ubuntu26.04` (no `latest`); `controller.runtimePolicy.defaultImage` (default `ghcr.io/hurdad/flow-pipe-runtime:main-ubuntu26.04`) is used for flows without `kubernetes.image`.

### Labels and selectors

Pods carry `app.kubernetes.io/name: flow-pipe`, `app.kubernetes.io/instance: <release>` and `app.kubernetes.io/component: api|controller|etcd|etcd-backup`; Services, NetworkPolicies and PDBs select on these (flow specs cannot set `app.kubernetes.io/*` labels on runtime pods). Deployment/StatefulSet selectors keep the original `app: flow-pipe-<component>` label because they are immutable.

### Security defaults

- The controller, API and etcd pods run as uid/gid 65532 with a `RuntimeDefault` seccomp profile, a read-only root filesystem, no privilege escalation and all capabilities dropped (`*.podSecurityContext`, `*.securityContext`). When upgrading a release whose etcd ran as root on a volume that ignores `fsGroup` (hostPath, k3s local-path), set `etcd.volumePermissions.enabled=true` once so an init container chowns the data dir.
- The API runs under its own ServiceAccount with no token mounted (`api.serviceAccount`).
- `networkPolicy.enabled=true` (default) restricts etcd to the API, controller and etcd-backup pods of the release. `networkPolicy.api.enabled=true` additionally restricts the API to same-namespace pods, the ingress controller namespace (`networkPolicy.api.ingressControllerNamespace`, default `kube-system`) and `networkPolicy.api.extraFrom`.
- API auth: create the Secret yourself and reference it, rather than putting the key in values. The value may hold several keys (comma-separated or one per line; rotation). By default (`api.auth.mountAsFile=true`) the Secret key is mounted and passed as `FLOW_API_KEY_FILE`; `false` passes it as `FLOW_API_KEY`:

  ```bash
  kubectl -n flow-pipe create secret generic flow-pipe-api-auth \
    --from-literal=api-key="$(openssl rand -hex 32)"
  helm upgrade --install flow-pipe deploy/helm/flow-pipe \
    --set api.auth.enabled=true --set api.auth.existingSecret=flow-pipe-api-auth
  ```

### Probes, etcd maintenance, PDBs

- Probes (`api.probes`, `controller.probes`, `etcd.probes`): API `/healthz` + `/readyz` on the HTTP port (optional gRPC health probe, readiness only), controller `/healthz` + `/readyz` on `controller.healthPort` (8081), etcd `/livez` + `/readyz` (TCP checks in HA mode).
- etcd runs with periodic auto-compaction (`etcd.autoCompaction`, 1h) and a 2 GiB backend quota (`etcd.quotaBackendBytes`). Its data PVC is kept on `helm uninstall` (`helm.sh/resource-policy: keep`).
- `etcd.backup.enabled=true` adds a CronJob that snapshots etcd into the PVC `flow-pipe-etcd-backup` and keeps `etcd.backup.retention` snapshots; restore steps are in [docs/deployment.md](../docs/deployment.md#restore-single-node-etcd).
- `pdb.enabled=true` adds PodDisruptionBudgets (`pdb.api|controller|etcd.maxUnavailable`, default 1).
- `api.maxFlowVersions` (50, 0 = unlimited) caps the stored versions per flow.

### Runtime pod policy

`controller.runtimePolicy` limits what flow specs may request for runtime pods (passed to the controller as `FLOW_CONTROLLER_RUNTIME_*`): `allowedImagePrefixes` (default `ghcr.io/hurdad/`; add your registry for custom runtime images, `""` allows any), `allowedServiceAccounts`, `defaultServiceAccount`, `allowedImagePullSecrets` and `allowedRuntimeClasses`. Lists are comma-separated and `*` means any. It also sets `defaultImage`, extra `reservedLabelKeys` and `deniedEnvPrefixes` (on top of the controller's built-in ones), the runtime pods' `/tmp` size (`tmpSizeLimit`, 1Gi) and `terminationGracePeriod` (30s; keep it above the runtime's drain deadline `FLOWPIPE_DRAIN_TIMEOUT_MS`, 10s). `controller.resyncInterval` (10m) and `controller.reconcileTimeout` (60s) tune reconciliation.

### Runtime namespace

Flow workloads are created in the control-plane namespace by default. Set `runtime.namespace` to run them elsewhere: the chart then adds a Role/RoleBinding there for the controller ServiceAccount (RBAC stays namespaced) and passes the namespace to the controller as `FLOW_PIPE_RUNTIME_NAMESPACE`. With `runtime.createNamespace=true` the chart also creates that namespace labelled for Pod Security `runtime.podSecurityStandard` (default `restricted`, which requires flow pods to carry a restricted securityContext).

### Upgrades with `--reuse-values`

Templates fall back to the `values.yaml` defaults for keys missing from values stored by an older release, so `helm upgrade --reuse-values` renders. Values stored by the older release still win: an empty `image.tag` stored earlier keeps resolving to `appVersion`.

Disable observability exporters for the API/controller (and runtime pods launched by the controller) by setting `observability.enabled=false` in Helm values.

### Alerting rules

The Helm chart can optionally create Prometheus alerting rules for the API, controller, and runtime components. Enable them by setting `alerting.enabled=true` in `deploy/helm/flow-pipe/values.yaml`, and tune thresholds under `alerting.api`, `alerting.controller`, and `alerting.runtime` as needed.

## Grafana Dashboard

Import `deploy/grafana/flowpipe-overview-dashboard.json` for a top-level summary of the API, runtime, and controller metrics. It expects a Prometheus data source and `service_name` labels of `flow-api`, `flow-runtime`, and `flow-controller` (matching each component's `OTEL_SERVICE_NAME`).
Import `deploy/grafana/flowpipe-api-dashboard.json` into Grafana to get a starter dashboard for the Flow-Pipe API with metrics, logs, and traces panels. The dashboard expects Prometheus, Loki, and Tempo data sources plus a `service_name` label of `flow-api` (the default `OTEL_SERVICE_NAME`).
Import `deploy/grafana/flowpipe-controller-dashboard.json` into Grafana to get a starter dashboard for the Flow-Pipe controller, including reconcile/queue metrics, logs, and traces. It expects Prometheus, Loki, and Tempo data sources plus a `service_name` label of `flow-controller` (the controller default `OTEL_SERVICE_NAME`).
Import `deploy/grafana/flowpipe-runtime-dashboard.json` for runtime telemetry (queues, stages, logs, and traces). It expects the same data sources and a `service_name` label that matches the runtime's `OTEL_SERVICE_NAME` (for example, `flow-runtime`).
