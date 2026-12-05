# flow-pipe Controller

The **controller** is the Kubernetes reconciler that deploys and manages flow-pipe runtimes. It translates desired FlowSpecs into Kubernetes resources and reports status back to the API.

## Responsibilities
- Watch FlowSpec resources and reconcile desired state to runtime Deployments/Jobs.
- Manage ConfigMaps, Services, and RBAC needed by running flows.
- Surface runtime status and observability data back to the control plane.

## Flow status

The controller watches the flow-labelled (`flowpipe.io/flow-name`) Deployments,
DaemonSets, Jobs, CronJobs and Pods in the runtime namespace and derives each
flow's state (see `internal/controller/status.go`):

| Workload   | RUNNING                                   | SUCCEEDED      | FAILED                                                              | other |
|------------|-------------------------------------------|----------------|---------------------------------------------------------------------|-------|
| Deployment | rollout observed, all replicas available  | –              | pod CrashLoopBackOff/ImagePull*/InvalidImageName/CreateContainerConfigError beyond 1m, or progress deadline exceeded | DEPLOYING |
| DaemonSet  | rollout observed, available on all nodes  | –              | failing pod beyond 1m                                               | PENDING (no eligible node), DEPLOYING |
| Job        | a pod is ready                            | Complete       | Failed condition, or failing pod beyond 1m                          | DEPLOYING |
| CronJob    | created (message says if suspended)       | –              | latest scheduled Job failed, or its pod is failing beyond 1m         | – |

A version rejected by the runtime policy or the Kubernetes API (invalid
object, object not owned by flow-pipe, no runtime image) is FAILED without
retry; the previously deployed workload keeps running and the message names
it. Status is only written when it changes. `flow_controller_flows{state}`
counts flows per state.

Health: `GET /healthz` and `GET /readyz` (etcd reachable within 1s) on
`-health-addr` (default `:8081`).

## Layout
- `cmd/flow-controller/` – Controller entrypoint and CLI wiring.
- `internal/controller/` – Reconcilers and flow-specific business logic.
- `internal/kube/` – Kubernetes client helpers and informers.
- `internal/observability/` – Metrics/tracing wiring.
- `internal/config/` – Configuration loading and defaults.
- `internal/store/` – State abstractions backed by the Flow API/etcd.

## Building & Testing

Use the top-level Makefile to build the controller and ensure protobufs are up to date:

```bash
make proto-go       # generate Go bindings consumed by the controller
make controller     # build the controller binaries
make -C controller test  # run Go unit tests within this module
```

The controller module follows standard Go module practices and expects `$GOPATH`-independent builds.
