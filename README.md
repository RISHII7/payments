# Payments

**A multi-currency wallet and payments platform, built as Go microservices around a double-entry ledger.**

[![ci](https://github.com/RISHII7/payments/actions/workflows/ci.yml/badge.svg)](https://github.com/RISHII7/payments/actions/workflows/ci.yml)
![Go](https://img.shields.io/badge/Go-1.26-00ADD8?logo=go)
![Postgres](https://img.shields.io/badge/PostgreSQL-17-336791?logo=postgresql)
![NATS](https://img.shields.io/badge/NATS-JetStream-27AAE1?logo=natsdotio)
![License](https://img.shields.io/badge/license-MIT-green)

Payments lets people open wallets in several currencies, deposit money, send it to each other, convert between currencies at a quoted price, and download statements. Merchants hear about payments through signed webhooks. Behind the scenes, a fraud and risk engine screens every transfer and can send it to a human reviewer. A reconciliation job proves every night that the books still balance.

This is a backend only: there is no UI. Everything happens through a REST API at one gateway, and the services talk to each other over gRPC and events.

> **Every cent is accounted for.** Money is an integer number of minor units, never a float. Every movement is a balanced double-entry transaction that Postgres itself refuses to commit unless debits equal credits. The ledger is append-only, enforced by triggers and by database permissions. Every request that moves money is idempotent. A chaos game day kills services, cuts the network and restarts the database under load, then checks against the ledger that no money was lost, made up, or moved twice.

---

## Contents

- [Why it exists](#why-it-exists)
- [Features](#features)
- [Architecture](#architecture)
- [How a transfer works](#how-a-transfer-works)
- [Tech stack](#tech-stack)
- [Quick start](#quick-start)
- [Services and ports](#services-and-ports)
- [Repository layout](#repository-layout)
- [Make targets](#make-targets)
- [Testing](#testing)
- [Documentation](#documentation)
- [Contributing, security, license](#contributing-security-license)

---

## Why it exists

Moving money looks simple and isn't. Networks time out halfway through a request. Clients retry. Two transfers race for the same balance. A message broker goes down between a debit and the email that announces it. A process crashes in the middle of a multi-step payment. Any of these, handled carelessly, loses money or creates it from nothing.

Payments shows how a production-grade payments backend handles each of these failure modes, end to end:

| Problem | How Payments handles it |
|---|---|
| A client retries a request that timed out | **Idempotency keys**: the retry gets the first response back, byte for byte, and moves nothing. |
| Two transfers spend the same balance at once | **Row locks taken in a fixed order**, inside `READ COMMITTED` transactions, retried on deadlock or serialization failure. |
| A bug posts an unbalanced transaction | **A deferred constraint trigger** rejects it at `COMMIT`. |
| Someone edits history | **Append-only triggers** plus `REVOKE UPDATE, DELETE` from the service's database role. |
| A transfer spans two services and one of them fails | **An orchestrated saga** with holds, compensation and a persistent state machine. |
| An event is lost between a database write and the broker | **A transactional outbox**, relayed to NATS JetStream with de-duplication. |
| A consumer receives the same event twice | **Consumer-side idempotency**: primary and unique keys on the event ID. |
| Fraud | **A risk engine** with velocity limits in Redis, and a manual review queue. |
| The books drift | **A scheduled reconciliation** on exactly one leader replica, with discrepancies exposed as a metric. |

## Features

- **Identity and access:** registration, login, Ed25519-signed JWT access tokens (15 minutes), rotating refresh tokens (30 days) with reuse detection that revokes the whole session family, argon2id password hashing, and a `reviewer` role.
- **Wallets:** one wallet per user per currency (USD, EUR, GBP, JPY), balances derived from ledger entries, paginated entry history, and frozen-wallet support.
- **Deposits:** idempotent, funded from a per-currency settlement account.
- **Transfers:** asynchronous (`202 Accepted`) sagas: screen → hold → capture, with automatic compensation (release) when a later step is refused.
- **Risk and fraud:** seven rules (frozen receiver, transfer-count velocity, amount velocity, Redis outage, large amount, new wallet, new recipient) that allow, send to review, or deny. A review API is available over mTLS, only to signed-in reviewers, and every verdict is written to an append-only audit log. Reviews time out after 24 hours.
- **Currency exchange:** quotes held for 30 seconds, a 50-basis-point fee, exact fixed-point rates (10 decimals), rounding that never pays out a fraction of a cent the platform doesn't have, and single-use quotes.
- **Statements and reports:** streamed CSV statements for up to a year (with spreadsheet formula-injection protection), plus a trial balance for finance on an internal mTLS port.
- **Reconciliation:** five ledger invariants checked on a schedule by a leader-elected job. Results are kept in `job_runs` and exported as `reconciliation_discrepancies`.
- **Notifications:** email for sent, received, failed and in-review transfers. Delivery is idempotent per event, with retry, a dead-letter table and replay.
- **Webhooks:** merchants register endpoints and receive [Standard Webhooks](https://www.standardwebhooks.com/)-signed events. A retry schedule covers just over a day, with a delivery log, manual replay and SSRF protection enforced at dial time.
- **API gateway:** one public entry point with per-IP and per-user Redis token buckets, CORS, security headers, per-route timeouts, body limits, and REST-to-gRPC translation.
- **Security:** mTLS (TLS 1.3) between services with per-caller authorization, least-privilege database roles, distroless read-only containers, and supply-chain checks in CI.
- **Observability:** OpenTelemetry traces that follow a payment across HTTP, gRPC, the outbox and NATS; Prometheus RED metrics plus domain metrics; a provisioned Grafana dashboard; and pprof over mTLS.
- **Operations:** health, readiness and drain probes; migrations embedded in each binary; Docker Compose; kind plus Helm (with HPA and PDB); k6 load tests; a chaos game-day harness.

The full catalogue is in [docs/product/features.md](docs/product/features.md).

## Architecture

```mermaid
flowchart LR
    client["Client apps"]
    merchant["Merchant servers"]
    ops["Ops and finance tools"]

    subgraph edgeZone["Edge"]
        gateway["gateway :8080"]
    end

    subgraph core["Services"]
        auth["auth: users, tokens"]
        wallet["wallet: ledger, holds, FX"]
        transfer["transfer: sagas, risk"]
        notification["notification: email"]
        webhook["webhook: deliveries"]
    end

    subgraph infra["Infrastructure"]
        pg[("PostgreSQL: a database per service")]
        redis[("Redis: rate limits, velocity, cache")]
        nats[["NATS JetStream: WALLET and TRANSFER streams"]]
        smtp["SMTP or Mailpit"]
    end

    client -->|"HTTPS + JWT"| gateway
    gateway -->|HTTP| auth
    gateway -->|"gRPC + mTLS"| wallet
    gateway -->|"HTTP (statements, FX)"| wallet
    gateway -->|HTTP| transfer
    gateway -->|HTTP| webhook
    transfer -->|"gRPC + mTLS (holds)"| wallet
    notification -->|"HTTPS + mTLS"| auth
    ops -->|mTLS| wallet
    ops -->|"mTLS + reviewer JWT"| transfer

    wallet --> pg
    auth --> pg
    transfer --> pg
    notification --> pg
    webhook --> pg
    gateway --> redis
    wallet --> redis
    transfer --> redis

    wallet -->|"outbox relay"| nats
    transfer -->|"outbox relay"| nats
    nats --> notification
    nats --> webhook
    notification --> smtp
    webhook -->|"signed POST"| merchant
```

- **Database per service.** Each service owns its schema, and its runtime role can connect only to its own database.
- **Synchronous where the client waits, asynchronous everywhere else.** Reads and wallet operations are gRPC calls. Transfers, notifications and webhooks are driven by persistent state and events.
- **The gateway holds no business rules.** It authenticates, rate-limits and routes, and every service verifies the JWT again.

Read the full picture in [docs/architecture/overview.md](docs/architecture/overview.md).

## How a transfer works

```mermaid
stateDiagram-v2
    [*] --> pending: POST /v1/transfers (202)
    pending --> funds_held: risk allows, hold placed
    pending --> in_review: risk asks for review, hold placed
    pending --> failed: risk denies, or the hold is refused
    in_review --> funds_held: reviewer approves
    in_review --> compensating: reviewer rejects, or 24h timeout
    funds_held --> completed: capture into receiver
    funds_held --> compensating: capture refused
    compensating --> reversed: hold released to sender
    completed --> [*]
    failed --> [*]
    reversed --> [*]
```

1. The client sends `POST /v1/transfers` with an `Idempotency-Key`. The transfer service stores a `pending` row and answers `202 Accepted` with a `Location` to poll.
2. The **orchestrator** claims due transfers with `FOR UPDATE SKIP LOCKED` and a 10-second lease, and runs one step at a time.
3. **Screen:** it describes the receiver's wallet, checks whether the sender has paid this wallet before, records velocity in Redis, and asks the rules engine.
4. **Hold:** the wallet moves the amount from the sender into a `holds` system account. The hold ID is the transfer ID, so repeating the call is safe.
5. **Capture:** the wallet pays the hold into the receiver's wallet. If the wallet refuses, the saga **compensates** by releasing the hold back to the sender.
6. Every step is recorded in `transfer_steps`. Final states write an event to the outbox. The relay publishes it to NATS, the notification service emails both parties, and the webhook service delivers to the sender's endpoints.

Every flow is drawn step by step in [docs/architecture/flows.md](docs/architecture/flows.md).

## Tech stack

| Concern | Choice |
|---|---|
| Language | Go 1.26 (standard library `net/http`, `log/slog`, `iter`) |
| Database | PostgreSQL 17, [pgx v5](https://github.com/jackc/pgx), [sqlc](https://sqlc.dev) for type-safe queries, [golang-migrate](https://github.com/golang-migrate/migrate) |
| Messaging | NATS 2.11 with JetStream (file storage, de-duplication) |
| Cache and counters | Redis 8 (Lua scripts for the token bucket and the velocity window) |
| RPC | gRPC with Protocol Buffers, managed with [buf](https://buf.build) |
| Auth | Ed25519 JWT ([golang-jwt v5](https://github.com/golang-jwt/jwt)), argon2id |
| Observability | OpenTelemetry (OTLP to Jaeger), Prometheus, Grafana |
| Testing | `go test`, [Testcontainers](https://golang.testcontainers.org), fuzzing, [k6](https://k6.io), [Toxiproxy](https://github.com/Shopify/toxiproxy) |
| Packaging | Multi-stage Docker builds onto distroless `static-debian12:nonroot` |
| Deployment | Docker Compose, kind, Helm |
| CI | GitHub Actions: vet, staticcheck, govulncheck, buf lint and breaking-change checks, race tests, image builds to GHCR, a load test |

## Quick start

**Prerequisites:** Go 1.26.11, Docker with Compose, `make`, `openssl`, `curl` and `jq`. On Windows, use WSL or Git Bash for the `make` targets.

```bash
git clone https://github.com/RISHII7/payments.git
cd payments

make keys    # Ed25519 key pair for signing access tokens, in secrets/
make certs   # a development CA and mTLS certificates for every service, in secrets/tls/
chmod -R a+rX secrets   # Linux only: the containers run as a different user

# The whole system, from images: infrastructure, migrations, all six services.
docker compose --profile app up -d --build --wait
```

Then move some money:

```bash
API=http://localhost:8080
ALICE='{"email":"alice@example.com","password":"correct horse battery staple"}'
BOB='{"email":"bob@example.com","password":"correct horse battery staple"}'

curl -s $API/v1/auth/register -d "$ALICE"
curl -s $API/v1/auth/register -d "$BOB"
A=$(curl -s $API/v1/auth/login -d "$ALICE" | jq -r .access_token)
B=$(curl -s $API/v1/auth/login -d "$BOB"   | jq -r .access_token)

AW=$(curl -s $API/v1/wallets -H "Authorization: Bearer $A" -d '{"currency":"USD"}' | jq -r .id)
BW=$(curl -s $API/v1/wallets -H "Authorization: Bearer $B" -d '{"currency":"USD"}' | jq -r .id)

# Deposit $50.00 (amounts are in cents).
curl -s $API/v1/wallets/$AW/deposits -H "Authorization: Bearer $A" \
  -H "Idempotency-Key: $(uuidgen)" -d '{"amount":5000,"currency":"USD"}'

# Send Bob $15.00: answered at once with 202 Accepted.
T=$(curl -s $API/v1/transfers -H "Authorization: Bearer $A" -H "Idempotency-Key: $(uuidgen)" \
  -d "{\"from\":\"$AW\",\"to\":\"$BW\",\"amount\":1500,\"currency\":\"USD\"}" | jq -r .id)

sleep 1
curl -s $API/v1/transfers/$T -H "Authorization: Bearer $A" | jq .state     # "completed"
curl -s $API/v1/wallets/$AW/balance -H "Authorization: Bearer $A" | jq .   # 3500
```

Then look around:

| UI | URL |
|---|---|
| Emails sent (Mailpit) | http://localhost:8025 |
| Traces (Jaeger) | http://localhost:16686 |
| Dashboard (Grafana) | http://localhost:3000 |
| Metrics (Prometheus) | http://localhost:9090 |
| NATS monitoring | http://localhost:8222 |

More request examples are in [`api/`](api/) (VS Code REST Client format). For running services as host processes, Kubernetes, and everything else, see [docs/development/getting-started.md](docs/development/getting-started.md) and [docs/operations/deployment.md](docs/operations/deployment.md).

## Services and ports

| Service | Public / API | gRPC | Internal (mTLS) | Metrics and probes | Database | Purpose |
|---|---|---|---|---|---|---|
| [gateway](docs/services/gateway.md) | `8080` | – | `9088` (pprof) | `9080` | – | The only internet-facing service: auth, rate limits, routing |
| [wallet](docs/services/wallet.md) | `8081` | `9081` | `9091` (trial balance, pprof) | `8081` | `wallet` | Ledger, wallets, deposits, holds, FX, statements, reconciliation |
| [auth](docs/services/auth.md) | `8082` | – | `9082` (user lookup) | `8082` | `auth` | Users, passwords, access and refresh tokens, roles |
| [transfer](docs/services/transfer.md) | `8083` | – | `9083` (review API, pprof) | `8083` | `transfer` | Transfer sagas, risk engine, manual review |
| [notification](docs/services/notification.md) | `8084` | – | – | `8084` | `notification` | Emails from events, dead letters |
| [webhook](docs/services/webhook.md) | `8085` | – | – | `8085` | `webhook` | Merchant endpoints, signed deliveries |

## Repository layout

```text
.
├── api/                  # Example requests (.http) for every feature, through the gateway
├── chaos/                # Game-day fault script and saga forensics query
├── cmd/                  # One main package per binary
│   ├── gateway auth wallet transfer notification webhook   # the six services
│   ├── chaos/            # Game-day harness: load, faults, invariant checks
│   ├── devca/            # Development certificate authority for mTLS
│   ├── eventlog/         # Prints wallet events: a durable consumer for development
│   └── webhook-receiver/ # An example merchant endpoint that verifies signatures
├── db/<service>/         # Migrations and sqlc queries per service, embedded in binaries
├── deploy/               # Compose support, Postgres init, Prometheus, Grafana, kind, Helm, Toxiproxy
├── docs/                 # This project's documentation
├── gen/                  # Generated protobuf and gRPC code
├── internal/
│   ├── auth gateway wallet transfer notification webhook  # each service's domain
│   ├── fx/               # Exact currency arithmetic and rate providers
│   └── platform/         # Shared plumbing: httpx, grpcx, authn, mtls, outbox, idempotency,
│                         # jobs, postgres, natsx, telemetry, logging, health, config, audit, ...
├── loadtest/             # k6 scenario and SQL for load and month-end experiments
├── proto/wallet/v1/      # The wallet's gRPC contract
├── scripts/              # Steady demo traffic
├── Dockerfile            # One multi-stage build for every service
├── docker-compose.yml    # Infrastructure, plus the services under the app profile
└── Makefile              # Every workflow, from migrations to Kubernetes
```

## Make targets

| Target | What it does |
|---|---|
| `make keys` | Generate the Ed25519 signing key pair in `secrets/` |
| `make certs` | Issue mTLS certificates for every service and `ops` from a new development CA |
| `make migrate-up SERVICE=wallet` | Apply a service's migrations (also `migrate-down`, `migrate-version`, `migrate-new name=...`) |
| `make generate` | Regenerate sqlc code, lint protobuf, and generate gRPC code |
| `make run-wallet` (also `run-auth`, `run-transfer`, `run-notification`, `run-gateway`, `run-webhook`) | Build and run one service on the host, with tracing to Jaeger |
| `make test` | Unit tests only: seconds, no Docker |
| `make test-integration` | Every test, on throwaway Postgres, NATS and Redis containers |
| `make test-race` | Every test under the race detector (what CI runs) |
| `make cover` | Coverage across every tested package |
| `make loadtest-up` and `make loadtest` | Start the system with relaxed limits, then run k6 against it |
| `make sagas` | Saga latency percentiles of the last load test |
| `make chaos-up` | Start the system with Toxiproxy in front of the transfer service and the wallet's gRPC port |
| `make dead-letters` and `make replay-dead-letters` | Inspect, then resend, notifications that gave up |
| `make reconciliation` | Show what the last reconciliation found |
| `make slow-queries` | The slowest queries by mean time, from `pg_stat_statements` |
| `make k8s-secrets`, `make images`, `make deploy` | Kubernetes: create Secrets, build and load images into kind, install or upgrade the Helm chart |

## Testing

```bash
make test             # unit tests
make test-integration # + Postgres, NATS and Redis in containers (needs Docker)
make test-race        # everything, under the race detector
go test -fuzz=FuzzDecodeCursor ./internal/wallet
```

The suite includes concurrency tests that hammer the ledger and check that money is conserved, crash-and-resume tests for sagas, atomicity tests for the Lua scripts, a fuzzer for pagination cursors, a database-role test proving the ledger can't be rewritten, and a tampering test proving reconciliation catches it. A k6 scenario runs in CI against the whole system: 40 transfers a second, with p95 under 200 ms and p99 under 500 ms. The chaos harness runs a game day:

```bash
make chaos-up
go run ./cmd/chaos -duration 3m -faults chaos/gameday.sh
```

It kills the wallet, the transfer service and NATS, slows and cuts the network to the wallet, and restarts Postgres, all while sending 20 transfers a second. It then checks six invariants against the databases and NATS. Details are in [docs/development/testing.md](docs/development/testing.md).

## Documentation

| Area | Documents |
|---|---|
| Start here | [Documentation index](docs/README.md) · [Product overview](docs/product/overview.md) · [Feature catalogue](docs/product/features.md) · [Glossary](docs/glossary.md) |
| Architecture | [Overview](docs/architecture/overview.md) · [Flows](docs/architecture/flows.md) · [Reliability](docs/architecture/reliability.md) · [Decision records](docs/architecture/decisions/README.md) |
| Services | [Index](docs/services/README.md) · [gateway](docs/services/gateway.md) · [auth](docs/services/auth.md) · [wallet](docs/services/wallet.md) · [transfer](docs/services/transfer.md) · [notification](docs/services/notification.md) · [webhook](docs/services/webhook.md) · [tools](docs/services/tools.md) |
| Data | [Data model](docs/data/data-model.md) · [The ledger](docs/data/ledger.md) |
| APIs | [REST](docs/api/rest.md) · [gRPC](docs/api/grpc.md) · [Events](docs/api/events.md) · [Webhooks for merchants](docs/api/webhooks.md) · [Errors](docs/api/errors.md) |
| Security | [Security model](docs/security/security-model.md) · [Reporting a vulnerability](SECURITY.md) |
| Operations | [Configuration](docs/operations/configuration.md) · [Deployment](docs/operations/deployment.md) · [Observability](docs/operations/observability.md) · [Runbook](docs/operations/runbook.md) |
| Development | [Getting started](docs/development/getting-started.md) · [Testing](docs/development/testing.md) · [Contributing](CONTRIBUTING.md) · [Changelog](CHANGELOG.md) |

## Contributing, security, license

- Contributions are welcome: read [CONTRIBUTING.md](CONTRIBUTING.md) and the [Code of Conduct](CODE_OF_CONDUCT.md).
- Report vulnerabilities privately, as described in [SECURITY.md](SECURITY.md).
- Released under the [MIT License](LICENSE).

> **Not for real money as-is.** The exchange rates are made-up development rates, which the services refuse to load with `APP_ENV=production`. Email goes to Mailpit, and the development passwords and certificates are for local use only. See the production-readiness checklist in [docs/operations/deployment.md](docs/operations/deployment.md).
