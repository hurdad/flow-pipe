# Deployment

flow-pipe is deployed via Helm. The manifests in this directory package the control plane (API + controller) and runtime dependencies.

Argo CD is the recommended installation mechanism, but Helm can also be used directly.

- `helm/flow-pipe` contains the platform chart (API, controller, and supporting config)
- `argocd/` contains Argo CD `Application` definitions wiring the chart into a GitOps workflow

To install with plain Helm from the repository root:

```bash
helm upgrade --install flow-pipe deploy/helm/flow-pipe
```

Override values as needed for image tags, etcd endpoints, and Kubernetes namespaces. To run etcd in HA mode, set `etcd.ha.enabled=true` and increase `etcd.replicas` (recommended odd number like 3). The chart will switch to a StatefulSet with a headless service for peer discovery while keeping the client service name (`flow-pipe-etcd`). 

The chart does not bundle an OpenTelemetry collector. Point `observability.exporterOtlpGrpcEndpoint` at your collector to forward telemetry.

### Images

`controller.image` and `api.image` take `repository`, `tag`, `digest` and `pullPolicy`. The tag defaults to the chart's `appVersion` (release images are tagged `X.Y.Z`); set `tag: main` to follow the main-branch build. An empty `pullPolicy` resolves to `Always` for mutable branch tags (`main`, `master`, `develop`, `latest`) and `IfNotPresent` otherwise.

### Security defaults

- The controller, API and etcd pods run as uid/gid 65532 with a `RuntimeDefault` seccomp profile, a read-only root filesystem, no privilege escalation and all capabilities dropped (`*.podSecurityContext`, `*.securityContext`). When upgrading a release whose etcd ran as root on a volume that ignores `fsGroup` (hostPath, k3s local-path), set `etcd.volumePermissions.enabled=true` once so an init container chowns the data dir.
- The API runs under its own ServiceAccount with no token mounted (`api.serviceAccount`).
- `networkPolicy.enabled=true` (default) restricts etcd to the API and controller pods. `networkPolicy.api.enabled=true` additionally restricts the API to same-namespace pods, the ingress controller namespace (`networkPolicy.api.ingressControllerNamespace`, default `kube-system`) and `networkPolicy.api.extraFrom`.
- API auth: create the Secret yourself and reference it, rather than putting the key in values:

  ```bash
  kubectl -n flow-pipe create secret generic flow-pipe-api-auth \
    --from-literal=api-key="$(openssl rand -hex 32)"
  helm upgrade --install flow-pipe deploy/helm/flow-pipe \
    --set api.auth.enabled=true --set api.auth.existingSecret=flow-pipe-api-auth
  ```

### Runtime pod policy

`controller.runtimePolicy` limits what flow specs may request for runtime pods (passed to the controller as `FLOW_CONTROLLER_RUNTIME_*`): `allowedImagePrefixes` (default `ghcr.io/hurdad/`; add your registry for custom runtime images, `""` allows any), `allowedServiceAccounts`, `defaultServiceAccount`, `allowedImagePullSecrets` and `allowedRuntimeClasses`. Lists are comma-separated and `*` means any. `controller.resyncInterval` (10m) and `controller.reconcileTimeout` (60s) tune reconciliation.

### Runtime namespace

Flow workloads are created in the control-plane namespace by default. Set `runtime.namespace` to run them elsewhere: the chart then adds a Role/RoleBinding there for the controller ServiceAccount (RBAC stays namespaced) and passes the namespace to the controller as `FLOW_PIPE_RUNTIME_NAMESPACE`. With `runtime.createNamespace=true` the chart also creates that namespace labelled for Pod Security `runtime.podSecurityStandard` (default `restricted`, which requires flow pods to carry a restricted securityContext).

Disable observability exporters for the API/controller (and runtime pods launched by the controller) by setting `observability.enabled=false` in Helm values.

### Alerting rules

The Helm chart can optionally create Prometheus alerting rules for the API, controller, and runtime components. Enable them by setting `alerting.enabled=true` in `deploy/helm/flow-pipe/values.yaml`, and tune thresholds under `alerting.api`, `alerting.controller`, and `alerting.runtime` as needed.

## Grafana Dashboard

Import `deploy/grafana/flowpipe-overview-dashboard.json` for a top-level summary of the API, runtime, and controller metrics. It expects a Prometheus data source and `service_name` labels of `flow-api`, `flow-runtime`, and `flow-controller` (matching each component's `OTEL_SERVICE_NAME`).
Import `deploy/grafana/flowpipe-api-dashboard.json` into Grafana to get a starter dashboard for the Flow-Pipe API with metrics, logs, and traces panels. The dashboard expects Prometheus, Loki, and Tempo data sources plus a `service_name` label of `flow-api` (the default `OTEL_SERVICE_NAME`).
Import `deploy/grafana/flowpipe-controller-dashboard.json` into Grafana to get a starter dashboard for the Flow-Pipe controller, including reconcile/queue metrics, logs, and traces. It expects Prometheus, Loki, and Tempo data sources plus a `service_name` label of `flow-controller` (the controller default `OTEL_SERVICE_NAME`).
Import `deploy/grafana/flowpipe-runtime-dashboard.json` for runtime telemetry (queues, stages, logs, and traces). It expects the same data sources and a `service_name` label that matches the runtime's `OTEL_SERVICE_NAME` (for example, `flow-runtime`).
