# Observability

Payments is instrumented in three ways. **Structured logs** go through `log/slog`. **Prometheus metrics** cover the RED signals plus business, reliability and database-pool health. **OpenTelemetry distributed traces** follow one request across HTTP, gRPC, Postgres, the transactional outbox, NATS JetStream and the background sagas and consumers. This page lists every log field, every metric (with suggested alerts), every span the code creates, the Grafana dashboard panel by panel, profiling with pprof over mTLS, and query statistics with `pg_stat_statements`.

## Contents

- [Data flow](#data-flow)
- [Local tooling URLs](#local-tooling-urls)
- [Logs](#logs)
- [Metrics](#metrics)
- [Traces](#traces)
- [Grafana dashboard](#grafana-dashboard)
- [Useful PromQL](#useful-promql)
- [Suggested alerting rules](#suggested-alerting-rules)
- [Profiling with pprof](#profiling-with-pprof)
- [Database query statistics](#database-query-statistics)
- [Correlating a single transfer end to end](#correlating-a-single-transfer-end-to-end)
- [Gaps](#gaps)

---

## Data flow

```mermaid
flowchart LR
    SVC["Six services: gateway :9080, wallet to webhook :8081-8085"]
    SVC -->|"stdout JSON or text"| LOGS["Container logs, docker compose logs or kubectl logs"]
    SVC -->|"OTLP HTTP :4318, batched spans"| J["Jaeger :16686"]
    P["Prometheus :9090, scrape every 5s"] -->|"GET /metrics"| SVC
    G["Grafana :3000"] -->|"PromQL"| P
    G -->|"trace search"| J
    PG["Postgres, pg_stat_statements"] -->|"make slow-queries"| OP["Operator"]
    OPS["ops mTLS certificate"] -->|"pprof over 9088, 9091, 9083"| SVC
```

---

## Local tooling URLs

| Tool | URL | Notes |
|---|---|---|
| Grafana | http://localhost:3000 | Anonymous admin, no login (development only). Datasources and the **Payments** dashboard are provisioned from files. |
| Prometheus | http://localhost:9090 | Scrapes every 5s ([`prometheus.yml`](../../deploy/prometheus/prometheus.yml)) |
| Jaeger | http://localhost:16686 | OTLP in on 4317 (gRPC) / 4318 (HTTP). Traces are kept in memory. |
| Mailpit | http://localhost:8025 | Every email the notification service sends |
| NATS monitoring | http://localhost:8222 | `/jsz`, `/connz`, `/healthz` |
| Toxiproxy API | http://localhost:8474 | Chaos profile only |

---

## Logs

Set up in [`internal/platform/logging`](../../internal/platform/logging/logging.go). Every service installs its logger as `slog.SetDefault`, so library code that calls `slog.InfoContext` gets the same handler.

| Format | When | Shape |
|---|---|---|
| `text` | default in development | `time=14:03:22.120 level=INFO msg=request service=wallet ...` (time of day only) |
| `json` | default in production, forced in Compose and Helm | One JSON object per line, full RFC 3339 time |

### Fields

| Field | Added by | When present |
|---|---|---|
| `time`, `level`, `msg` | slog | always |
| `service`, `version` | `logging.New` | always |
| `request_id` | `httpx.RequestID` / `grpcx.RequestID` | inside any request. Taken from `X-Request-ID` if valid (≤ 64 chars of `[A-Za-z0-9_-]`), otherwise generated. |
| `user_id` | `authn.Require` / `UnaryInterceptor` | authenticated requests |
| `peer` | `mtls.Allow` / `mtls.Authorize` | mTLS calls: the caller's certificate name |
| `trace_id`, `span_id` | `contextHandler` | whenever the context has a valid span |
| `stream`, `seq`, `delivery` | notification consumer | per NATS message |
| `transfer`, `step` | saga orchestrator | per saga step |
| `delivery`, `attempt`, `status` | webhook worker | per delivery attempt |

### Standard log lines

| `msg` | Level | Fields | Source |
|---|---|---|---|
| `request` | INFO, or ERROR when status ≥ 500 | `method`, `path`, `status`, `duration`, `bytes` | `httpx.AccessLog` |
| `rpc` | INFO, or ERROR for `Internal`/`Unknown` | `method`, `code`, `duration` | `grpcx.Log` |
| `panic recovered` | ERROR | `panic`, `stack` | `httpx.Recover`, `grpcx.Recover` |
| `request failed` / `rpc failed` | ERROR | `err` (the internal cause; clients only see `internal server error`) | `httpx.Error`, `grpcx.Errors` |
| `access token refused` | INFO | `err` (why) | authn |
| `caller refused` | WARN | `peer`, `path`/`method` | mtls: misconfiguration or probing |
| `step succeeded` / `step rejected` / `step failed, retrying` | INFO / WARN / WARN | `state`, `reason`, `attempt`, `in`, `err` | saga |
| `ledger discrepancy` | ERROR | `check`, `ref`, `currency`, `expected`, `actual` | reconciliation |
| `notification failed for good: dead letter` | ERROR | `err` | notification |
| `webhook failed` / `webhook delivered` | WARN / INFO | `state`, `retry_in_s`, `ms` | webhook worker |
| `refresh token reused, family revoked` | WARN | `user_id`, `family_id`, `revoked` | auth: possible token theft |
| `rate limiter unavailable, request allowed` | WARN | `err` | gateway (fails open) |
| `velocity unavailable` | WARN | `transfer`, `err` | transfer (sends to review) |
| `outbox relay: publish failed, will retry` | WARN | `err` | outbox relay |

**Quiet endpoints:** `/healthz`, `/readyz` and `/metrics` are excluded from the access log, from tracing and from the HTTP histogram, so machine polling does not drown real traffic.

**What is never logged:** request bodies, passwords, tokens and SQL arguments. Token failures log the reason server-side but give the client only `invalid or expired access token`.

```bash
docker compose --profile app logs -f transfer | jq -c 'select(.level=="WARN" or .level=="ERROR")'
docker compose --profile app logs gateway wallet transfer | grep '"request_id":"alice-pays-bob"'
```

---

## Metrics

Every service serves `GET /metrics` (the gateway on its separate port `:9080`) with the default Go and process collectors (`go_*`, `process_*`) plus the metrics below. Prometheus adds a `service` label from the scrape config.

### HTTP (RED)

| Metric | Type | Labels | Exposed by | Meaning |
|---|---|---|---|---|
| `http_request_duration_seconds` | histogram, buckets 1ms…10s | `method`, `route` (pattern like `/v1/wallets/{id}`, or `unmatched`), `code` | every HTTP server (`httpx.Observe`) | Count gives rate, the `code` label gives errors, and the buckets give latency |

Routes are labelled by **pattern, never path**, so there is one series per route and not one per wallet ID.

### Business and saga

| Metric | Type | Labels | Exposed by | Meaning | Suggested alert |
|---|---|---|---|---|---|
| `transfers_finished_total` | counter | `state` = `completed`/`failed`/`reversed` | transfer | Sagas that reached a final state | `reversed` or `failed` rate unusually high |
| `transfer_step_retries_total` | counter | `step` = `hold`/`review`/`capture`/`release` | transfer | Saga steps that failed transiently and will be retried | sustained rate > 0 (wallet unreachable or slow) |
| `risk_decisions_total` | counter | `decision` = `allow`/`review`/`deny` | transfer | Risk engine outcomes | `review` spike (Redis down sends everything to review) |

All series are pre-initialised to zero so `increase()` sees the first event.

### Reliability

| Metric | Type | Labels | Exposed by | Meaning | Suggested alert |
|---|---|---|---|---|---|
| `outbox_pending_events` | gauge (queried at scrape) | – | wallet, transfer | Unpublished outbox rows | growing for > 5 min |
| `outbox_lag_seconds` | gauge | – | wallet, transfer | Age of the oldest unpublished event | > 60s warning, > 300s critical (the reconciliation also flags > 300s) |
| `notification_dead_letters_total` | counter | – | notification | Messages given up on and written to `dead_letters` | any increase |
| `webhook_attempts_total` | counter | `state` = `succeeded`/`pending` (will retry)/`failed` (gave up) | webhook | Delivery attempts by outcome | `failed` increase |
| `job_runs_total` | counter | `job`, `status` = `succeeded`/`failed` | wallet | Scheduled job runs | any `failed` |
| `jobs_leader` | gauge 0/1 | – | wallet | 1 on the replica holding the advisory lock | `sum(jobs_leader) != 1` for 2 min |
| `reconciliation_discrepancies` | gauge (from `job_runs`) | – | wallet | Discrepancies in the last successful reconciliation. `NaN` = unknown. | **> 0: page someone** |

Gauges computed by querying Postgres return `NaN` when the query fails. "Unknown" is never reported as zero.

### Database pools

Registered by `postgres.RegisterMetrics(name, pool)` in **wallet** (`pool="main"` and `pool="reports"`) and **transfer** (`pool="main"`). Auth, notification and webhook do not export pool metrics.

| Metric | Type | Meaning |
|---|---|---|
| `db_pool_max_conns` | gauge | Pool cap (`*_DB_MAX_CONNS`, `WALLET_DB_REPORT_CONNS`) |
| `db_pool_acquired_conns` | gauge | Connections in use now |
| `db_pool_acquires_total` | counter | Connections handed out |
| `db_pool_waits_total` | counter | Acquires that had to wait because every connection was busy |
| `db_pool_wait_seconds_total` | counter | Total time spent waiting for a connection |

A rising `db_pool_wait_seconds_total{pool="main"}` means requests queue for connections, which no query timing shows. The `reports` pool is a **bulkhead**: month-end report load saturates `pool="reports"` and leaves `pool="main"` free for payments.

### What has no metric

- gRPC calls: these are traced, but there is no RPC histogram.
- Notifications sent (only dead letters are counted).
- Rate-limit rejections (visible as `code="429"` in `http_request_duration_seconds` on the gateway).
- Idempotency replays.

---

## Traces

Set up in [`internal/platform/telemetry`](../../internal/platform/telemetry/telemetry.go).

| Setting | Value |
|---|---|
| Exporter | OTLP over HTTP, enabled only when `OTEL_EXPORTER_OTLP_ENDPOINT` is set |
| Propagation | W3C `traceparent`/`tracestate` plus `baggage` (always on, even with export off) |
| Sampling | `ParentBased(TraceIDRatioBased)`: 1.0 in development, 0.1 in production. The decision is made once at the root, so traces are kept whole or not at all. |
| Resource | `service.name`, `service.version`, `deployment.environment.name`, listed explicitly (no auto-detection) |
| Edge | The gateway uses `otelhttp.WithPublicEndpointFn`: a client's trace context is **linked, never continued**, so nobody outside decides what we sample. |

### Spans created

| Span name | Kind | Where | Notes |
|---|---|---|---|
| `GET /v1/wallets/{id}` (method + route) | server | every HTTP service (`httpx.Observe`) | Renamed after routing; attribute `http.route` |
| HTTP client spans | client | gateway reverse proxy (`otelhttp.NewTransport`), notification → auth | Inject `traceparent` upstream |
| `wallet.v1.WalletService/...`, `wallet.v1.HoldService/...` | client / server | `walletclient` (otelgrpc client handler), `grpcx.NewServer` (stats handler) | |
| `CreateTransfer`, `GetAccountBalance`, `BEGIN`, `SELECT`, … | client | every pgx pool (`queryTracer`) | Named from sqlc's `-- name:` comment, otherwise the first SQL word. `db.system.name=postgresql`, `db.query.text` = SQL, **never arguments**. Recorded only inside an existing trace. |
| `saga hold` / `saga review` / `saga capture` / `saga release` | internal | transfer orchestrator | Child of the **request that created the transfer** (context stored in `transfers.trace_context`). Attribute `transfer.id`. |
| `publish <subject>` | producer | outbox relay | Child of the transaction that wrote the event (`outbox.trace_context`). Injects context into NATS message headers. |
| `process <subject>` | consumer | notification | Extracted from NATS headers. One span **per delivery**, so retries show up. |
| `fan out <subject>` | consumer | webhook fan-out | Extracted from NATS headers |
| `smtp send` | client | notification `SMTP.Send` | Manual span; net/smtp has no instrumentation |

### How a trace crosses asynchronous hops

```mermaid
sequenceDiagram
    participant C as Client
    participant G as gateway
    participant T as transfer HTTP
    participant DB as transfer DB
    participant O as orchestrator
    participant W as wallet gRPC
    participant R as outbox relay
    participant N as NATS
    participant NO as notification
    C->>G: POST /v1/transfers
    Note over G: new root span, link to client context
    G->>T: HTTP with traceparent
    T->>DB: INSERT transfers with trace_context
    T-->>C: 202 Accepted
    O->>DB: claim transfer, read trace_context
    Note over O: saga hold span, child of original request
    O->>W: Hold gRPC with traceparent
    O->>DB: advance, outbox row with trace_context
    R->>DB: read outbox row
    Note over R: publish span continues it
    R->>N: PublishMsg with traceparent header
    N->>NO: deliver
    Note over NO: process span, then smtp send
```

One trace in Jaeger therefore shows the API call, every saga step (including retries hours later), the event publication, and the email.

---

## Grafana dashboard

Provisioned from [`deploy/grafana/dashboards/payments.json`](../../deploy/grafana/dashboards/payments.json) ("Payments"). Datasources come from [`datasources.yml`](../../deploy/grafana/provisioning/datasources/datasources.yml): Prometheus (default, uid `prometheus`) and Jaeger (uid `jaeger`). Changes to the JSON are picked up within 10 s.

| # | Panel | Type | PromQL | Read it as |
|---|---|---|---|---|
| 1 | Requests per second | timeseries | `sum by (service) (rate(http_request_duration_seconds_count[1m]))` | Traffic per service |
| 2 | Server errors per second | timeseries | `sum by (service) (rate(http_request_duration_seconds_count{code=~"5.."}[1m]))` | Should be flat at 0 |
| 3 | p99 latency by route | timeseries | `histogram_quantile(0.99, sum by (le, route) (rate(http_request_duration_seconds_bucket[1m])))` | Tail latency per endpoint |
| 4 | Transfers finished, last 5 minutes | timeseries | `sum by (state) (increase(transfers_finished_total[5m]))` | completed vs failed vs reversed |
| 5 | Saga step retries, last 5 minutes | timeseries | `sum by (step) (increase(transfer_step_retries_total[5m]))` | Non-zero means a dependency is flaky |
| 6 | Outbox lag | timeseries | `max by (service) (outbox_lag_seconds)` | Seconds; should hover near 0 |
| 7 | Dead letters | stat | `sum(notification_dead_letters_total)` | Should be 0 |
| 8 | Discrepancies | stat | `max(reconciliation_discrepancies)` | Must be 0 |

Generate traffic so the panels have something to show:

```bash
./scripts/traffic.sh        # one user, balance twice a second (needs jq)
make loadtest               # k6: 40 transfers/s, see testing.md
```

---

## Useful PromQL

```promql
# Error ratio of the public API
sum(rate(http_request_duration_seconds_count{service="gateway",code=~"5.."}[5m]))
  / sum(rate(http_request_duration_seconds_count{service="gateway"}[5m]))

# p95 of POST /v1/transfers at the edge
histogram_quantile(0.95, sum by (le) (rate(http_request_duration_seconds_bucket{service="gateway",route="/v1/transfers",method="POST"}[5m])))

# Rate-limited requests per second
sum(rate(http_request_duration_seconds_count{service="gateway",code="429"}[1m]))

# Share of transfers that end reversed
sum(rate(transfers_finished_total{state="reversed"}[15m])) / sum(rate(transfers_finished_total[15m]))

# Share of risk decisions sent to review
sum(rate(risk_decisions_total{decision="review"}[15m])) / sum(rate(risk_decisions_total[15m]))

# Average wait for a DB connection, per pool
rate(db_pool_wait_seconds_total[5m]) / clamp_min(rate(db_pool_waits_total[5m]), 1)

# Pool saturation
db_pool_acquired_conns / db_pool_max_conns

# Webhook success ratio
sum(rate(webhook_attempts_total{state="succeeded"}[15m])) / sum(rate(webhook_attempts_total[15m]))

# Exactly one leader
sum(jobs_leader)
```

---

## Suggested alerting rules

> **Suggested only.** These rules are **not in the repository**. Prometheus has no `rule_files` configured and there is no Alertmanager. Tune the thresholds to your traffic.

```yaml
groups:
  - name: payments
    rules:
      - alert: LedgerDiscrepancy
        expr: max(reconciliation_discrepancies) > 0
        labels: { severity: page }
        annotations:
          summary: "Reconciliation found {{ $value }} discrepancies"
          runbook: docs/operations/runbook.md#reconciliation-discrepancies
      - alert: ReconciliationUnknown
        expr: absent(reconciliation_discrepancies) or max(reconciliation_discrepancies) != max(reconciliation_discrepancies)  # NaN
        for: 30m
        labels: { severity: ticket }
      - alert: ReconciliationJobFailed
        expr: increase(job_runs_total{job="reconcile",status="failed"}[1h]) > 0
        labels: { severity: ticket }
      - alert: NoJobLeader
        expr: sum(jobs_leader) != 1
        for: 2m
        labels: { severity: ticket }
      - alert: OutboxLagging
        expr: max by (service) (outbox_lag_seconds) > 60
        for: 5m
        labels: { severity: page }
        annotations:
          runbook: docs/operations/runbook.md#outbox-lag-growing
      - alert: DeadLetters
        expr: increase(notification_dead_letters_total[15m]) > 0
        labels: { severity: ticket }
      - alert: WebhookDeliveriesFailing
        expr: increase(webhook_attempts_total{state="failed"}[1h]) > 0
        labels: { severity: ticket }
      - alert: SagaRetriesSustained
        expr: sum(rate(transfer_step_retries_total[5m])) > 0.5
        for: 10m
        labels: { severity: page }
      - alert: GatewayErrorRate
        expr: |
          sum(rate(http_request_duration_seconds_count{service="gateway",code=~"5.."}[5m]))
            / sum(rate(http_request_duration_seconds_count{service="gateway"}[5m])) > 0.01
        for: 5m
        labels: { severity: page }
      - alert: TransferLatencyHigh
        expr: |
          histogram_quantile(0.99, sum by (le) (rate(http_request_duration_seconds_bucket{service="gateway",route="/v1/transfers"}[5m]))) > 0.5
        for: 10m
        labels: { severity: ticket }
      - alert: DBPoolWaiting
        expr: rate(db_pool_wait_seconds_total{pool="main"}[5m]) > 0.1
        for: 10m
        labels: { severity: ticket }
      - alert: ReviewQueueSpike
        expr: sum(rate(risk_decisions_total{decision="review"}[15m])) / sum(rate(risk_decisions_total[15m])) > 0.2
        for: 15m
        labels: { severity: ticket }
```

---

## Profiling with pprof

[`internal/platform/debug`](../../internal/platform/debug/debug.go) serves `net/http/pprof` under `/internal/debug/pprof/`, **only** behind `mtls.Allow("ops")` on an internal mTLS port:

| Service | Port | Certificate name to dial |
|---|---|---|
| gateway | 9088 | `gateway` |
| wallet | 9091 | `wallet` |
| transfer | 9083 | `transfer` |

Auth, notification and webhook do not serve pprof.

The server's certificate is issued for its service name, so dial that name and map it to localhost with `--connect-to`:

```bash
OPS="--cacert secrets/tls/ops/ca.pem --cert secrets/tls/ops/cert.pem --key secrets/tls/ops/key.pem"

# 30-second CPU profile of the wallet
curl -s $OPS --connect-to wallet:9091:localhost:9091 \
  "https://wallet:9091/internal/debug/pprof/profile?seconds=30" -o wallet-cpu.pprof
go tool pprof -http=:0 wallet-cpu.pprof

# Heap allocations of the gateway
curl -s $OPS --connect-to gateway:9088:localhost:9088 \
  "https://gateway:9088/internal/debug/pprof/allocs" -o gateway-allocs.pprof

# Goroutine dump of the transfer service (text)
curl -s $OPS --connect-to transfer:9083:localhost:9083 \
  "https://transfer:9083/internal/debug/pprof/goroutine?debug=2" | less

# 5-second execution trace
curl -s $OPS --connect-to wallet:9091:localhost:9091 \
  "https://wallet:9091/internal/debug/pprof/trace?seconds=5" -o wallet.trace
go tool trace wallet.trace
```

A request without the ops certificate gets a TLS handshake failure. A request with another service's certificate gets `403 forbidden` and a `caller refused` log line.

---

## Database query statistics

Postgres loads `pg_stat_statements` (`shared_preload_libraries` in Compose and kind), and [`02-extensions.sql`](../../deploy/postgres/02-extensions.sql) creates the extension.

```bash
make slow-queries                                   # top 8 by mean time, all databases
docker compose exec -T postgres psql -U payments -c "SELECT pg_stat_statements_reset()"   # start counting again
```

Use `loadtest/statement.sql` to `EXPLAIN (ANALYZE, BUFFERS)` the statement queries against a million-entry history. See [testing.md](../development/testing.md#load-testing).

---

## Correlating a single transfer end to end

```mermaid
flowchart TD
    A["Client sends X-Request-ID: alice-pays-bob"] --> B["gateway access log, request_id, trace_id"]
    B --> C["Jaeger: search by trace_id, or service=gateway operation=POST /v1/transfers"]
    C --> D["saga spans with transfer.id"]
    D --> E["SQL: transfer_steps and risk_decisions, for transfer.id"]
    E --> F["wallet: holds row id = transfer id"]
    F --> G["notification logs: stream, seq, Mailpit message, Message-ID = event id"]
    F --> H["webhook delivery log, GET /v1/webhooks/deliveries"]
```

```sql
-- transfer DB: the saga's whole history
SELECT step, outcome, detail, created_at FROM transfer_steps WHERE transfer_id = '<id>' ORDER BY id;
SELECT decision, reasons, decided_by, note, created_at FROM risk_decisions WHERE transfer_id = '<id>' ORDER BY id;
-- wallet DB: the money
SELECT status, amount, settled_to, created_at, settled_at FROM holds WHERE id = '<id>';
```

---

## Gaps

- No alert rules, Alertmanager or recording rules in the repository.
- Prometheus targets are static `host.docker.internal` addresses: no Kubernetes service discovery.
- No gRPC metrics. Webhook worker deliveries are not traced (the client is not instrumented).
- No log shipping or aggregation config. Logs go to stdout only.
- Jaeger stores traces in memory only.

Related: [runbook.md](runbook.md) · [configuration.md](configuration.md) · [reliability patterns](../architecture/reliability.md)
