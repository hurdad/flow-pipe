# Core Concepts

## Flow
A declarative specification describing:
- stages
- queues
- execution mode
- resource intent

Flows are immutable and versioned.

---

## Stage
A unit of execution. A stage may have:
- no input (source)
- no output (sink)
- both (transform)
- neither (side-effect)

Stages implement business logic only. Threading and lifecycle are owned by the runtime.

---

## Queue
A queue is the channel between stages. Flows use the bounded in-memory queue
implementation via `QueueSpec.type`:

- **Bounded in-memory queue (default)**: A capacity-limited, in-memory channel that
  enforces backpressure. This is the default when `QueueSpec.type` is omitted or set
  to `QUEUE_TYPE_IN_MEMORY`.

Queue semantics:
- MPSC or MPMC
- Multiple consumers on one queue are **competing consumers** (load-balanced delivery)
- A single queue does **not** broadcast/duplicate each record to every downstream consumer
- Enforces backpressure
- Closed automatically when producers exit

---

## Schema Registry
The schema registry is part of the Flow API (`SchemaRegistryService`, served
on the same gRPC and HTTP ports and stored in the same etcd); there is no
separate registry service and schemas are not rendered into ConfigMaps. Each
schema is identified by a `schema_id`; every `CreateSchema` for an existing
id adds the next immutable version. `GetSchema` takes an explicit version, and
`ListSchemaVersions` lists them (paginated).

Queue specs reference schemas via `QueueSchema`:

- `format` for the encoding (Avro, JSON Schema, Protobuf, etc.).
- `schema_id` (required when `schema` is set).
- `version`, the registry version the flow was written against.
- `registry_url`, an optional registry base URL for stages that fetch schemas
  themselves.

The API checks the reference when a flow is created or updated: a
`schema_id`/`version` that is not in the registry is rejected with
`FAILED_PRECONDITION` (HTTP 400), and a schema that a stored flow still
references cannot be deleted (`FAILED_PRECONDITION`). The runtime does not
fetch schemas: it tags each payload on a schema queue with the queue's
`schema_id` and drops payloads that carry a different one. Fetching and
applying the schema body is up to the stages.

---

## Execution Modes

### Streaming
- Infinite sources allowed
- Runs until deleted
- Implemented using a Kubernetes Deployment (default) or DaemonSet
- `kubernetes.replicas` (Deployments only, default 1) runs that many
  **independent copies** of the whole flow. Queues are in-process, so
  replicas share nothing; use it only when every replica's sources read
  disjoint data (for example a partitioned consumer group).

### Job
- Finite sources only
- Pipeline drains and exits
- Implemented using a Kubernetes Job (or a CronJob with
  `kubernetes_options.cron`)

---

## Delivery semantics

flow-pipe moves data **at most once**:

- Queues are bounded and in memory. Nothing is persisted or acknowledged
  end to end, and a message is not redelivered after a failure.
- On SIGTERM/SIGINT (pod deletion, rollout, `flowctl stop`, Ctrl-C) the
  runtime stops the sources and lets transforms and sinks drain what is
  already queued for up to `FLOWPIPE_DRAIN_TIMEOUT_MS` (default 10000; 0 =
  no drain). Messages still in queues or in stages when the deadline passes,
  or when the process crashes or is killed, are lost. A second signal exits
  immediately.
- Kubernetes kills the pod after its termination grace period
  (`controller.runtimePolicy.terminationGracePeriod`, default 30s), so keep
  the drain deadline below it.
- Any updated spec replaces the pods (restart-on-change), which is a drain
  as above.

Sources that need stronger guarantees must commit their position only after
the data has left the flow (e.g. a sink-side acknowledgement), which is a
stage-level design, not a runtime feature.

---

## Flow versions and the API

- `CreateFlow` creates version 1 and fails with `ALREADY_EXISTS` (HTTP 409)
  if the flow exists; use `UpdateFlow` (`flowctl update`) to change it. Each
  update stores a new immutable version; the flow runs its active version.
  Specs are validated (wiring, cycles, limits, cron/time zone, env, labels;
  e.g. `RESTART_POLICY_ALWAYS` is rejected for jobs and `kubernetes.replicas`
  must be 1..1000) and stored normalized (stages and queues sorted by name). `ListFlowVersions` returns the stored versions,
  newest first, with the active one marked, and `RollbackFlow` makes an older
  version active again. The API keeps the newest `FLOW_API_MAX_FLOW_VERSIONS`
  (default 50, 0 = unlimited; Helm `api.maxFlowVersions`) versions per flow.
  `flowctl versions <name>` lists them.
- `UpdateFlowRequest.expected_version` gives optimistic concurrency: the
  update only applies if that is still the active version, otherwise it fails
  with `ABORTED` (HTTP 409). Read with `GetFlow`, then update with the
  version you read (`flowctl update flow.yaml --expected-version N`).
- `ListFlows` and `ListSchemaVersions` are paginated: `page_size` (0 = 100,
  capped at 1000) and `page_token` = the previous response's
  `next_page_token` (empty when there are no more pages).

---

## Flow status

The controller derives `FlowStatus.state` from the Kubernetes workload it
applied and its pods; `message` says why.

| State | Meaning |
|-------|---------|
| `DEPLOYING` | Workload applied, rollout not finished yet (also while an outdated Job is replaced). |
| `RUNNING` | Deployment/DaemonSet: rollout complete, all replicas available. Job: a pod is ready. CronJob: scheduled (or suspended; see the message). |
| `SUCCEEDED` | Job completed (job mode only). |
| `FAILED` | The spec was rejected (runtime policy or Kubernetes API), a Job failed, a Deployment exceeded its progress deadline, a pod has been failing (CrashLoopBackOff, ImagePullBackOff, ...) for longer than a minute, or the last CronJob run failed (a later successful run clears it). |
| `PENDING` | DaemonSet with no eligible node. |

Status is observed, not a guarantee of data processed: `RUNNING` means the
pods are up, not that the sources are producing.
