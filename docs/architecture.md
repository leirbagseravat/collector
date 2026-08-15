# Architecture

How the six containers fit together, what each one is responsible for, and
where every configuration knob lives.

- [System overview](#system-overview)
- [Components](#components)
- [The two collector pipelines](#the-two-collector-pipelines)
- [Startup and dependency order](#startup-and-dependency-order)
- [Network and port map](#network-and-port-map)
- [Shared volumes](#shared-volumes)
- [Configuration reference](#configuration-reference)

---

## System overview

Everything runs on a single `docker compose` network. Application logs travel
over **OTLP/gRPC**; PostgreSQL logs travel over a **shared file volume**. Both
converge in the OpenTelemetry Collector, which is the only component that
writes to Elasticsearch.

```mermaid
flowchart LR
    subgraph apps["Application tier"]
        GO["<b>go-service</b><br/>Go 1.23 · net/http<br/>host :8081 → :8080"]
        PY["<b>python-service</b><br/>FastAPI · uvicorn<br/>:8000"]
    end

    subgraph data["Data tier"]
        PG[("<b>postgres</b> 16<br/>jsonlog enabled<br/>:5432 (internal)")]
    end

    subgraph pipeline["Telemetry pipeline"]
        OTEL["<b>otel-collector</b><br/>contrib 0.127.0<br/>:4317 gRPC · :4318 HTTP"]
    end

    subgraph storage["Storage & query"]
        ES[("<b>elasticsearch</b> 8.17<br/>index logs-otel-default<br/>:9200")]
        GRAF["<b>grafana</b> 11.6<br/>Logs Overview<br/>:3000"]
    end

    GO -- "SQL" --> PG
    PY -- "SQL" --> PG

    GO -- "OTLP/gRPC<br/>log records" --> OTEL
    PY -- "OTLP/gRPC<br/>log records" --> OTEL
    PG -. "writes *.json" .-> VOL[/"pg-logs volume<br/>/var/log/postgresql"/]
    VOL -. "filelog tails (ro)" .-> OTEL

    OTEL -- "bulk index<br/>ECS mapping" --> ES
    ES -- "Lucene queries" --> GRAF

    ESINIT["es-init (one-shot)<br/>PUT _index_template/logs-otel"] -.->|"runs before<br/>first ingest"| ES

    classDef app fill:#1f6feb22,stroke:#1f6feb,stroke-width:2px
    classDef store fill:#8957e522,stroke:#8957e5,stroke-width:2px
    classDef pipe fill:#3fb95022,stroke:#3fb950,stroke-width:2px
    classDef init fill:#8b949e22,stroke:#8b949e,stroke-dasharray:4 3
    class GO,PY app
    class PG,ES,GRAF store
    class OTEL,VOL pipe
    class ESINIT init
```

The key architectural decision is that **no application talks to Elasticsearch
directly**. Services know only one telemetry address —
`OTEL_EXPORTER_OTLP_ENDPOINT` — and the collector owns everything downstream:
severity normalization, resource tagging, batching, retry, and the storage
backend itself. Swapping Elasticsearch for Loki or an OTLP-native backend is a
change to `otel-collector-config.yaml` alone; not one line of application code
moves.

---

## Components

### go-service

`go-service/main.go` — a plain `net/http` service with three endpoints.

Logging is built from three composed `slog.Handler`s:

```mermaid
flowchart TD
    CALL["slog.InfoContext(ctx, ...)"] --> FAN["fanoutHandler<br/><i>main.go:214</i>"]
    FAN --> TC["traceContextHandler<br/><i>main.go:193</i><br/>adds trace_id / span_id attrs"]
    FAN --> OB["otelslog.NewHandler<br/>OTel log bridge"]
    TC --> JSON["slog.JSONHandler → stdout<br/><i>docker compose logs</i>"]
    OB --> BP["BatchProcessor<br/>queue 2048 · batch 512 · every 1s"]
    BP --> EXP["otlploggrpc exporter"]
    EXP --> COL(["otel-collector:4317"])

    classDef sink fill:#3fb95022,stroke:#3fb950
    class JSON,COL sink
```

`fanoutHandler` clones each record to both sinks, so a line visible in
`docker compose logs go-service` is the same line that reaches Grafana. The
stdout path needs `traceContextHandler` because `slog` has no concept of trace
context — the OTLP path carries it natively in the log record envelope.

| Endpoint | Emits | Notes |
| --- | --- | --- |
| `GET /healthz` | `INFO  health check` | no DB access |
| `GET /items` | `INFO  listed items` + `count` | `SELECT … FROM items` |
| `GET /error` | `ERROR` with `endpoint`, `kind` attrs | returns 500; `?msg=` overrides the message |

Each handler is wrapped in `otelhttp.NewHandler`, which starts a server span —
that span is what gives every log record in the request a valid `trace.id`.

### python-service

`python-service/app/main.py` + `app/telemetry.py` — FastAPI on uvicorn.

The bridge is the SDK's `LoggingHandler` attached to the **root** logger, so
every library that uses stdlib `logging` (uvicorn, psycopg, your own modules)
is captured without per-module wiring:

```mermaid
flowchart TD
    L1["logger.info(...)"] --> ROOT["root logger (level INFO)"]
    L2["uvicorn / library logs"] --> ROOT
    ROOT --> LH["LoggingHandler<br/>OTel bridge"]
    ROOT --> SH["StreamHandler → stdout<br/>fmt includes otelTraceID/otelSpanID"]
    LH --> BP["BatchLogRecordProcessor<br/>queue 2048 · batch 512 · 1000ms"]
    BP --> EXP["OTLPLogExporter (gRPC, insecure)"]
    EXP --> COL(["otel-collector:4317"])
    LI["LoggingInstrumentor"] -. "injects otelTraceID/<br/>otelSpanID onto every<br/>stdlib LogRecord" .-> ROOT

    classDef sink fill:#3fb95022,stroke:#3fb950
    class SH,COL sink
```

| Endpoint | Emits | Notes |
| --- | --- | --- |
| `GET /health` | `INFO  health check` | no DB access |
| `GET /users` | `INFO  listed users` + `count` | `SELECT … FROM users` |
| `GET /slow` | `WARNING  served deliberately slow request` | `pg_sleep(0.8)` → also triggers a **Postgres** slow-query log |
| `GET /error` | `ERROR` with traceback (`exc_info=True`) | returns 500; `?msg=` overrides |

`FastAPIInstrumentor.instrument_app(app)` supplies the request span. The
provider is created in the `lifespan` context manager so `logger_provider
.shutdown()` runs on the way out — see [flush on shutdown](analysis-flow.md#no-data-loss-on-sigterm).

### postgres

Configured entirely through `command:` flags in `docker-compose.yml`:

| Flag | Value | Why |
| --- | --- | --- |
| `logging_collector` | `on` | required for file output |
| `log_destination` | `jsonlog` | machine-parseable; the filelog receiver expects one JSON object per line |
| `log_directory` | `/var/log/postgresql` | the shared `pg-logs` volume |
| `log_filename` | `postgresql.log` | `jsonlog` rewrites the suffix → `postgresql.json` |
| `log_min_duration_statement` | `500` | anything slower than 500 ms gets logged with its duration |
| `log_statement` | `none` | don't log *every* statement — only the slow ones |
| `log_rotation_size` / `log_rotation_age` | `0` | rotation off, so the demo keeps one stable file |

`postgres/init.sql` seeds the `items` and `users` tables the two services read.

### otel-collector

The hub. See [the two pipelines](#the-two-collector-pipelines) below.

It runs as `user: "0"` so it can read the Postgres log files, which are owned
by uid 999 on the shared volume. That's acceptable for a local single-node
demo and **not** how you'd do it in production — there you'd run the collector
as a sidecar in the database pod, or fix ownership on the volume.

### elasticsearch + es-init

Single node, `xpack.security.enabled: false`, 512 MB heap. No TLS, no auth —
demo only.

`es-init` is a one-shot `curl` container that `PUT`s
`elasticsearch/index-template.json` before any log is indexed. This matters:
without it, Elasticsearch's dynamic mapping would infer `service.name` as
`text`, which **cannot** be used in a `terms` aggregation — the "Log volume by
service" panel and the `$service` template variable would both come back
empty. The template pins these to `keyword`:

| Field | Type | Needed for |
| --- | --- | --- |
| `@timestamp` | `date` | time filtering, date histogram |
| `message` | `text` | full-text search (`message:duration`) |
| `service.name` | `keyword` | terms agg, exact filter |
| `log.level` | `keyword` | severity filter, Grafana log-level colouring |
| `trace.id` / `span.id` | `keyword` | exact-match trace correlation |
| `deployment.environment` | `keyword` | environment filter |

The collector's `depends_on` uses `condition: service_completed_successfully`
on `es-init`, so it cannot start ingesting before the template exists.

### grafana

Anonymous admin access (`GF_AUTH_ANONYMOUS_ENABLED`), no login form. Both the
datasource and the dashboard are provisioned from files, so the stack comes up
fully configured:

- `grafana/provisioning/datasources/elasticsearch.yaml` — points at
  `http://elasticsearch:9200`, index pattern `logs-*`, time field
  `@timestamp`, and tells Grafana that `message` is the log body and
  `log.level` is the severity field.
- `grafana/provisioning/dashboards/logs-overview.json` — the **Logs Overview**
  dashboard (uid `logs-overview`, 10 s refresh, default window `now-1h`).

---

## The two collector pipelines

`otel-collector/otel-collector-config.yaml` defines two independent log
pipelines that share an exporter. They differ only in how records arrive and
how `service.name` is set.

```mermaid
flowchart TB
    subgraph p1["pipeline: logs/apps"]
        direction LR
        R1["<b>otlp</b> receiver<br/>grpc :4317 · http :4318"] --> M1["memory_limiter<br/>80% limit / 25% spike"]
        M1 --> T1["transform/severity<br/>severity_number → log.level"]
        T1 --> E1["resource/env<br/>+ deployment.environment=demo"]
        E1 --> B1["batch<br/>1s / 512 records"]
    end

    subgraph p2["pipeline: logs/postgres"]
        direction LR
        R2["<b>filelog</b> receiver<br/>/var/log/postgresql/*.json<br/>poll 500ms · start_at beginning"] --> M2["memory_limiter"]
        M2 --> T2["transform/severity"]
        T2 --> PGR["resource/postgres<br/>+ service.name=postgres"]
        PGR --> E2["resource/env"]
        E2 --> B2["batch"]
    end

    B1 --> EXP["<b>elasticsearch</b> exporter<br/>mapping.mode: ecs<br/>logs_index: logs-otel-default<br/>retry ≤5 · sending_queue on"]
    B2 --> EXP
    B1 --> DBG["debug exporter<br/>verbosity: basic"]
    B2 --> DBG
    EXP --> ES[("Elasticsearch")]

    classDef recv fill:#1f6feb22,stroke:#1f6feb
    classDef proc fill:#d2992222,stroke:#d29922
    classDef exp fill:#3fb95022,stroke:#3fb950
    class R1,R2 recv
    class M1,M2,T1,T2,E1,E2,PGR,B1,B2 proc
    class EXP,DBG,ES exp
```

**`memory_limiter` is first in both pipelines.** That ordering is required —
it can only shed load it sees before the data is buffered downstream.

**`transform/severity` is the piece that makes the dashboard filter work.**
The three sources disagree about severity:

| Source | What it sets natively |
| --- | --- |
| Go (`otelslog`) | `severity_number` only — **no** `severity_text` |
| Python (`LoggingHandler`) | uppercase text: `INFO`, `WARNING`, `ERROR` |
| Postgres (`filelog`) | whatever `error_severity` says: `LOG`, `NOTICE`, `FATAL`, `PANIC`, … |

Left alone, `log.level` in Elasticsearch would be a mix of `""`, `WARNING`,
and `LOG`, and the `$severity` variable (`debug, info, warn, error`) would
match almost nothing. The transform ignores the incoming text entirely and
rewrites `severity_text` from the **numeric** severity, which every source
sets correctly:

| `severity_number` | → `log.level` |
| --- | --- |
| ≥ 17 | `error` |
| 13–16 | `warn` |
| 9–12 | `info` |
| 1–8 | `debug` |
| 0 (unset) | `info` |

The `filelog` receiver does its own mapping first, translating Postgres'
`error_severity` into an OTel severity (`WARNING` → warn; `ERROR`/`FATAL`/
`PANIC` → error; `INFO`/`LOG`/`NOTICE` → info; `DEBUG1`–`DEBUG5` → debug), and
a `move` operator promotes the Postgres `message` field to the record **body**
so it lands in the ECS `message` field like the application logs do.

---

## Startup and dependency order

`docker compose` health conditions serialize the bring-up so nothing indexes
before the mapping exists:

```mermaid
flowchart LR
    PG["postgres<br/><i>healthcheck: pg_isready</i>"]
    ES["elasticsearch<br/><i>healthcheck: cluster status green|yellow</i>"]
    INIT["es-init<br/>PUT index template"]
    COL["otel-collector"]
    GO["go-service"]
    PY["python-service"]
    GRAF["grafana"]

    ES -->|service_healthy| INIT
    ES -->|service_healthy| COL
    INIT -->|service_completed_successfully| COL
    ES -->|service_healthy| GRAF
    PG -->|service_healthy| GO
    PG -->|service_healthy| PY
    COL -->|service_started| GO
    COL -->|service_started| PY
```

Note the asymmetry: the services wait for the collector to have **started**,
not to be healthy. That's deliberate and safe — the OTLP exporter retries, and
the batch processor buffers, so a few seconds of collector unavailability at
boot costs nothing.

`make demo` wraps this: `up` → `wait-healthy` (polls Postgres and
Elasticsearch health for up to 120 s) → `traffic`.

---

## Network and port map

| Service | Host port | Container port | Protocol | Exposed why |
| --- | --- | --- | --- | --- |
| go-service | **8081** | 8080 | HTTP | host 8080 is commonly taken |
| python-service | **8000** | 8000 | HTTP | — |
| otel-collector | **4317** | 4317 | OTLP/gRPC | lets you send OTLP from the host too |
| otel-collector | **4318** | 4318 | OTLP/HTTP | same |
| elasticsearch | **9200** | 9200 | HTTP | direct `_search` for debugging and the flush test |
| grafana | **3000** | 3000 | HTTP | the UI |
| postgres | *(none)* | 5432 | — | reachable only inside the compose network |

Postgres deliberately has no host mapping. Services reach it as
`postgres:5432` over the compose network; add `ports: ["5432:5432"]` if you
want a host `psql`.

---

## Shared volumes

| Volume | Mounted by | Mode | Purpose |
| --- | --- | --- | --- |
| `pg-data` | postgres | rw | database files |
| `pg-logs` | postgres | rw | Postgres writes `postgresql.json` here |
| `pg-logs` | otel-collector | **ro** | the filelog receiver tails it |
| `es-data` | elasticsearch | rw | index data |
| `grafana-data` | grafana | rw | Grafana's internal sqlite |

`pg-logs` is the entire integration surface between Postgres and the
collector — it's a file handoff, not a network protocol. That's why the
collector needs `user: "0"`, and why `make clean` (which drops volumes) is the
right reset when the log pipeline behaves oddly.

---

## Configuration reference

Everything you'd realistically want to change, and where it lives.

| I want to change… | Edit |
| --- | --- |
| batch size / flush interval (Go) | `go-service/main.go` → `sdklog.NewBatchProcessor` options |
| batch size / flush interval (Python) | `python-service/app/telemetry.py` → `BatchLogRecordProcessor` args |
| what counts as a slow query | `docker-compose.yml` → `log_min_duration_statement` |
| severity mapping | `otel-collector-config.yaml` → `transform/severity` |
| destination index name | `otel-collector-config.yaml` → `exporters.elasticsearch.logs_index` |
| storage backend | `otel-collector-config.yaml` → `exporters` + the `logs/*` pipelines |
| field types in Elasticsearch | `elasticsearch/index-template.json` (then `make clean` to re-apply) |
| dashboard panels / variables | `grafana/provisioning/dashboards/logs-overview.json` |
| collector memory guard | `otel-collector-config.yaml` → `memory_limiter` |

Environment variables consumed by the services:

| Variable | Service | Default | Meaning |
| --- | --- | --- | --- |
| `OTEL_EXPORTER_OTLP_ENDPOINT` | both | — | collector address; `http://` scheme implies insecure |
| `DATABASE_URL` | both | — | Postgres DSN |
| `HTTP_ADDR` | go-service | `:8080` | listen address |
| `HTTP_PORT` | python-service | `8000` | uvicorn port |

---

**Next:** [The flow of an analysis →](analysis-flow.md)
