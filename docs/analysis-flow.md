# The flow of an analysis

Two views of the same thing. First the **mechanical** flow — what happens to a
log record between the line of code that emits it and the pixel in Grafana.
Then the **human** flow — how you actually use that to answer a question like
"why did checkout get slow at 14:32?".

- [Part 1 — The life of a log record](#part-1--the-life-of-a-log-record)
  - [Path A: an application log](#path-a-an-application-log)
  - [Path B: a PostgreSQL log](#path-b-a-postgresql-log)
  - [One request, two paths](#one-request-two-paths)
  - [The latency budget](#the-latency-budget)
  - [Field mapping: OTel → ECS](#field-mapping-otel--ecs)
- [Part 2 — Running an investigation](#part-2--running-an-investigation)
  - [Step 0: the question](#step-0-the-question)
  - [Step 1: orient on the volume panel](#step-1-orient-on-the-volume-panel)
  - [Step 2: narrow to the signal](#step-2-narrow-to-the-signal)
  - [Step 3: pivot to the trace](#step-3-pivot-to-the-trace)
  - [Step 4: cross the tier boundary](#step-4-cross-the-tier-boundary)
  - [Worked example: the slow endpoint](#worked-example-the-slow-endpoint)
  - [Query cookbook](#query-cookbook)
- [No data loss on SIGTERM](#no-data-loss-on-sigterm)
- [When the flow breaks](#when-the-flow-breaks)

---

## Part 1 — The life of a log record

### Path A: an application log

A record emitted by `go-service` or `python-service` crosses five buffers
before it is queryable. Nothing on this path is synchronous with the HTTP
request — the application hands the record to an in-memory queue and returns
immediately.

```mermaid
flowchart TD
    A["<b>1. Emit</b><br/>slog.InfoContext / logger.info<br/><i>in-process, ~µs</i>"]
    B["<b>2. Enrich</b><br/>bridge attaches:<br/>resource (service.name, deployment.environment)<br/>trace_id + span_id from the active span<br/>severity_number, timestamp, attributes"]
    C["<b>3. Queue</b><br/>BatchProcessor ring buffer<br/>max 2048 records<br/><i>request path ends here</i>"]
    D["<b>4. Export</b><br/>flush on: 1s timer OR 512 records OR Shutdown()<br/>OTLP/gRPC → otel-collector:4317"]
    E["<b>5. Receive</b><br/>otlp receiver → logs/apps pipeline"]
    F["<b>6. Process</b><br/>memory_limiter → transform/severity → resource/env → batch"]
    G["<b>7. Index</b><br/>elasticsearch exporter, ECS mapping<br/>bulk write → logs-otel-default<br/>retry ≤5, sending_queue on"]
    H["<b>8. Refresh</b><br/>Elasticsearch makes the doc searchable<br/><i>~1s default refresh_interval</i>"]
    I["<b>9. Query</b><br/>Grafana Lucene query over logs-*<br/>dashboard auto-refresh 10s"]

    A --> B --> C --> D --> E --> F --> G --> H --> I

    classDef app fill:#1f6feb22,stroke:#1f6feb
    classDef col fill:#3fb95022,stroke:#3fb950
    classDef es fill:#8957e522,stroke:#8957e5
    class A,B,C,D app
    class E,F,G col
    class H,I es
```

Steps 1–4 happen inside your service process. Step 3 is the important one:
**the request path ends at the queue.** If the collector is down, if
Elasticsearch is red, if the network is slow — the request still returns at
full speed. What you trade for that is durability, which is why
[flush-on-shutdown](#no-data-loss-on-sigterm) is tested explicitly.

### Path B: a PostgreSQL log

Postgres has no OTLP exporter, so it takes a file handoff instead. This path
has no queue inside the producer — the durability boundary is the filesystem.

```mermaid
flowchart TD
    A["<b>1. Trigger</b><br/>statement exceeds log_min_duration_statement (500ms)<br/>or any WARNING/ERROR/FATAL"]
    B["<b>2. Write</b><br/>logging_collector appends one JSON object per line<br/>/var/log/postgresql/postgresql.json<br/><i>on the shared pg-logs volume</i>"]
    C["<b>3. Tail</b><br/>filelog receiver polls every 500ms<br/>tracks file offset in its checkpoint"]
    D["<b>4. Parse</b><br/>json_parser: body → attributes<br/>timestamp ← attributes.timestamp<br/>severity ← attributes.error_severity (mapped)"]
    E["<b>5. Reshape</b><br/>move: attributes.message → body"]
    F["<b>6. Process</b><br/>memory_limiter → transform/severity<br/>→ <b>resource/postgres (service.name=postgres)</b><br/>→ resource/env → batch"]
    G["<b>7. Index</b><br/>same elasticsearch exporter, same index"]

    A --> B --> C --> D --> E --> F --> G

    classDef pg fill:#d2992222,stroke:#d29922
    classDef col fill:#3fb95022,stroke:#3fb950
    class A,B pg
    class C,D,E,F,G col
```

The one field Postgres cannot supply is its own identity — a `jsonlog` line
has no `service.name`. That's what `resource/postgres` is for, and it's the
only processor that differs between the two pipelines.

Because the receiver uses `start_at: beginning`, a collector restart re-reads
from its stored offset rather than skipping to the tail, so a restart doesn't
punch a hole in your log history.

### One request, two paths

`GET /slow` on the Python service is the interesting case: **one HTTP request
produces log records on both paths**, and they arrive in Elasticsearch by
completely different routes.

```mermaid
sequenceDiagram
    autonumber
    participant U as curl
    participant PY as python-service
    participant PG as postgres
    participant VOL as pg-logs volume
    participant OC as otel-collector
    participant ES as elasticsearch
    participant GR as grafana

    U->>PY: GET /slow
    activate PY
    Note over PY: FastAPIInstrumentor starts a span<br/>trace_id = 4bf92f… span_id = 00f0…
    PY->>PG: SELECT pg_sleep(0.8)
    activate PG
    Note over PG: 800ms > log_min_duration_statement (500ms)
    PG-->>PY: result
    PG->>VOL: append {"error_severity":"LOG",<br/>"message":"duration: 803.1 ms …"}
    deactivate PG
    PY->>PY: logger.warning("served deliberately slow request")
    Note over PY: record queued in BatchLogRecordProcessor<br/>carries trace_id/span_id
    PY-->>U: 200 {"status":"slow-ok"}
    deactivate PY

    par application path
        PY-->>OC: OTLP/gRPC batch (≤1s later)
    and postgres path
        VOL-->>OC: filelog poll (≤500ms later)
    end

    OC->>OC: transform/severity → warn / info
    OC->>OC: resource tags (+service.name=postgres on the file path)
    OC->>ES: bulk index (batched ≤1s)
    Note over ES: refresh ~1s → searchable
    GR->>ES: Lucene: service.name:($service) AND log.level:($severity)
    ES-->>GR: both records, same @timestamp window
```

Note what is **not** shared: the Postgres record has no `trace.id`. Postgres
knows nothing about the caller's trace context. Correlating the two is done on
**time window + `service.name`**, which is exactly what
[Step 4](#step-4-cross-the-tier-boundary) walks through.

### The latency budget

Worst-case time from "line of code runs" to "visible in Grafana":

| Stage | Typical | Worst case | Set by |
| --- | --- | --- | --- |
| app batch flush | ~0.5 s | **1 s** | `WithExportInterval` / `schedule_delay_millis` |
| *(or)* Postgres file poll | ~0.25 s | **0.5 s** | `filelog.poll_interval` |
| collector batch | ~0.5 s | **1 s** | `processors.batch.timeout` |
| Elasticsearch refresh | ~0.5 s | **1 s** | ES `refresh_interval` (default 1 s) |
| dashboard auto-refresh | — | **10 s** | dashboard `refresh: 10s` |
| **Total to queryable** | **~1.5 s** | **~3 s** | |
| **Total to visible on the dashboard** | | **~13 s** | |

If a record you expect isn't there yet, wait 5 seconds and hit refresh before
you start debugging the pipeline. If it's still missing after ~15 s, go to
[When the flow breaks](#when-the-flow-breaks).

The batch sizes (512) essentially never trigger a flush in this demo — traffic
is far too low. In production it's the reverse: the size trigger fires
constantly and the timer is the safety net for quiet periods.

### Field mapping: OTel → ECS

The collector's `mapping.mode: ecs` renames OTel fields to Elastic Common
Schema names on the way out. This is the vocabulary you query in:

| OTel concept | ECS field in Elasticsearch | Example |
| --- | --- | --- |
| record body | `message` | `listed items` |
| `severity_text` (after transform) | `log.level` | `error` |
| resource `service.name` | `service.name` | `go-service` |
| resource `deployment.environment` | `deployment.environment` | `demo` |
| trace context | `trace.id`, `span.id` | `4bf92f3577b34da6…` |
| observed timestamp | `@timestamp` | `2026-08-15T14:32:07.412Z` |
| record attributes | `attributes.*` / flattened | `count`, `endpoint`, `kind` |

Two naming conventions coexist in this repo and it's worth keeping them
straight: inside the services you'll see `trace_id` / `span_id` (snake case,
in the stdout JSON), while in Elasticsearch and every Grafana query it's
`trace.id` / `span.id` (dotted ECS). Same value, different layer.

---

## Part 2 — Running an investigation

Everything below happens at **http://localhost:3000 → Dashboards → Logs
Overview**. No login; anonymous admin is enabled.

The dashboard is deliberately minimal — two panels and two variables — because
that's the shape most log investigations actually take: *narrow, then read*.

```mermaid
flowchart TD
    Q["<b>A question</b><br/>'errors spiked at 14:32'<br/>'checkout felt slow'"]
    T["<b>Set the time range</b><br/>bracket the incident, default now-1h"]
    V["<b>Log volume by service</b><br/>stacked bars, terms agg on service.name<br/><i>→ which service, which minute?</i>"]
    F["<b>Narrow with the variables</b><br/>Service = the suspect<br/>Severity = error (or warn)"]
    L["<b>Logs panel</b><br/>raw stream, limit 500<br/><i>→ read the actual messages</i>"]
    X["<b>Expand a record</b><br/>copy trace.id"]
    TR["<b>Explore → trace.id:'…'</b><br/>every record from that one request,<br/>across services, in order"]
    PGQ["<b>Cross to the DB tier</b><br/>Service = postgres, same time window<br/>message:duration"]
    ANS["<b>Answer</b>"]

    Q --> T --> V --> F --> L --> X --> TR --> ANS
    L --> PGQ --> ANS

    classDef step fill:#1f6feb22,stroke:#1f6feb
    classDef out fill:#3fb95022,stroke:#3fb950
    class T,V,F,L,X,TR,PGQ step
    class Q,ANS out
```

### Step 0: the question

An analysis starts with a claim you can falsify. "Something's wrong" isn't
one. "The Go service returned 500s between 14:30 and 14:35" is. The two
dashboard variables map directly onto the two things you almost always know at
the start: **which component** and **how bad**.

### Step 1: orient on the volume panel

The **Log volume by service** panel is a `count` metric bucketed by a
`date_histogram` on `@timestamp`, split by a `terms` aggregation on
`service.name` (top 10, `min_doc_count: 0`). Read it for **shape**, not for
content:

| What you see | What it usually means |
| --- | --- |
| A spike in one service's band | That service is retrying, erroring in a loop, or got a traffic surge |
| A spike in the `postgres` band | Slow queries or DB errors — check the app band at the same minute |
| A band goes to **zero** | The service crashed, or it can't reach the collector. Both are serious; log silence is a signal |
| Everything rises together | Upstream traffic surge, not a bug |

`min_doc_count: 0` matters here — it's what makes an outage render as a
visible gap rather than the series quietly disappearing.

### Step 2: narrow to the signal

Set **Service** to the suspect and **Severity** to `error`. Both variables are
multi-select and both feed one Lucene query on the Logs panel:

```
service.name:($service) AND log.level:($severity)
```

This is exact-match on two `keyword` fields — fast, and it only works because
the index template pinned those types before the first document was indexed
(see [architecture → es-init](architecture.md#elasticsearch--es-init)).

Read the messages. In this demo the ERROR records carry
`endpoint` and `kind` attributes; in a real service this is where your
structured attributes earn their keep.

### Step 3: pivot to the trace

Expand any application log line in the Logs panel. Every record from
`go-service` and `python-service` carries `trace.id` and `span.id`, because
each request is wrapped in a real recording span (`otelhttp` in Go,
`FastAPIInstrumentor` in Python) even though **no span is ever exported** —
the `TracerProvider` has no exporter, only `AlwaysSample`. You get correlation
IDs without running a tracing backend.

Copy the `trace.id` and query it in **Explore → Elasticsearch**:

```
trace.id:"4bf92f3577b34da6a3ce929d0e0e4736"
```

Sorted by `@timestamp` ascending, that's the complete log narrative of one
request: entry, the work it did, and the failure — including records emitted
by libraries you never instrumented, because both services bridge the **root**
logger.

### Step 4: cross the tier boundary

Postgres records have no `trace.id`, so the trace pivot stops at the database
edge. Cross it on time instead:

1. Note the `@timestamp` of the last application record before the failure.
2. Set **Service** = `postgres`, clear the severity filter.
3. Narrow the time range to ±10 seconds around that timestamp.

If a slow query or a DB error caused the application symptom, it's in that
window. `message:duration` isolates the slow-query lines specifically — those
are the ones `log_min_duration_statement=500` produced, and their message text
carries the actual duration and the statement.

### Worked example: the slow endpoint

Run `make traffic` (or `curl localhost:8000/slow`) and follow it end to end:

| # | Action | What you should see |
| --- | --- | --- |
| 1 | Volume panel, last 15 min | A bump in both the `python-service` and `postgres` bands, same bucket |
| 2 | Service = `python-service`, Severity = `warn` | `served deliberately slow request` |
| 3 | Expand it | `trace.id`, `span.id`, `service.name: python-service` |
| 4 | Explore → `trace.id:"<that id>"` | The FastAPI request's records — and **no** Postgres record, confirming the trace boundary |
| 5 | Service = `postgres`, same ±10 s window | `duration: 8xx.x ms  statement: SELECT pg_sleep(0.8)` |
| 6 | Conclusion | The app-level warning and the DB-level slow query are the same event, seen from two tiers |

That last step is the whole point of centralizing: the application log tells
you *that* it was slow, and the database log — which the application never
saw — tells you *why*.

### Query cookbook

Use these in **Explore → Elasticsearch** with the Lucene query type.

| Goal | Query |
| --- | --- |
| All errors, any service | `log.level:error` |
| One service | `service.name:"python-service"` |
| Errors from the Go service | `service.name:"go-service" AND log.level:error` |
| Postgres slow queries | `service.name:"postgres" AND message:duration` |
| Follow one request | `trace.id:"<id>"` |
| One span only | `span.id:"<id>"` |
| Everything except health checks | `NOT message:"health check"` |
| The demo error endpoints | `message:"deliberate error endpoint invoked"` |
| Anything at warn or worse | `log.level:(warn OR error)` |
| One environment | `deployment.environment:demo` |

Straight from the shell, bypassing Grafana entirely:

```bash
# count errors per service in the last 15 minutes
curl -s 'http://localhost:9200/logs-*/_search' -H 'Content-Type: application/json' -d '{
  "size": 0,
  "query": { "bool": { "filter": [
    { "term":  { "log.level": "error" } },
    { "range": { "@timestamp": { "gte": "now-15m" } } }
  ]}},
  "aggs": { "by_service": { "terms": { "field": "service.name" } } }
}' | python3 -m json.tool

# the 5 most recent records for one trace
curl -s 'http://localhost:9200/logs-*/_search' -H 'Content-Type: application/json' -d '{
  "size": 5,
  "sort": [{ "@timestamp": "asc" }],
  "query": { "term": { "trace.id": "PASTE_TRACE_ID" } }
}' | python3 -m json.tool
```

---

## No data loss on SIGTERM

The async batch processor is what keeps logging off the request path, and it's
also the one place records can be lost: anything still in the queue when the
process dies is gone. Both services close that gap explicitly, and
`make test-shutdown` proves it.

```mermaid
sequenceDiagram
    autonumber
    participant T as test-shutdown-flush.sh
    participant S as go-service / python-service
    participant OC as otel-collector
    participant ES as elasticsearch

    T->>S: GET /error?msg=flush-test-<stamp>
    Note over S: ERROR record enters the batch queue.<br/>Export timer will not fire for up to 1s.
    S-->>T: 500
    T->>S: docker compose stop  (SIGTERM, immediately)
    Note over S: well inside the 1s window —<br/>a naive service loses the record here
    activate S
    S->>S: 1. drain the HTTP server (Shutdown)
    S->>S: 2. log "… shutting down, flushing logs"
    S->>S: 3. loggerProvider.Shutdown()
    Note over S: Shutdown() forces the batch processor<br/>to export everything queued, then closes it
    S->>OC: OTLP export (sentinel + shutdown record)
    deactivate S
    OC->>ES: bulk index
    loop up to 20 × 2s
        T->>ES: _refresh, then match_phrase on each of 4 phrases
        ES-->>T: counts
    end
    Note over T: RESULT: PASS — all 4 records present
    T->>S: docker compose start (restore the demo)
```

The ordering in the shutdown handler is not arbitrary:

1. **Drain HTTP first.** Stop accepting new work before you tear down the
   logger, or in-flight requests will try to log through a closed provider.
2. **Log the shutdown record second.** It's the last thing that enters the
   queue, and it doubles as a marker of a clean exit — its *absence* in
   Elasticsearch means the process was killed, not stopped.
3. **`Shutdown()` the provider last.** It flushes and closes; anything logged
   after this point is lost.

Both services get 15 s (`stop_grace_period`) before Docker escalates to
SIGKILL, against a 10 s internal shutdown timeout in the Go service.

The test checks four phrases, not two: the sentinel from each service (proving
a queued record survived) **and** each service's shutdown record (proving the
flush ran in the right order). Go's version lives in `main.go:113-133`;
Python's is the `finally` block of the `lifespan` context manager in
`main.py:27-30`, which works because the Dockerfile uses `exec` form so uvicorn
is PID 1 and receives SIGTERM directly.

---

## When the flow breaks

Work down the pipeline in order — the first check that fails localizes the
problem.

| Symptom | Check | Likely cause |
| --- | --- | --- |
| No logs at all in Grafana | `curl -s localhost:9200/logs-*/_count` | If 0, the problem is upstream of ES; if >0, it's the datasource or the time range |
| Nothing from one service | `docker compose logs <service>` | The service is crash-looping, or `OTEL_EXPORTER_OTLP_ENDPOINT` is wrong |
| Records exist but the service filter is empty | `curl -s 'localhost:9200/logs-*/_mapping' \| grep -A2 '"name"'` | `service.name` mapped as `text` — the index template didn't apply. `make clean && make demo` |
| Severity filter matches nothing | Inspect `log.level` on a raw doc | `transform/severity` isn't in the pipeline, or the record has an unmapped severity |
| No `postgres` logs | `docker compose exec otel-collector ls -l /var/log/postgresql` | Permission denied (collector not running as root), or Postgres isn't writing `jsonlog` |
| Postgres logs appear but slow queries don't | `docker compose exec postgres psql -U demo -d demo -c 'SHOW log_min_duration_statement'` | Threshold too high, or the query genuinely isn't slow |
| Records lag by tens of seconds | `docker compose logs otel-collector \| grep -i 'retry\|refused\|429'` | Elasticsearch is rejecting writes; the exporter is backing off and the sending queue is filling |
| Logs stop after a restart | `docker compose logs otel-collector \| head -50` | Collector failed its config parse; it exits rather than running degraded |

Useful one-liners:

```bash
docker compose ps                      # who's actually up and healthy
docker compose logs -f otel-collector  # the debug exporter prints ingest counts
curl -s 'localhost:9200/logs-*/_count' # total documents indexed
curl -s 'localhost:9200/_cat/indices/logs-*?v'   # index size and health
make clean && make demo                # nuclear option: fresh volumes, re-run template
```

---

**Back to:** [Architecture](architecture.md) · [README](../README.md)
