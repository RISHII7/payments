# Changelog

All notable changes to Payments are recorded here. The format follows [Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and versions follow [Semantic Versioning](https://semver.org/spec/v2.0.0.html). Until a tagged release exists, entries are grouped by the date their pull requests merged, with the pull request numbers.

## Contents

- [Unreleased](#unreleased)
- [2026-12-06: Kubernetes and chaos engineering](#2026-12-06-kubernetes-and-chaos-engineering)
- [2026-12-05: Risk, reconciliation, security hardening, performance](#2026-12-05-risk-reconciliation-security-hardening-performance)
- [2026-12-04: Shipping, webhooks, multi-currency](#2026-12-04-shipping-webhooks-multi-currency)
- [2026-12-03: Observability and testing](#2026-12-03-observability-and-testing)
- [2026-12-01: Sagas and notifications](#2026-12-01-sagas-and-notifications)
- [2026-11-30: Auth, gRPC, gateway, events](#2026-11-30-auth-grpc-gateway-events)
- [2026-11-29: Idempotency](#2026-11-29-idempotency)
- [2026-11-26: Moving money safely](#2026-11-26-moving-money-safely)
- [2026-11-24: Platform foundations and the wallet API](#2026-11-24-platform-foundations-and-the-wallet-api)
- [2026-11-22: Data access layer](#2026-11-22-data-access-layer)
- [2026-11-17: Project start and the ledger](#2026-11-17-project-start-and-the-ledger)

```mermaid
timeline
    title How Payments grew
    2026-11-17 : Wallet service skeleton : Double-entry ledger schema
    2026-11-22 : sqlc and pgx store
    2026-11-24 : Config, logging, errors : Wallet HTTP API
    2026-11-26 : Safe transfers with row locks
    2026-11-29 : Idempotency keys
    2026-11-30 : Auth service : gRPC : API gateway : Outbox and NATS
    2026-12-01 : Transfer sagas : Notifications
    2026-12-03 : Tracing and metrics : Testcontainers, fuzzing, k6
    2026-12-04 : Containers and CI : Webhooks : Multi-currency FX
    2026-12-05 : Risk engine : Reconciliation and reports : Security hardening : Performance
    2026-12-06 : Kubernetes and Helm : Chaos game day
```

## Unreleased

### Added

- **Complete documentation:** README, LICENSE (MIT), CONTRIBUTING, SECURITY, CODE_OF_CONDUCT, this changelog, and the `docs/` tree, covering product, architecture and decision records, services, data, APIs, security, operations and development.

## 2026-12-06: Kubernetes and chaos engineering

### Added

- **Chaos game day** (`cmd/chaos`, #32): a harness that signs up customers, sends a steady stream of transfers through the gateway the way a careful client does (idempotency keys, retries with jittered backoff), and runs a fault script alongside. It then waits for the system to settle and checks six invariants against the databases and NATS: every request made exactly one transfer, no transfer is stuck, the ledger agrees with every saga, every balance matches its transfers, every event was delivered, and the reconciliation finds nothing.
- `chaos/gameday.sh`: kills the wallet, the transfer service and NATS; adds 2.5 s of latency to, then cuts, the network to the wallet; and restarts Postgres.
- `chaos/saga.sql`: the full step history of the transfer that needed the most retries.
- **Toxiproxy** in Docker Compose (`chaos` profile), configured by `deploy/chaos/toxiproxy.json` to sit between the gateway and the transfer service, and between the transfer service and the wallet's gRPC port.
- `make chaos-up`, plus `GATEWAY_TRANSFER_URL` and `TRANSFER_WALLET_ADDR` overrides in `docker-compose.yml`.
- A kind cluster definition (`deploy/kind/cluster.yaml`): one control plane and two workers, with the gateway's NodePort 30080 mapped to `localhost:8080`.
- Cluster infrastructure (`deploy/kind/infra.yaml`): Postgres and NATS StatefulSets with persistent volumes, Redis, Mailpit, and a NetworkPolicy that admits only the platform's pods to the data stores.
- A Helm chart (`deploy/helm/payments`) that renders, for every service, a ConfigMap, a Deployment (with a migration init container running as the owner role), Services (including a headless `-grpc` Service for client-side load balancing), PodDisruptionBudgets, and a CPU-based HorizontalPodAutoscaler for the wallet.
- Pod hardening: non-root UID 65532, a read-only root filesystem, all capabilities dropped, the `RuntimeDefault` seccomp profile, and no service-account token.
- `GOMEMLIMIT` taken from the container's memory limit.
- Make targets: `k8s-secrets`, `images`, `deploy`.

### Changed

- Startup resilience: consumers wait for the streams they read (`natsx.WaitForStream`), since Kubernetes starts pods in no particular order.
- gRPC servers close each connection after about 30 seconds (`MaxConnectionAge`, with a 10-second grace period), so clients spread their calls over new replicas.
- Removed tutorial episode comments from the code. (#30, #31)

## 2026-12-05: Risk, reconciliation, security hardening, performance

### Added

- **Fraud and risk screening** (#25): a rules engine (`internal/transfer/risk`) that evaluates seven rules: `receiver_frozen` (deny), `velocity_count` (deny), `velocity_amount`, `velocity_unknown`, `large_amount`, `new_wallet` and `new_recipient` (all review). Velocity windows live in Redis, in an atomic Lua script. There is a new `in_review` saga state, a `risk_decisions` table, reviewer approve and reject endpoints, and a 24-hour review timeout.
- **Reconciliation and reporting** (#27): five ledger invariant checks in one repeatable-read snapshot (trial balance, unbalanced transactions, overdrawn wallets, the holds account, outbox lag). They run as a scheduled job on a replica elected leader through a Postgres advisory lock, with a `job_runs` history and the `reconciliation_discrepancies` gauge. Also added: streamed CSV statements, and a trial-balance CSV for finance.
- **Security hardening** (#28): mTLS (TLS 1.3) between services with certificates from a development CA (`cmd/devca`), and per-caller authorization for gRPC services and internal HTTP routes. Added a `reviewer` role in tokens, the `RequireRole` middleware, separate owner and app database roles per service with `CONNECT` revoked from `PUBLIC`, an append-only ledger enforced by privileges as well as triggers, an insert-only `audit_log` for review verdicts, and supply-chain checks in CI (`go mod verify`, `govulncheck`, pinned action SHAs, least-privilege permissions, and a daily scheduled run).

### Changed

- **Performance** (#29): pprof profiling over mTLS on the internal ports, a pooled 32 KB buffer for the gateway's reverse proxy, a covering index on entries by time for statements, and a separate "reports" connection pool in the wallet (a bulkhead), with per-pool metrics.

## 2026-12-04: Shipping, webhooks, multi-currency

### Added

- **Containers and CI** (#18): one multi-stage Dockerfile for every service onto distroless, migrations embedded in every binary and run with `-migrate`, self-checking health probes (`-healthcheck`), liveness, readiness and drain, the `app` Compose profile with one-shot migration containers, and a GitHub Actions workflow (lint, unit tests, race and integration tests, image builds, a k6 load test).
- **Outbound webhooks** (#23): endpoint registration, Standard Webhooks HMAC-SHA256 signatures, fan-out from the TRANSFER stream, a delivery worker with leases, a retry schedule of just over a day, a delivery log, replay, SSRF protection at dial time, and an example receiver (`cmd/webhook-receiver`).
- **Multi-currency and FX** (#24): exact fixed-point rates (`fx.Rate`, ten decimals), conversion with directional rounding, a fee in basis points, 30-second quotes, single-use atomic conversions posted as per-currency balanced entries through `fx` and `fx_fees` system accounts, and the `wallet.conversion.completed.v1` event.

### Fixed

- CI: lowercase the repository name for GHCR image tags (#21).

## 2026-12-03: Observability and testing

### Added

- **Observability** (#16): OpenTelemetry tracing over OTLP to Jaeger, carried through outbox rows and NATS message headers; spans for HTTP, gRPC, every SQL query, saga steps, publishing, consuming and SMTP. Also Prometheus RED metrics by route, domain metrics, and a provisioned Grafana dashboard.
- **Testing** (#17): a Testcontainers testkit (real Postgres, NATS and Redis), a fuzz test for pagination cursors, concurrency tests proving the books balance under load, and a k6 load test with latency thresholds.

## 2026-12-01: Sagas and notifications

### Added

- **Transfer service** (#13): transfers as orchestrated sagas (`pending → funds_held → completed`, with `compensating → reversed` and `failed`), driven by a database-backed state machine with leases, optimistic versions, step history and jittered retries. Also wallet holds (`HoldService`: Hold, Capture, Release, DescribeWallet).
- **Notification service** (#14): emails for transfer events through SMTP (Mailpit in development), idempotent per event, with retries, a dead-letter table, and replay.

## 2026-11-30: Auth, gRPC, gateway, events

### Added

- **Auth service** (#8): registration, argon2id passwords, Ed25519-signed JWT access tokens, and rotating refresh tokens with reuse detection.
- **gRPC between services** (#9): the `wallet.v1` contract, a gRPC server with interceptors, and a shared client with retries and deadlines.
- **API gateway** (#10): one public entry point, the auth proxy, REST-to-gRPC translation for wallets, and Redis token-bucket rate limiting per IP and per user.
- **Events** (#12): a transactional outbox, a relay to NATS JetStream with message de-duplication, and a durable consumer (`cmd/eventlog`).

## 2026-11-29: Idempotency

### Added

- An idempotency engine (#6): keys scoped per caller, request fingerprints, claim and complete in Postgres with row locks, a Redis cache for replays, abandoned-claim takeover, and hourly cleanup.

## 2026-11-26: Moving money safely

### Added

- Transfers between wallets (#5) with row locks taken in a fixed order (no deadlocks), insufficient-funds checks under lock, and jittered retries on serialization failures and deadlocks.

## 2026-11-24: Platform foundations and the wallet API

### Added

- Configuration from the environment that reports every problem at once, structured logging with `log/slog`, and one consistent JSON error format (#3).
- The wallet HTTP API, a service layer, and keyset pagination of entries (#4).

## 2026-11-22: Data access layer

### Added

- Type-safe queries with sqlc and pgx, a wallet store, and the first integration tests (#2).

## 2026-11-17: Project start and the ledger

### Added

- The wallet service skeleton with graceful shutdown, and local infrastructure in Docker Compose.
- The double-entry ledger schema (#1): accounts, transactions and entries, balance enforced at commit by a deferred constraint trigger, append-only triggers, and balances derived by a view.
- README and `.gitignore`.
