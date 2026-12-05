# flow-pipe API

This directory contains the **flow-pipe control plane API** implemented in Go.

The API is responsible for:
- accepting **FlowSpec** definitions over gRPC / REST
- versioning flows immutably
- storing desired state in **etcd**
- exposing flow status and history

It **does not**:
- schedule workloads
- manage Kubernetes resources
- update flow status (controller-owned)

This mirrors the Kubernetes API / controller separation.

---

## Responsibilities

### The API **owns**
- flow creation
- flow updates (versioned, immutable)
- rollback (pointer update only)
- flow deletion intent
- schema validation
- etcd writes for:
  - `/flows/*/versions/*/spec`
  - `/flows/*/active`
  - `/flows/*/meta`
  - `/schemas/*/versions/*`
  - `/schemas/*/active`

### The API **never**
- writes `/status`
- talks to the runtime
- watches etcd
- parses YAML internally (the CLI handles YAML → protobuf)

---

## Directory Layout

```
api/
├── cmd/
│   └── flow-api/          # Entry point (main.go)
├── internal/
│   ├── config/            # Flag + environment configuration
│   ├── model/             # Flow metadata types
│   ├── server/            # gRPC + HTTP servers
│   ├── service/           # FlowService implementation
│   └── store/             # etcd-backed storage layer
├── go.mod
├── go.sum
└── README.md
```

The API uses generated protobuf types from `gen/` in the repository root.

---

## API Model

### Flow Versioning

- Every update creates a **new immutable version**
- Old versions are never overwritten
- Rollback switches the **active pointer**

```
/flowpipe/flows/<name>/
├── versions/
│   ├── 1/spec
│   ├── 2/spec
│   └── 3/spec
├── active      -> "3"
├── meta
└── status      (controller-owned)
```

### Schema Registry

Queue schemas are stored in etcd so that `QueueSchema.schema_id` and
`QueueSchema.version` can reference an immutable payload. The registry uses
`QueueSchemaFormat` to identify the encoding format and stores the raw schema
payload as bytes (JSON-encoded in etcd for the API implementation).

```
/flowpipe/schemas/<schema_id>/
├── versions/
│   ├── 1
│   ├── 2
│   └── 3
└── active      -> "3"
```

Populate queues with:
- `QueueSchema.format` = one of the `QueueSchemaFormat` enum values (Avro, JSON Schema, Protobuf, etc.)
- `QueueSchema.schema_id` = registry key for the schema
- `QueueSchema.version` = optional version (omit/zero to resolve the active schema)

#### Migration note (registry_id → schema_id)

The schema registry identifiers were renamed from `registry_id` to `schema_id` in the v1 API.
This is a breaking change for REST path parameters and request fields. Update any clients,
configs, and stored queue specs to use `schema_id` and the `/v1/schemas/{schema_id}/...` paths.
The old `registry_id` paths are not supported and should be considered removed.

---

## Transport

### gRPC (authoritative)
- Binary Protobuf
- Used by controllers and internal clients

### REST (via grpc-gateway)
- JSON over HTTP
- Intended for:
  - `flowctl`
  - UI
  - curl-based workflows

Example:
```
POST /v1/flows
```

Body contains **only** `FlowSpec`.

---

## Prerequisites

### Required
- Go ≥ 1.22
- Docker (for etcd)
- etcd ≥ 3.5

### Optional (for local dev)
- `grpcurl`
- `curl`

---

## Running etcd Locally

```bash
docker run -d \
  --name etcd \
  -p 2379:2379 \
  quay.io/coreos/etcd:v3.5.15 \
  etcd \
  --advertise-client-urls http://0.0.0.0:2379 \
  --listen-client-urls http://0.0.0.0:2379
```

---

## Build the API Binary (Local)

From repository root:

```bash
cd api
go build ./cmd/flow-api
```

Or use the top-level helper that ensures protobufs are generated first:

```bash
make api
```

---

## Build Docker Image (Manual)

The API image is built from `api/Dockerfile`.

```bash
docker build -t flow-pipe-api:latest -f api/Dockerfile .
```

---

## Configuration

The API can be configured using **environment variables** or **CLI flags**. Environment variables are recommended for Docker and Kubernetes deployments.

### Environment Variables

