# Distributed Logs Collector — OpenTelemetry → Elasticsearch → Grafana

A complete, runnable demo of centralized structured logging for a small
polyglot system. Two application services (Go and Python) and PostgreSQL all
ship logs through a single **OpenTelemetry Collector**, which stores them in
**Elasticsearch** and exposes them in a pre-provisioned **Grafana** dashboard.

```mermaid
flowchart LR
    GO["<b>go-service</b><br/>:8081"]
    PY["<b>python-service</b><br/>:8000"]
    PG[("<b>PostgreSQL</b><br/>jsonlog")]
    OTEL["<b>OpenTelemetry Collector</b><br/>receivers: otlp, filelog<br/>processors: memory_limiter,<br/>transform, resource, batch<br/>:4317 / :4318"]
    ES[("<b>Elasticsearch</b><br/>:9200")]
    GRAF["<b>Grafana</b><br/>:3000"]

    GO -- "OTLP/gRPC" --> OTEL
    PY -- "OTLP/gRPC" --> OTEL
    PG -. "shared volume<br/>/var/log/postgresql" .-> OTEL
    GO -- SQL --> PG
    PY -- SQL --> PG
    OTEL -- "elasticsearch exporter<br/>ECS mapping" --> ES
    ES -- "Lucene query" --> GRAF

    classDef app fill:#1f6feb22,stroke:#1f6feb,stroke-width:2px
    classDef store fill:#8957e522,stroke:#8957e5,stroke-width:2px
    classDef pipe fill:#3fb95022,stroke:#3fb950,stroke-width:2px
    class GO,PY app
    class PG,ES,GRAF store
    class OTEL pipe
```

## Documentation

| Document | What's in it |
| --- | --- |
| **[docs/architecture.md](docs/architecture.md)** | Component-by-component breakdown, the two collector pipelines, startup/dependency order, port and volume maps, and a "where do I change X" configuration reference. |
| **[docs/analysis-flow.md](docs/analysis-flow.md)** | The life of a log record (both ingest paths, with a latency budget and the OTel→ECS field mapping), then a step-by-step investigation workflow with a worked example and a query cookbook. |

- **go-service** uses `log/slog` with the **`otelslog`** bridge and exports
  logs over OTLP/gRPC using the async **`BatchLogRecordProcessor`**.
- **python-service** (FastAPI) uses the stdlib `logging` module with
  OpenTelemetry's **`LoggingHandler`** and a **`BatchLogRecordProcessor`**.
- **PostgreSQL** writes `jsonlog` files to a volume the collector tails with
  the **`filelog`** receiver + a JSON parser.
- The collector exports to Elasticsearch with the native **`elasticsearch`**
  exporter (ECS mapping mode) — not the deprecated `loki` exporter.
- Both services also inject **`trace_id` / `span_id`** into every record.

## Prerequisites

- Docker with Compose v2 (`docker compose`)
- ~2 GB free RAM for the Elasticsearch container

## Quick start

```bash
make demo
```

This builds the images, starts everything, waits for Postgres and
Elasticsearch to become healthy, and then generates sample traffic
(normal requests, DB reads, **ERROR**-level logs, and a Postgres **slow
query**). When it finishes it prints the Grafana URL.

Then open **http://localhost:3000** → **Dashboards → “Logs Overview”**.
Grafana uses anonymous admin access, so there is no login.

### Other targets

| Command             | What it does                                            |
| ------------------- | ------------------------------------------------------- |
| `make up`           | Build + start the stack in the background               |
| `make traffic`      | Generate sample traffic again                           |
| `make test-shutdown`| Prove logs are flushed on SIGTERM (see below)           |
| `make logs`         | Tail all container logs                                 |
| `make ps`           | Show container status                                   |
| `make down`         | Stop and remove containers (keeps data volumes)         |
| `make clean`        | Stop and remove containers **and** volumes (fresh slate)|

## Where to find the logs in Grafana

**http://localhost:3000 → Dashboards → “Logs Overview”**

The dashboard has two template variables at the top:

- **Service** — `go-service`, `python-service`, `postgres` (multi-select)
- **Severity** — `debug`, `info`, `warn`, `error` (multi-select)

and two panels:

