# Payments documentation

This is the home of the Payments documentation: what the product is, how it is built, how each service works, how money is recorded, how to call its APIs, how it is secured, and how to run, observe, test and operate it. Every page is written from the code, links to the source it describes, and uses Mermaid diagrams that render on GitHub.

## Contents

- [Reading paths](#reading-paths)
- [Map of the documentation](#map-of-the-documentation)
- [Every document](#every-document)
- [The system on one page](#the-system-on-one-page)
- [Conventions used in these docs](#conventions-used-in-these-docs)

## Reading paths

Start with the path that matches what you came to do.

| You are… | Read, in order |
|---|---|
| **New to the project** | [Product overview](product/overview.md) → [Architecture overview](architecture/overview.md) → [Flows](architecture/flows.md) → [Getting started](development/getting-started.md) → [Glossary](glossary.md) |
| **Building against the API** | [REST API](api/rest.md) → [Errors](api/errors.md) → [Webhooks for merchants](api/webhooks.md) → the examples in [`api/`](../api/) |
| **Changing a service** | [Services index](services/README.md) → the service's page → [Data model](data/data-model.md) → [Reliability](architecture/reliability.md) → [Testing](development/testing.md) → [Contributing](../CONTRIBUTING.md) |
| **Working on money movement** | [The ledger](data/ledger.md) → [wallet](services/wallet.md) → [transfer](services/transfer.md) → [Reliability](architecture/reliability.md) → [Decision records](architecture/decisions/README.md) |
| **Reviewing security** | [Security model](security/security-model.md) → [Architecture overview](architecture/overview.md) (trust boundaries) → [auth](services/auth.md) → [SECURITY.md](../SECURITY.md) |
| **Running it in production** | [Deployment](operations/deployment.md) → [Configuration](operations/configuration.md) → [Observability](operations/observability.md) → [Runbook](operations/runbook.md) |
| **Evaluating the design** | [Product overview](product/overview.md) → [Feature catalogue](product/features.md) → [Architecture overview](architecture/overview.md) → [Decision records](architecture/decisions/README.md) → [Testing](development/testing.md) (chaos game day) |

## Map of the documentation

```mermaid
flowchart LR
    index(["docs/README.md: you are here"])

    product["Product"]
    arch["Architecture"]
    svc["Services"]
    data["Data"]
    api["APIs"]
    sec["Security"]
    ops["Operations"]
    dev["Development"]

    index --> product
    index --> arch
    index --> svc
    index --> data
    index --> api
    index --> sec
    index --> ops
    index --> dev

    product --> overview["product/overview.md"]
    product --> features["product/features.md"]
    product --> glossary["glossary.md"]

    arch --> archov["architecture/overview.md"]
    arch --> flows["architecture/flows.md"]
    arch --> rel["architecture/reliability.md"]
    arch --> adr["architecture/decisions/"]

    svc --> svcidx["services/README.md"]
    svcidx --> gw["gateway.md"]
    svcidx --> au["auth.md"]
    svcidx --> wa["wallet.md"]
    svcidx --> tr["transfer.md"]
    svcidx --> no["notification.md"]
    svcidx --> wh["webhook.md"]
    svcidx --> tools["tools.md"]

    data --> dm["data/data-model.md"]
    data --> ledger["data/ledger.md"]

    api --> rest["api/rest.md"]
    api --> grpc["api/grpc.md"]
    api --> events["api/events.md"]
    api --> hooks["api/webhooks.md"]
    api --> errors["api/errors.md"]

    sec --> secm["security/security-model.md"]

    ops --> conf["operations/configuration.md"]
    ops --> dep["operations/deployment.md"]
    ops --> obs["operations/observability.md"]
    ops --> run["operations/runbook.md"]

    dev --> gs["development/getting-started.md"]
    dev --> test["development/testing.md"]
```

## Every document

### Product

| Document | What it covers |
|---|---|
| [product/overview.md](product/overview.md) | What Payments is, the problem it solves, who uses it, its principles, and what it deliberately is not |
| [product/features.md](product/features.md) | Every feature, how it behaves, its limits and defaults, and where it lives in the code |
| [glossary.md](glossary.md) | Every domain and technical term, from *advisory lock* to *velocity* |

### Architecture

| Document | What it covers |
|---|---|
| [architecture/overview.md](architecture/overview.md) | Context and container diagrams, the communication matrix, ports, trust boundaries, repository layout, layering, and the technology stack |
| [architecture/flows.md](architecture/flows.md) | Sequence diagrams for every flow: sign-up and tokens, deposits, transfer sagas (happy path, rejections, compensation, review), FX, reports, reconciliation, events, notifications, webhooks, shutdown, and tracing |
| [architecture/reliability.md](architecture/reliability.md) | Delivery guarantees, the outbox, idempotency, sagas, concurrency control, leader election, retries, timeouts, and graceful degradation |
| [architecture/decisions/](architecture/decisions/README.md) | Architecture Decision Records: why each major choice was made, and what it costs |

### Services

| Document | What it covers |
|---|---|
| [services/README.md](services/README.md) | All services at a glance: roles, ports, databases, dependencies, events |
| [services/gateway.md](services/gateway.md) | The public entry point: routing, middleware, rate limits, CORS, REST-to-gRPC translation |
| [services/auth.md](services/auth.md) | Users, passwords, access and refresh tokens, roles |
| [services/wallet.md](services/wallet.md) | The ledger, wallets, deposits, holds, FX, statements, the trial balance, reconciliation |
| [services/transfer.md](services/transfer.md) | Transfer sagas, the orchestrator, the risk engine, manual review |
| [services/notification.md](services/notification.md) | Event-driven email, idempotent delivery, dead letters and replay |
| [services/webhook.md](services/webhook.md) | Merchant endpoints, fan-out, signed delivery, retries, replay |
| [services/tools.md](services/tools.md) | `devca`, `eventlog`, `webhook-receiver`, and the `chaos` game-day harness |

### Data

| Document | What it covers |
|---|---|
| [data/data-model.md](data/data-model.md) | Every database, table, column, constraint, index, trigger and role, plus the migration history and the sqlc query catalogue |
| [data/ledger.md](data/ledger.md) | Double-entry accounting as implemented: the chart of accounts, posting recipes with worked examples, locking, rounding, reconciliation, reports |

### APIs

| Document | What it covers |
|---|---|
| [api/rest.md](api/rest.md) | Every public and internal HTTP endpoint, with requests, responses, headers and examples |
| [api/grpc.md](api/grpc.md) | The `wallet.v1` contract, authentication, idempotency, the error model, and client behaviour |
| [api/events.md](api/events.md) | The event envelope, streams, subjects, every event type and its consumers |
| [api/webhooks.md](api/webhooks.md) | The merchant integration guide: payloads, signatures, verification code, retries, replay |
| [api/errors.md](api/errors.md) | Every error code, its HTTP and gRPC status, and whether retrying helps |

### Security

| Document | What it covers |
|---|---|
| [security/security-model.md](security/security-model.md) | Threat model, authentication, authorization, mTLS, database privileges, edge hardening, secrets, supply chain, known gaps |
| [../SECURITY.md](../SECURITY.md) | How to report a vulnerability |

### Operations

| Document | What it covers |
|---|---|
| [operations/configuration.md](operations/configuration.md) | Every environment variable and flag of every binary, with defaults and validation |
| [operations/deployment.md](operations/deployment.md) | Host processes, Docker Compose, kind and Helm, the CI/CD pipeline, and a production-readiness checklist |
| [operations/observability.md](operations/observability.md) | Logs, every metric, traces, the dashboard, suggested alerts, profiling |
| [operations/runbook.md](operations/runbook.md) | On-call playbooks for every alert and symptom, plus routine procedures |

### Development

| Document | What it covers |
|---|---|
| [development/getting-started.md](development/getting-started.md) | Setting up, running, first API calls, code generation, adding features, troubleshooting |
| [development/testing.md](development/testing.md) | The test strategy, every test and what it proves, fuzzing, load tests, chaos engineering |
| [../CONTRIBUTING.md](../CONTRIBUTING.md) | Workflow, conventions, and the pull request checklist |
| [../CHANGELOG.md](../CHANGELOG.md) | What changed, and when |

## The system on one page

```mermaid
flowchart TB
    subgraph clients["Outside"]
        app["Customer apps"]
        merchant["Merchant webhook receivers"]
        opsTools["Ops tools: review, reports, pprof"]
    end

    subgraph platform["Payments"]
        gateway["gateway :8080"]
        auth["auth :8082"]
        wallet["wallet :8081 / gRPC :9081"]
        transfer["transfer :8083"]
        notification["notification :8084"]
        webhook["webhook :8085"]
        relayW["wallet outbox relay"]
        relayT["transfer outbox relay"]
        orch["saga orchestrator"]
        recon["reconciliation job, leader only"]
    end

    subgraph stores["State"]
        walletDB[("wallet DB: ledger, holds, quotes, idempotency, outbox, job_runs")]
        authDB[("auth DB: users, refresh_tokens")]
        transferDB[("transfer DB: transfers, steps, risk, audit_log, outbox")]
        notifDB[("notification DB: notifications, dead_letters")]
        hookDB[("webhook DB: endpoints, deliveries")]
        redis[("Redis")]
        js[["JetStream: WALLET and TRANSFER streams"]]
    end

    app --> gateway
    gateway --> auth
    gateway --> wallet
    gateway --> transfer
    gateway --> webhook
    gateway --> redis
    transfer --> orch
    orch -->|"Hold, Capture, Release"| wallet
    orch --> redis
    opsTools -->|mTLS| wallet
    opsTools -->|"mTLS + reviewer"| transfer
    wallet --> walletDB
    wallet --> recon
    recon --> walletDB
    auth --> authDB
    transfer --> transferDB
    walletDB --> relayW
    transferDB --> relayT
    relayW --> js
    relayT --> js
    js --> notification
    js --> webhook
    notification --> notifDB
    notification -->|"emails from auth"| auth
    webhook --> hookDB
    webhook --> merchant
```

## Conventions used in these docs

- **Amounts** are in minor units, as the API sends them: `1500` with `USD` means $15.00, and `1500` with `JPY` means ¥1,500.
- **Code links** are relative to the file they appear in, such as `../../internal/wallet/ledger.go`.
- **Names are real.** Environment variables, ports, tables, metrics, error codes and event types are spelled exactly as in the code, so you can search for them.
- **Diagrams** are Mermaid. GitHub renders them, and any Mermaid-aware editor previews them.
- **Limitations are stated.** Where something is development-only, missing, or a known gap, the page says so.