| Variable | Description | Default |
|--------|-------------|---------|
| `FLOW_HTTP_ADDR` | HTTP (grpc-gateway) listen address | `:8080` |
| `FLOW_GRPC_ADDR` | gRPC listen address | `:9090` |
| `ETCD_ENDPOINTS` | Comma-separated etcd endpoints | `http://127.0.0.1:2379` |
| `FLOW_AUTH_ENABLED` | Enable API authentication checks | `false` |
| `FLOW_API_KEY` | Accepted API key(s), comma-separated (several keys allow rotation) | (empty) |
| `FLOW_API_KEY_FILE` | File of further accepted keys (one per line or comma-separated, `#` comments) | (empty) |
| `FLOW_API_MAX_FLOW_VERSIONS` | Versions kept per flow; the oldest non-active ones are pruned after each create/update (`0` = unlimited) | `50` |
| `FLOW_HTTP_TLS_ENABLED` | Enable TLS for the HTTP server | `false` |
| `FLOW_HTTP_TLS_CERT` | Path to HTTP TLS certificate | (empty) |
| `FLOW_HTTP_TLS_KEY` | Path to HTTP TLS private key | (empty) |
| `FLOW_GRPC_TLS_ENABLED` | Enable TLS for the gRPC server | `false` |
| `FLOW_GRPC_TLS_CERT` | Path to gRPC TLS certificate | (empty) |
| `FLOW_GRPC_TLS_KEY` | Path to gRPC TLS private key | (empty) |
| `FLOW_GRPC_TLS_SERVER_NAME` | Expected gRPC TLS server name | (empty) |

### CLI Flags

| Flag | Description |
|-----|-------------|
| `-http-addr` | HTTP listen address |
| `-grpc-addr` | gRPC listen address |
| `-etcd` | Comma-separated etcd endpoints |
| `-auth-enabled` | Enable API authentication |
| `-api-key` | Accepted API key(s), comma-separated |
| `-api-key-file` | File of accepted API keys |
| `-max-flow-versions` | Versions kept per flow (`0` = unlimited) |
| `-http-tls-enabled` | Enable TLS for the HTTP server |
| `-http-tls-cert` | Path to HTTP TLS certificate |
| `-http-tls-key` | Path to HTTP TLS private key |
| `-grpc-tls-enabled` | Enable TLS for the gRPC server |
| `-grpc-tls-cert` | Path to gRPC TLS certificate |
| `-grpc-tls-key` | Path to gRPC TLS private key |
| `-grpc-tls-server-name` | Expected gRPC TLS server name |

Environment variables provide the defaults; flags override for local debugging.

---

## API Authentication

When authentication is enabled, requests must include an API key in the
`Authorization` header using the Bearer scheme.

Example:
```
Authorization: Bearer <api-key>
```

Enable authentication by setting `FLOW_AUTH_ENABLED=true` and providing
`FLOW_API_KEY` and/or `FLOW_API_KEY_FILE`, or passing `-auth-enabled` and
`-api-key` / `-api-key-file` flags. Any configured key is accepted, so a key
can be rotated without downtime: add the new key, move clients over, then
remove the old one. With authentication disabled the API logs a warning at
startup.

Health endpoints never require a key: `GET /healthz` (liveness, always 200)
and `GET /readyz` (200 when etcd answers within 1s, else 503) on the HTTP
port, and the standard `grpc.health.v1.Health` service on the gRPC port
(`NOT_SERVING` while etcd is unreachable).

---

## HTTP TLS

To serve the HTTP (grpc-gateway) endpoint over TLS, set
`FLOW_HTTP_TLS_ENABLED=true` and provide certificate and key paths via
`FLOW_HTTP_TLS_CERT` and `FLOW_HTTP_TLS_KEY` (or the matching CLI flags).

---

## gRPC TLS

To enable TLS for the gRPC server, set `FLOW_GRPC_TLS_ENABLED=true` and
provide certificate and key paths via `FLOW_GRPC_TLS_CERT` and
`FLOW_GRPC_TLS_KEY`. The HTTP gateway also uses these settings when
connecting back to gRPC, so configure `FLOW_GRPC_TLS_SERVER_NAME` to match
the certificate's expected server name.

---

## Running Locally

With etcd running:

```bash
cd api
FLOW_HTTP_ADDR=:8080 \
FLOW_GRPC_ADDR=:9090 \
ETCD_ENDPOINTS=http://127.0.0.1:2379 \
go run ./cmd/flow-api
```

The process listens on both gRPC and HTTP ports concurrently and shuts down cleanly on SIGINT/SIGTERM.

---

## Running with Docker Compose

Example service definition:

```yaml
flow-api:
  image: flow-pipe-api:latest
  build:
    context: .
    dockerfile: api/Dockerfile
  ports:
    - "8080:8080"
    - "9090:9090"
  depends_on:
    etcd:
      condition: service_healthy
  environment:
    ETCD_ENDPOINTS: "http://etcd:2379"
```

---

## Next Components (Not Here)

This API expects:
- a **controller** watching etcd
- a **runtime** executing flows

Those live outside this directory.

---

## Development Rules (Do Not Break)

- ❌ Never mutate old versions
- ❌ Never write status from API
- ❌ Never accept client-provided version
- ✅ All writes go through etcd transactions
- ✅ Rollback = pointer update only