1. **Log volume by service** — stacked bar chart, count per service over time.
2. **Logs** — the raw log stream, filtered live by the two variables.

You can also use **Explore → Elasticsearch** with a Lucene query, e.g.:

| Goal                        | Lucene query                                   |
| --------------------------- | ---------------------------------------------- |
| Only errors                 | `log.level:error`                              |
| One service                 | `service.name:"python-service"`                |
| Errors from the Go service  | `service.name:"go-service" AND log.level:error`|
| Postgres slow queries       | `service.name:"postgres" AND message:duration` |
| Follow one trace            | `trace.id:"<id>"`                              |

## Service endpoints

Base URLs: **go-service** `http://localhost:8081`, **python-service**
`http://localhost:8000`. (The Go service maps host port **8081** → container
8080 to avoid colliding with other apps commonly bound to 8080.)

| Service         | Endpoint      | Purpose                                        |
| --------------- | ------------- | ---------------------------------------------- |
| go-service      | `GET /healthz`| health check (info log)                        |
| go-service      | `GET /items`  | reads `items` from Postgres (info log)         |
| go-service      | `GET /error`  | logs an **ERROR** and returns 500              |
| python-service  | `GET /health` | health check (info log)                        |
| python-service  | `GET /users`  | reads `users` from Postgres (info log)         |
| python-service  | `GET /slow`   | runs `pg_sleep(0.8)` → Postgres **slow query** |
| python-service  | `GET /error`  | logs an **ERROR** and returns 500              |

Both `/error` endpoints accept `?msg=...` to tag the emitted log record
(used by the shutdown-flush test).

## Trace correlation

Each service runs an OpenTelemetry `TracerProvider` with **no exporter**
(AlwaysOn sampling). That produces valid recording spans — so every log
record carries a real `trace.id` / `span.id` for correlation — without
standing up a separate tracing backend. Open any application log line in
Grafana and expand it to see the `trace.id` and `span.id` fields.

## No data loss on SIGTERM

The batch processors are tuned for low latency impact (max queue size
**2048**, export batch size **512**, schedule delay **1s**). On shutdown each
service drains its HTTP server, logs a final `"… shutting down"` record, and
calls the logger provider's `Shutdown()` to **flush** the batch processor.

Verify it:

```bash
make test-shutdown
```

The test emits a uniquely-tagged ERROR log on each service, then **SIGTERMs
both immediately** — well within the 1s export timer — so the records survive
only if flush-on-shutdown works. It then queries Elasticsearch and confirms
both the sentinel records and the shutdown records are present, printing
`RESULT: PASS`. It restarts the two services afterward.

## How PostgreSQL logs are collected

Postgres runs with `log_destination = 'jsonlog'` and writes to
`/var/log/postgresql`, a volume shared (read-only) with the collector. The
collector's `filelog` receiver tails `*.json`, parses each line with a
`json_parser` operator, maps the Postgres `error_severity` to an OTel severity,
and tags the records with `service.name = postgres`.

> The collector container runs as **root** (`user: "0"`) so it can read the
> Postgres log files (owned by uid 999) on the shared volume. That is fine for
> a local single-node demo; don't do it that way in production.

## Layout

```
docker-compose.yml                     # wires everything together
Makefile                               # make demo / test-shutdown / ...
docs/architecture.md                   # components, pipelines, config reference
docs/analysis-flow.md                  # log lifecycle + investigation workflow
go-service/                            # Go + slog + otelslog
python-service/                        # FastAPI + logging + LoggingHandler
otel-collector/otel-collector-config.yaml
elasticsearch/index-template.json      # keyword mappings for logs-*
postgres/init.sql                      # demo tables + seed data
grafana/provisioning/                  # datasource + dashboard (auto-loaded)
scripts/generate-traffic.sh
scripts/test-shutdown-flush.sh
```

## Design notes / constraints

- Single-node Elasticsearch, security disabled — demo only, no TLS, no auth.
- The collector uses the native `elasticsearch` exporter in ECS mapping mode;
  an index template (`elasticsearch/index-template.json`) is installed before
  ingest so `service.name`, `log.level`, `trace.id`, and `span.id` are
  `keyword` fields (needed for aggregations and exact-match filtering).
- No Kubernetes, no TLS. Everything is local `docker compose`.
