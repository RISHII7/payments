# Services

Payments is six long-running Go services plus a handful of command-line tools, all built from one Go module (`github.com/RISHII7/payments`) and one [Dockerfile](../../Dockerfile). Each service owns its own Postgres database, talks to the others over HTTP, gRPC or NATS JetStream, and is started from `cmd/<service>/main.go`. This page is the map; each service has a deep-dive page of its own.

- [At a glance](#at-a-glance)
- [Who calls whom](#who-calls-whom)
- [Shared shape of every service](#shared-shape-of-every-service)
- [Deep dives](#deep-dives)

## At a glance

| Service | Role | Ports (listener: auth) | Database | Depends on | Consumes | Publishes |
|---|---|---|---|---|---|---|
| [gateway](gateway.md) | The only internet-facing service. Routes, authenticates, rate-limits, translates REST to the wallet's gRPC. Holds no business rules. | `8080` public HTTP: JWT on private routes · `9080` metrics/probes: none · `9088` internal: mTLS `ops` | none | auth, wallet (gRPC + REST), transfer, webhook, Redis | — | — |
| [auth](auth.md) | Users, passwords (argon2id), Ed25519-signed access tokens, rotating refresh tokens, roles. | `8082` HTTP: public + JWT for `/v1/auth/me` · `9082` internal: mTLS `notification` | `auth` | Postgres | — | — |
| [wallet](wallet.md) | The double-entry ledger: wallets, balances, deposits, holds, FX conversions, statements, reconciliation. Source of truth for money. | `8081` HTTP: JWT · `9081` gRPC: mTLS + JWT · `9091` internal: mTLS `ops` | `wallet` | Postgres, NATS, Redis (optional) | — | `WALLET` stream |
| [transfer](transfer.md) | Runs each transfer as a saga (hold → capture / release) with risk screening and manual review. | `8083` HTTP: JWT · `9083` internal: mTLS `ops` + JWT role `reviewer` | `transfer` | Postgres, wallet gRPC, NATS, Redis | — | `TRANSFER` stream |
| [notification](notification.md) | Emails users about their money, once per event, with a dead-letter table and replay. | `8084` HTTP: probes and metrics only | `notification` | Postgres, NATS, auth internal API, SMTP | `TRANSFER`, `WALLET` | — |
| [webhook](webhook.md) | Delivers signed transfer events to merchants' servers, with retries, a delivery log and replay. | `8085` HTTP: JWT | `webhook` | Postgres, NATS | `TRANSFER` | — |

Command-line tools (`devca`, `eventlog`, `webhook-receiver`, `chaos`) are covered in [tools.md](tools.md).

## Who calls whom

```mermaid
flowchart LR
    client["Client app"] -->|HTTPS| gw[gateway :8080]
    gw -->|HTTP| auth[auth :8082]
    gw -->|"gRPC + mTLS"| walletg["wallet gRPC :9081"]
    gw -->|HTTP| walletr["wallet REST :8081"]
    gw -->|HTTP| tr[transfer :8083]
    gw -->|HTTP| wh[webhook :8085]
    tr -->|"gRPC + mTLS HoldService"| walletg
    walletr --- wdb[("wallet DB")]
    walletg --- wdb
    tr --- tdb[("transfer DB")]
    auth --- adb[("auth DB")]
    wh --- whdb[("webhook DB")]
    walletg -->|"outbox relay"| nats[("NATS JetStream")]
    tr -->|"outbox relay"| nats
    nats -->|"WALLET, TRANSFER"| notif[notification :8084]
    nats -->|TRANSFER| wh
    notif -->|"HTTPS + mTLS"| authi["auth internal :9082"]
    notif -->|SMTP| mail["Mail server"]
    wh -->|"signed HTTPS POST"| merchant["Merchant server"]
    ops["Ops tools"] -->|mTLS| walleti["wallet internal :9091"]
    ops -->|"mTLS + reviewer JWT"| tri["transfer internal :9083"]
```

The whole-system view, with infrastructure and trust boundaries, is in [architecture/overview.md](../architecture/overview.md). End-to-end sequences are in [architecture/flows.md](../architecture/flows.md).

## Shared shape of every service

Every service's `main.go` follows the same pattern, built from the packages under [`internal/platform`](../../internal/platform):

1. **Flags.** `-healthcheck` (Docker's health check: the binary calls its own `/readyz` with [`health.Probe`](../../internal/platform/health/health.go) and exits) and, for services with a database, `-migrate` (apply embedded migrations as the owner role, print the schema version, exit). Notification also has `-replay-dead-letters`.
2. **Configuration** from environment variables via [`config.Env`](../../internal/platform/config/config.go), which collects *every* problem and reports them all at once; a bad config exits with status 2 before any logger exists.
3. **Logging** with `log/slog` ([`logging`](../../internal/platform/logging/logging.go)): text in development, JSON in production, every line tagged with `service`, `version`, `request_id`, `user_id`, `trace_id` and `span_id` when known.
4. **Tracing** with OpenTelemetry ([`telemetry`](../../internal/platform/telemetry/telemetry.go)): on only when `OTEL_EXPORTER_OTLP_ENDPOINT` is set; 100% sampling in development, 10% parent-based in production.
5. **Probes**: `GET /healthz` (liveness, checks nothing) and `GET /readyz` (readiness, runs the service's checks within 2 s, returns `503 draining` during shutdown). `GET /metrics` for Prometheus.
6. **HTTP middleware**, outermost first: `httpx.Observe` (trace + `http_request_duration_seconds`), `httpx.RequestID`, `httpx.AccessLog`, `httpx.Recover`. Errors become one JSON shape (see [api/errors.md](../api/errors.md)).
7. **Graceful shutdown** on SIGINT/SIGTERM: readiness fails first (`<SVC>_DRAIN_DELAY`, 5 s in Helm), servers drain within `<SVC>_SHUTDOWN_TIMEOUT` (10 s), background workers stop after the servers, connections close last, buffered spans flush at the very end.

Every service's configuration is listed in its own page and collected in [operations/configuration.md](../operations/configuration.md).

## Deep dives

- [gateway.md](gateway.md): routing table, middleware chain, rate limiting, CORS, gRPC translation.
- [auth.md](auth.md): password hashing, JWTs, refresh token rotation and reuse detection, roles.
- [wallet.md](wallet.md): ledger, holds, FX, idempotency, statements, reconciliation, outbox.
- [transfer.md](transfer.md): the saga orchestrator, state machine, risk engine, manual review.
- [notification.md](notification.md): event consumers, exactly-once emails, dead letters.
- [webhook.md](webhook.md): fan-out, delivery worker, retry schedule, SSRF protection, signing.
- [tools.md](tools.md): development CA, event log, sample webhook receiver, chaos game day.
