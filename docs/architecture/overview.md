# Architecture overview

Payments is a set of six Go services behind one gateway. Each service owns its own PostgreSQL database; they call each other synchronously over gRPC and HTTP where an answer is needed now, and tell each other what happened asynchronously through NATS JetStream, fed by transactional outboxes. Users are authenticated by Ed25519-signed JWTs that every service verifies on its own; services are authenticated by mTLS certificates that name them. This document is the map: the context, the containers, how every pair talks, which ports exist, how the repository is laid out, how a service is layered inside, and which technologies it all stands on.

## Contents

1. [Architecture style](#1-architecture-style)
2. [System context](#2-system-context)
3. [Containers](#3-containers)
4. [Communication matrix](#4-communication-matrix)
5. [Port map](#5-port-map)
6. [Trust boundaries](#6-trust-boundaries)
7. [Synchronous and asynchronous paths](#7-synchronous-and-asynchronous-paths)
8. [Data ownership](#8-data-ownership)
9. [Inside a service](#9-inside-a-service)
10. [Shared platform packages](#10-shared-platform-packages)
11. [Process lifecycle](#11-process-lifecycle)
12. [Deployment views](#12-deployment-views)
13. [Repository layout](#13-repository-layout)
14. [Technology stack](#14-technology-stack)
15. [Design principles and decisions](#15-design-principles-and-decisions)
16. [Known gaps](#16-known-gaps)

## 1. Architecture style

| Aspect | Choice | Why (from the code) |
|---|---|---|
| Decomposition | Six services by business capability: gateway, auth, wallet, transfer, notification, webhook | Each owns its data and can fail, scale and deploy alone. |
| Data | Database per service, on one Postgres server, with per-service owner and app roles | "Each service owns its data" ([01-create-databases.sql](../../deploy/postgres/01-create-databases.sql)). |
| Edge | One public gateway; REST + JSON | Holds no business rules: "the services decide everything" ([gateway.go](../../internal/gateway/gateway.go)). |
| Service-to-service | gRPC (wallet) and HTTP, over mTLS for gRPC and internal routes | Typed contract in [wallet.proto](../../proto/wallet/v1/wallet.proto), checked by `buf` for breaking changes. |
| Events | Transactional outbox → NATS JetStream streams `WALLET`, `TRANSFER` → durable consumers | An event exists if and only if its change committed. |
| Long-running work | Orchestrated sagas with a database-backed state machine | Survives crashes; any replica resumes. |
| Money | Double-entry, append-only ledger; integers only | Correctness enforced by the database itself. |
| Ops | Stateless, distroless containers; Compose for development; Helm on Kubernetes | Same images everywhere. |

## 2. System context

```mermaid
flowchart TB
    customer(["Customer, mobile or browser app"])
    merchant(["Merchant server, webhook receiver"])
    reviewer(["Risk reviewer"])
    finance(["Finance team"])
    operator(["Operator / SRE"])

    payments["Payments platform"]

    smtp["Email provider, SMTP"]
    fxprov["FX rate provider"]
    observ["Jaeger, Prometheus, Grafana"]

    customer -->|"REST over HTTPS, JWT"| payments
    merchant -->|"manage endpoints, REST, JWT"| payments
    payments -->|"signed webhooks, HTTPS POST"| merchant
    reviewer -->|"approve or reject, mTLS ops tool"| payments
    finance -->|"trial balance, mTLS ops tool"| payments
    operator -->|"deploy, monitor, replay"| payments
    payments -->|"emails"| smtp
    smtp --> customer
    payments -.->|"rates"| fxprov
    payments -->|"traces, metrics"| observ
    operator --> observ
```

## 3. Containers

```mermaid
flowchart TB
    client(["Clients"])
    merchant(["Merchant receivers"])
    ops(["Ops tools"])

    subgraph edge["Edge"]
        gw["gateway :8080"]
    end

    subgraph svc["Services"]
        auth["auth :8082"]
        wallet["wallet :8081 :9081"]
        transfer["transfer :8083"]
        notif["notification :8084"]
        webhook["webhook :8085"]
    end

    subgraph data["Data and messaging"]
        pg[("PostgreSQL, 5 databases")]
        redis[("Redis")]
        nats[["NATS JetStream"]]
    end

    smtp["SMTP :1025"]

    client --> gw
    gw -->|"HTTP"| auth
    gw -->|"gRPC mTLS"| wallet
    gw -->|"HTTP: statements, FX"| wallet
    gw -->|"HTTP"| transfer
    gw -->|"HTTP"| webhook
    gw --> redis
    transfer -->|"gRPC mTLS HoldService"| wallet
    transfer --> redis
    wallet --> redis
    auth --> pg
    wallet --> pg
    transfer --> pg
    notif --> pg
    webhook --> pg
    wallet -->|"outbox relay"| nats
    transfer -->|"outbox relay"| nats
    nats -->|"durable consumer"| notif
    nats -->|"durable consumer"| webhook
    notif -->|"HTTPS mTLS user lookup"| auth
    notif --> smtp
    webhook -->|"signed POST"| merchant
    ops -->|"trial balance, pprof"| wallet
    ops -->|"reviews, pprof"| transfer
    ops -->|"pprof"| gw
```

Ports in the labels are the main HTTP ports (wallet's gRPC port is 9081); internal mTLS ports are in the [port map](#5-port-map). The observability side, kept apart for legibility:

```mermaid
flowchart LR
    gw["gateway :9080"]
    wallet["wallet :8081"]
    auth["auth :8082"]
    transfer["transfer :8083"]
    notif["notification :8084"]
    webhook["webhook :8085"]
    prom["Prometheus :9090"]
    jaeger["Jaeger :4318"]
    graf["Grafana :3000"]
    prom -.->|"scrape /metrics"| gw
    prom -.->|"scrape /metrics"| wallet
    prom -.->|"scrape /metrics"| auth
    prom -.->|"scrape /metrics"| transfer
    prom -.->|"scrape /metrics"| notif
    prom -.->|"scrape /metrics"| webhook
    gw -->|"OTLP traces"| jaeger
    wallet -->|"OTLP traces"| jaeger
    auth -->|"OTLP traces"| jaeger
    transfer -->|"OTLP traces"| jaeger
    notif -->|"OTLP traces"| jaeger
    webhook -->|"OTLP traces"| jaeger
    graf --> prom
    graf --> jaeger
```

| Container | Responsibility | Owns | Doc |
|---|---|---|---|
| gateway | The only internet-facing service: routing, JWT check, rate limits, CORS, security headers, timeouts, REST↔gRPC translation | nothing (stateless; Redis buckets) | [gateway](../services/gateway.md) |
| auth | Users, passwords, access and refresh tokens, roles, user lookup for notification | `auth` DB | [auth](../services/auth.md) |
| wallet | Ledger, wallets, balances, deposits, holds, FX, statements, trial balance, reconciliation | `wallet` DB, `WALLET` stream | [wallet](../services/wallet.md) |
| transfer | Transfer API, saga orchestration, risk engine, manual review, audit log | `transfer` DB, `TRANSFER` stream | [transfer](../services/transfer.md) |
| notification | Emails about transfers; dead letters and replay | `notification` DB | [notification](../services/notification.md) |
| webhook | Merchant endpoints; fan-out, signing, delivery, retries, replay | `webhook` DB | [webhook](../services/webhook.md) |
| PostgreSQL | System of record for every service | 5 databases | [data model](../data/data-model.md) |
| Redis | Cache and counters only; never the source of truth | | |
| NATS JetStream | Durable event log, 30 days | `WALLET`, `TRANSFER` | [events](../api/events.md) |

## 4. Communication matrix

Every connection in the system. "JWT" means the end user's access token is sent and verified by the callee; "mTLS" means the caller presents a certificate whose single DNS name the callee checks against an allow-list.

| # | Caller | Callee | Protocol | Port | Auth | Purpose |
|---|---|---|---|---|---|---|
| 1 | Client | gateway | HTTP (HTTPS at the load balancer) | 8080 | none on register/login/refresh; JWT elsewhere | Public API |
| 2 | gateway | auth | HTTP reverse proxy | 8082 | JWT forwarded (auth checks `/me`) | Register, login, refresh, logout, me |
| 3 | gateway | wallet | gRPC `WalletService` | 9081 | mTLS (`gateway`) **and** JWT in `authorization` metadata | Create wallet, get, balance, deposit |
| 4 | gateway | wallet | gRPC health | 9081 | mTLS (`gateway`) | Health |
| 5 | gateway | wallet | HTTP reverse proxy | 8081 | JWT | Statements (CSV), FX quotes and conversions |
| 6 | gateway | transfer | HTTP reverse proxy | 8083 | JWT | Create and read transfers |
| 7 | gateway | webhook | HTTP reverse proxy | 8085 | JWT | Endpoints, deliveries, replay |
| 8 | gateway | Redis | RESP | 6379 | none | Token buckets |
| 9 | transfer | wallet | gRPC `HoldService` | 9081 | mTLS (`transfer`), no JWT | Hold, capture, release, describe wallet |
| 10 | transfer | Redis | RESP | 6379 | none | Velocity counters |
| 11 | wallet | Redis | RESP | 6379 | none | Idempotency response cache |
| 12 | wallet | NATS | NATS | 4222 | none | Outbox relay publishes to `wallet.events.>` |
| 13 | transfer | NATS | NATS | 4222 | none | Outbox relay publishes to `transfer.events.>` |
| 14 | NATS | notification | JetStream pull | 4222 | none | `TRANSFER` all, `WALLET` transfer.completed |
| 15 | NATS | webhook | JetStream pull | 4222 | none | `TRANSFER` all |
| 16 | notification | auth | HTTPS | 9082 | mTLS (`notification`) | `GET /internal/users/{id}` |
| 17 | notification | SMTP | SMTP | 1025 | none | Send email |
| 18 | webhook | merchant | HTTP(S) POST | merchant's | HMAC signature | Deliver events |
| 19 | ops tool | wallet | HTTPS | 9091 | mTLS (`ops`) | Trial balance, pprof |
| 20 | ops tool | transfer | HTTPS | 9083 | mTLS (`ops`) **and** JWT with role `reviewer` | Approve/reject reviews |
| 21 | ops tool | transfer, gateway | HTTPS | 9083, 9088 | mTLS (`ops`) | pprof |
| 22 | every service | Postgres | Postgres | 5432 | password, `<svc>_app` role | Own database only |
| 23 | every service | Jaeger | OTLP/HTTP | 4318 | none | Traces |
| 24 | Prometheus | every service | HTTP | 9080, 8081–8085 | none | `/metrics` |

The gRPC authorization table, verbatim from [cmd/wallet/main.go](../../cmd/wallet/main.go):

| gRPC service | Allowed callers | JWT required |
|---|---|---|
| `wallet.v1.WalletService` | `gateway` | yes |
| `wallet.v1.HoldService` | `transfer` | no ("sagas call those for users who may be long gone") |
| `grpc.health.v1.Health` | `gateway`, `transfer` | no |

## 5. Port map

| Service | Public / main HTTP | gRPC | Internal (mTLS) | Metrics and probes | Who may use internal |
|---|---|---|---|---|---|
| gateway | 8080 | | 9088 (pprof) | 9080 | `ops` |
| wallet | 8081 | 9081 (mTLS) | 9091 (trial balance, pprof) | 8081 | `ops` |
| auth | 8082 | | 9082 (`/internal/users/{id}`) | 8082 | `notification` |
| transfer | 8083 | | 9083 (reviews, pprof) | 8083 | `ops` (+ `reviewer` for reviews) |
| notification | 8084 (probes and metrics only) | | | 8084 | |
| webhook | 8085 | | | 8085 | |

Infrastructure (Docker Compose): Postgres 5432, Redis 6379, NATS 4222 (monitoring 8222), Mailpit 1025 SMTP / 8025 UI, Jaeger 4317, 4318, 16686 UI, Prometheus 9090, Grafana 3000, Toxiproxy 8474 API with proxies 18083 (→ transfer) and 19081 (→ wallet gRPC). The example webhook receiver listens on 8090.

Note that the internal ports serve the **same** HTTP mux as the main port, over TLS that requires a client certificate; `mtls.Allow` refuses any request to `/internal/` that didn't arrive with an allowed certificate, so those routes are unreachable on the plain port.

## 6. Trust boundaries

```mermaid
flowchart LR
    subgraph internet["Internet, untrusted"]
        c(["Clients"])
        m(["Merchant receivers"])
    end
    subgraph dmz["Edge"]
        gw["gateway"]
    end
    subgraph cluster["Cluster network, not trusted by itself"]
        a["auth"]
        w["wallet"]
        t["transfer"]
        n["notification"]
        h["webhook"]
    end
    subgraph infra["Infrastructure, payments pods only"]
        pg[("Postgres")]
        rd[("Redis")]
        ns[["NATS"]]
    end
    subgraph backoffice["Back office"]
        ops(["Ops tools"])
    end
    c -->|"1: JWT"| gw
    gw -->|"2: JWT re-verified"| a
    gw -->|"2: JWT re-verified"| w
    gw -->|"2: JWT re-verified"| t
    gw -->|"2: JWT re-verified"| h
    t -->|"3: mTLS name check"| w
    n -->|"3: mTLS name check"| a
    ops -->|"4: mTLS ops"| w
    ops -->|"4: mTLS ops and reviewer"| t
    w -->|"5: own DB role"| pg
    t -->|"5: own DB role"| pg
    w --> rd
    t --> ns
    ns --> n
    h -->|"6: SSRF check at dial"| m
```

| Boundary | Control |
|---|---|
| 1. Internet → gateway | Only port 8080 exposed; JWT on private routes; per-IP and per-user rate limits; 64 KiB bodies; strict server timeouts; security headers. |
| 2. Gateway → services | Services verify the JWT again; they never trust the gateway's word for who the user is. |
| 3. Service → service | mTLS, TLS 1.3, caller named by its certificate; per-gRPC-service allow-list. "Being inside our network proves nothing." |
| 4. Back office | Internal routes on separate ports, mTLS `ops` only; reviews additionally need a `reviewer` JWT. |
| 5. Services → data | Each `_app` role connects only to its own database, cannot change schema, and has insert-only access to history tables. In Kubernetes, a NetworkPolicy admits only `app.kubernetes.io/part-of: payments` pods to Postgres, Redis and NATS. |
| 6. Outbound webhooks | URL validation, plus a dialer that refuses internal addresses after DNS resolution; no redirects; no environment proxy. |

Full analysis: [security model](../security/security-model.md).

## 7. Synchronous and asynchronous paths

A transfer shows both halves: the client gets an answer in milliseconds, and the money moves afterwards.

```mermaid
flowchart LR
    subgraph sync["Synchronous: the client waits"]
        C(["Client"]) -->|"POST /v1/transfers"| GW["gateway"]
        GW --> TR["transfer: insert pending row"]
        TR -->|"202 Accepted + Location"| C
    end
    subgraph async["Asynchronous: nobody waits"]
        O["orchestrator"] -->|"claim due"| DB[("transfer DB")]
        O -->|"gRPC Hold, Capture"| W["wallet"]
        W --> WOB[("wallet outbox")]
        O --> TOB[("transfer outbox")]
        WOB -->|"relay"| NW[["WALLET stream"]]
        TOB -->|"relay"| NT[["TRANSFER stream"]]
        NW --> NO["notification"]
        NT --> NO
        NT --> WH["webhook"]
        NO --> MAIL["email"]
        WH --> MER["merchant"]
    end
    TR -.->|"wake"| O
```

| Path | Examples | Latency budget | Failure behavior |
|---|---|---|---|
| Synchronous | Login, open wallet, balance, deposit, quote, conversion, create transfer | Gateway timeouts: 3–5s; statements 1 min | Client sees an error and retries with the same idempotency key. |
| Asynchronous | Saga steps, events, emails, webhooks, reconciliation | Seconds normally; hours for webhook retries; 24h for reviews | Retried with backoff; state survives crashes in Postgres or JetStream. |

## 8. Data ownership

```mermaid
flowchart TB
    subgraph pgsrv["One Postgres server, five databases"]
        adb[("auth, users, refresh_tokens")]
        wdb[("wallet DB")]
        tdb[("transfer DB")]
        ndb[("notification DB")]
        hdb[("webhook DB")]
    end
    auth["auth"] --> adb
    wallet["wallet"] --> wdb
    transfer["transfer"] --> tdb
    notification["notification"] --> ndb
    webhook["webhook"] --> hdb
```

No service reads another's database. Cross-service facts travel by API (user emails from auth, wallet facts from `DescribeWallet`) or by event. Copies are deliberately minimal: the transfer service keeps wallet IDs and amounts, never balances; the notification service keeps a recipient address per sent email, never a user table. Schemas: [data model](../data/data-model.md).

## 9. Inside a service

Every service follows the same layering. The wallet is the fullest example:

```mermaid
flowchart TB
    main["cmd/wallet/main.go"]
    cfg["cmd/wallet/config.go"]
    subgraph transport["Transport: translate only"]
        http["Handler, internal/wallet/http.go"]
        grpc["GRPCServer and HoldServer"]
    end
    subgraph domain["Domain: rules"]
        svc["Service"]
    end
    subgraph persistence["Persistence: transactions"]
        store["Store"]
        q["walletdb.Queries, sqlc"]
    end
    pf["internal/platform"]
    pg[("Postgres")]
    main --> cfg
    main --> http
    main --> grpc
    http --> svc
    grpc --> svc
    svc --> store
    store --> q
    q --> pg
    http -.-> pf
    grpc -.-> pf
    store -.-> pf
```

| Layer | Knows about | Never knows about | Example |
|---|---|---|---|
| `cmd/<svc>/main.go` | Everything: wiring | Business rules | Builds pools, clients, servers, starts relay, jobs; orchestrates shutdown. |
| `cmd/<svc>/config.go` | Environment variables | Anything else | `loadConfig` collects every problem at once. |
| Handler (HTTP or gRPC) | JSON/protobuf, URLs, headers, idempotency keys | SQL | `deposit` decodes JSON, wraps `svc.Deposit` in `idempotent`. |
| Service | Rules, validation, visibility (`As(user)`) | HTTP, gRPC | `Deposit` checks amount and currency, finds the settlement account. |
| Store | Database transactions, locks, retries, outbox | HTTP | `Store.Deposit` posts entries and enqueues the event in one transaction. |
| Queries | SQL | Everything else | Generated by sqlc from `db/wallet/queries/*.sql`. |

Two patterns cut across layers:

- **Transaction binding.** `Service.WithTx(tx)` and `Store.WithTx(tx)` return copies that join a caller's transaction, which is how the idempotency store makes "the money moves and the key completes" one atomic commit.
- **Visibility.** `Service.As(user)` returns a copy that sees only that user's wallets; the bare `Service` sees all, for trusted internal callers like `HoldServer.DescribeWallet`.

Smaller services skip layers where they add nothing: auth's `Service` uses sqlc queries directly ("Its queries are simple"), and the webhook API talks to `webhookdb.Queries` directly.

## 10. Shared platform packages

| Package | One line |
|---|---|
| [`apperr`](../../internal/platform/apperr/apperr.go) | Transport-neutral errors: `ErrNotFound`, `ErrConflict`, `ErrUnauthenticated`, `ErrForbidden`, `ValidationError`, `RuleError`. |
| [`audit`](../../internal/platform/audit/audit.go) | Inserts an `audit_log` row in the caller's transaction, with peer, request ID and trace ID. |
| [`authn`](../../internal/platform/authn/authn.go) | JWT verification, `Require`, `RequireRole`, gRPC interceptor, public key loading. |
| [`config`](../../internal/platform/config/config.go) | Typed env var reader that reports every problem at once. |
| [`debug`](../../internal/platform/debug/debug.go) | pprof handler under `/internal/debug/pprof/`. |
| [`events`](../../internal/platform/events/events.go) | The event envelope: `id` (UUIDv7), `type`, `aggregate_id`, `occurred_at`, `data`. |
| [`grpcx`](../../internal/platform/grpcx/) | gRPC server with request ID, logging, recovery and error-mapping interceptors; `ToStatus`; graceful stop. |
| [`health`](../../internal/platform/health/health.go) | `/healthz`, `/readyz`, draining, and the `-healthcheck` probe. |
| [`httpx`](../../internal/platform/httpx/) | Middleware chain, error responses, strict JSON decoding, request IDs, access logs, panic recovery, metrics and tracing. |
| [`idempotency`](../../internal/platform/idempotency/) | Idempotency keys in Postgres with a Redis cache. |
| [`jobs`](../../internal/platform/jobs/) | Scheduled jobs with `job_runs` history and advisory-lock leader election. |
| [`logging`](../../internal/platform/logging/) | slog setup; context attributes and trace IDs on every line. |
| [`mtls`](../../internal/platform/mtls/) | Load certificates, TLS configs, `Allow` and `Authorize`; [`devca`](../../internal/platform/mtls/devca/devca.go) issues development certificates. |
| [`natsx`](../../internal/platform/natsx/natsx.go) | NATS connection, readiness check, `EnsureStream`, `WaitForStream`, header carrier for tracing. |
| [`outbox`](../../internal/platform/outbox/) | The relay from the `outbox` table to JetStream, and its metrics. |
| [`postgres`](../../internal/platform/postgres/) | Pool creation, migrations, serialization retry, pool metrics, query tracing. |
| [`redis`](../../internal/platform/redis/redis.go) | Fail-fast Redis client. |
| [`telemetry`](../../internal/platform/telemetry/) | OpenTelemetry setup and trace-context carry/extract. |
| [`testkit`](../../internal/platform/testkit/testkit.go) | Testcontainers for Postgres, NATS and Redis in tests. |

```mermaid
flowchart LR
    subgraph services["internal/<service>"]
        A["auth"]
        W["wallet"]
        T["transfer"]
        N["notification"]
        H["webhook"]
        G["gateway"]
    end
    subgraph platform["internal/platform"]
        httpx
        grpcx
        authn
        mtls
        idempotency
        outbox
        jobs
        postgres
        natsx
        telemetry
        logging
        apperr
        audit
        events
    end
    G --> httpx
    G --> authn
    A --> httpx
    A --> authn
    W --> httpx
    W --> grpcx
    W --> idempotency
    W --> events
    T --> httpx
    T --> audit
    T --> events
    N --> natsx
    H --> natsx
    httpx --> apperr
    httpx --> logging
    grpcx --> httpx
    grpcx --> apperr
    authn --> httpx
    idempotency --> postgres
    idempotency --> httpx
    audit --> mtls
    audit --> httpx
    outbox --> natsx
    outbox --> telemetry
    mtls --> httpx
```

## 11. Process lifecycle

Every service binary follows the same start and stop sequence:

```mermaid
sequenceDiagram
    participant K as Orchestrator
    participant S as Service process
    participant D as Dependencies
    K->>S: start with -migrate, as owner role
    S->>D: apply embedded migrations, advisory lock
    S-->>K: exit 0
    K->>S: start, as app role
    S->>S: load and validate config, all problems at once
    S->>S: logger, tracing
    S->>D: Postgres pool, ping, fail fast
    S->>D: Redis client, lazy, optional
    S->>D: NATS, ensure or wait for streams
    S->>S: keys, certificates, servers, workers
    K->>S: /readyz until 200
    K->>S: SIGTERM
    S->>S: readiness fails: draining
    S->>S: wait DRAIN_DELAY
    S->>S: HTTP and gRPC drain within SHUTDOWN_TIMEOUT
    S->>S: stop orchestrator or consumers, then relay
    S->>D: close NATS, pools, Redis
    S->>S: flush traces
```

Order matters: the outbox relay and orchestrator have their own contexts, so they keep working while the servers drain and stop after them; a saga step in flight finishes and is recorded; consumers drain their in-flight messages.

## 12. Deployment views

### Docker Compose (development)

```mermaid
flowchart TB
    subgraph host["Developer machine"]
        subgraph compose["docker compose"]
            pg[("postgres")]
            rd[("redis")]
            nt[["nats"]]
            mp["mailpit"]
            jg["jaeger"]
            pr["prometheus"]
            gf["grafana"]
            subgraph app["profile app"]
                wm["wallet-migrate"] --> w["wallet"]
                am["auth-migrate"] --> a["auth"]
                tm["transfer-migrate"] --> t["transfer"]
                nm["notification-migrate"] --> n["notification"]
                hm["webhook-migrate"] --> h["webhook"]
                g["gateway"]
            end
            subgraph chaosp["profile chaos"]
                tx["toxiproxy"]
            end
        end
        secrets["secrets directory"]
    end
    secrets -.->|"keys and certs"| w
    secrets -.->|"keys and certs"| g
    w --> pg
    w --> nt
    g -.->|"chaos mode"| tx
    tx -.->|"proxy 18083"| t
```

`docker compose up` starts the infrastructure only; `--profile app` adds the services and their one-shot `-migrate` containers; `--profile chaos` adds Toxiproxy, which `make chaos-up` puts between the gateway and the transfer service and between the transfer service and the wallet's gRPC port. Keys and certificates from `secrets/` are mounted as Compose secrets under `/run/secrets`.

### Kubernetes (kind + Helm)

```mermaid
flowchart TB
    subgraph kind["kind cluster: 1 control plane, 2 workers"]
        subgraph release["Helm release payments"]
            gwd["gateway x2, NodePort 30080"]
            wd["wallet, HPA 2 to 4"]
            ad["Deployment auth x2"]
            td["Deployment transfer x2"]
            nd["Deployment notification x2"]
            hd["Deployment webhook x2"]
            pdb["PDB per service"]
        end
        subgraph infra["deploy/kind/infra.yaml"]
            pgs[("StatefulSet postgres")]
            nss[["StatefulSet nats"]]
            rds[("Deployment redis")]
            mps["Deployment mailpit"]
            np["NetworkPolicy infra"]
        end
    end
    laptop(["localhost:8080"]) --> gwd
```

Details: [deployment](../operations/deployment.md).

## 13. Repository layout

```text
.
├── api/                      REST Client (.http) walkthroughs: gateway, transfers, fx, risk, reports, webhooks
├── chaos/                    game-day fault script and a saga inspection query
├── cmd/                      one main package per binary
│   ├── gateway/              public API gateway
│   ├── auth/                 auth service
│   ├── wallet/               wallet service (HTTP + gRPC)
│   ├── transfer/             transfer service (sagas, risk, reviews)
│   ├── notification/         email notifications
│   ├── webhook/              outbound webhooks
│   ├── webhook-receiver/     example merchant receiver
│   ├── eventlog/             prints wallet events (development)
│   ├── devca/                development certificate authority
│   └── chaos/                game-day harness and invariant checker
├── db/
│   ├── migrations.go         embeds every service's migrations into binaries
│   └── <service>/
│       ├── migrations/       golang-migrate up/down SQL
│       └── queries/          sqlc query files
├── deploy/
│   ├── postgres/             roles, databases, extensions (init scripts)
│   ├── prometheus/           scrape config
│   ├── grafana/              provisioned data sources and dashboard
│   ├── kind/                 cluster and infrastructure manifests
│   ├── helm/payments/        chart: Deployments, Services, HPA, PDB, ConfigMaps
│   └── chaos/                Toxiproxy proxies
├── gen/wallet/v1/            protobuf and gRPC Go code (generated by buf)
├── internal/
│   ├── auth/                 users, passwords, tokens (+ authdb, sqlc)
│   ├── fx/                   exact currency arithmetic and rate providers
│   ├── gateway/              routing, proxying, translation, limits
│   ├── notification/         consumer, composer, SMTP sender (+ notificationdb)
│   ├── platform/             shared infrastructure packages (section 10)
│   ├── transfer/             API, saga, store, screener (+ risk, transferdb, transferevents)
│   ├── wallet/               ledger, holds, fx, reports, reconcile (+ walletdb, walletevents, walletclient)
│   └── webhook/              API, fan-out, worker, SSRF-safe client (+ signature, webhookdb)
├── loadtest/                 k6 script, saga latency query, history generator, month-end script
├── proto/wallet/v1/          the wallet's gRPC contract
├── scripts/traffic.sh        steady demo traffic
├── .github/workflows/ci.yml  lint, test, race, images, load test
├── Dockerfile                one multi-stage image definition for every service
├── docker-compose.yml        infrastructure, app and chaos profiles
├── Makefile                  every routine task
├── buf.yaml, buf.gen.yaml    protobuf lint and generation
├── sqlc.yaml                 SQL → Go generation for five databases
└── staticcheck.conf          linter config
```

Package naming convention inside a service: `<svc>db` is sqlc output (never edited), `<svc>events` is the public event contract other services import, `walletclient` is the one gRPC client everybody uses.

## 14. Technology stack

| Concern | Technology | Version |
|---|---|---|
| Language | Go | 1.26.11 |
| Database | PostgreSQL (`pg_stat_statements` loaded) | 17-alpine |
| DB driver | jackc/pgx | v5.13.0 |
| SQL codegen | sqlc | config v2 |
| Migrations | golang-migrate | v4.20.1 |
| Cache, counters | Redis / go-redis | 8-alpine / v9.24.1 |
| Messaging | NATS JetStream / nats.go | 2.11-alpine / v1.56.0 |
| RPC | gRPC / protobuf | v1.85.0 / v1.36.12 |
| Contract tooling | buf (STANDARD lint, FILE breaking) | 1.72.0 in CI |
| Tokens | golang-jwt (EdDSA) | v5.3.1 |
| Password hashing | golang.org/x/crypto argon2 | v0.59.0 |
| IDs | google/uuid (v4, v7) | v1.6.0 |
| Tracing | OpenTelemetry SDK, OTLP/HTTP exporter, otelhttp, otelgrpc | v1.47.0 / contrib v0.72.0 |
| Metrics | prometheus/client_golang | v1.25.0 |
| Logs | `log/slog` | stdlib |
| Trace UI | Jaeger | 2.22.0 |
| Metrics server | Prometheus | v3.15.1 |
| Dashboards | Grafana | 13.2.6 |
| Email (dev) | Mailpit | v1.27 |
| Integration tests | testcontainers-go | v0.45.0 |
| Load tests | k6 | 2.4.0 |
| Chaos | Toxiproxy | 2.12.0 |
| Runtime image | `gcr.io/distroless/static-debian12:nonroot` | |
| Orchestration | Kubernetes (kind), Helm chart | chart 0.1.0 |
| CI | GitHub Actions, staticcheck, govulncheck | |

## 15. Design principles and decisions

| Principle | Decision record |
|---|---|
| Each service owns its data | [ADR 0001](decisions/0001-microservices-database-per-service.md) |
| The ledger is the truth; balances are derived | [ADR 0002](decisions/0002-double-entry-append-only-ledger.md) |
| Money is integers, rates are fixed-point | [ADR 0003](decisions/0003-integer-money-fixed-point-rates.md) |
| Every money-moving request is idempotent | [ADR 0004](decisions/0004-idempotency-keys-postgres-redis.md) |
| Events commit with the change | [ADR 0005](decisions/0005-transactional-outbox-nats-jetstream.md) |
| Long workflows are resumable sagas | [ADR 0006](decisions/0006-orchestrated-sagas-with-holds.md) |
| Stateless verification of users | [ADR 0007](decisions/0007-ed25519-jwt-rotating-refresh-tokens.md) |
| Zero trust between services | [ADR 0008](decisions/0008-mtls-service-identity.md) |
| Typed contracts inside, REST outside | [ADR 0009](decisions/0009-grpc-inside-rest-at-the-edge.md) |
| SQL first | [ADR 0010](decisions/0010-sqlc-and-pgx.md) |
| Scheduled jobs run once | [ADR 0011](decisions/0011-leader-election-advisory-lock.md) |
| Explainable, testable risk | [ADR 0012](decisions/0012-pure-risk-rules.md) |
| Webhooks merchants can trust | [ADR 0013](decisions/0013-standard-webhooks-ssrf-safe.md) |
| One trace per transfer | [ADR 0014](decisions/0014-tracing-through-outbox-and-nats.md) |
| Schema ships with the code | [ADR 0015](decisions/0015-embedded-migrations-owner-role.md) |
| Minimal, hardened runtime | [ADR 0016](decisions/0016-distroless-containers-helm.md) |

All records: [decisions index](decisions/README.md).

## 16. Known gaps

- Gateway → auth, transfer, webhook and wallet REST is plain HTTP inside the network; only gRPC and the internal ports use mTLS. The webhook service loads no certificates.
- One Postgres server hosts all five databases; isolation is by database and role, not by server.
- Prometheus's static config scrapes `host.docker.internal` (services run on the host), not Compose service names or Kubernetes pods.
- The [Dockerfile](../../Dockerfile) comment says "five services"; there are six.
- Redis and NATS run as single instances in every provided manifest; `*_NATS_REPLICAS` exists for production clusters.
