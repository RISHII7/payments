# 0001. Split into services, each with its own database

**Status:** Accepted

This record explains why Payments is six services rather than one, and why each has its own database and database roles.

## Contents

- [Context](#context)
- [Decision](#decision)
- [Consequences](#consequences)

## Context

The platform has capabilities with very different shapes:

- **Identity** (auth): CPU- and memory-heavy password hashing (64 MiB per argon2id hash), small data.
- **Ledger** (wallet): the system of record for money, write-heavy, must be the most protected.
- **Workflow** (transfer): long-running sagas that call the ledger and wait hours for reviewers.
- **Side effects** (notification, webhook): talk to the outside world (SMTP servers, merchants) and fail in ways the ledger must never feel.
- **Edge** (gateway): faces the internet.

In one process, a slow SMTP server, a burst of logins, or a merchant's dead endpoint would compete with payments for the same threads, connections and memory. With one shared schema, any code could read or change any table, including the ledger.

## Decision

We will build one service per capability: gateway, auth, wallet, transfer, notification and webhook, each a separate binary under [`cmd/`](../../../cmd/).

We will give each service its own database (`auth`, `wallet`, `transfer`, `notification`, `webhook`) and two roles per database ([00-roles.sql](../../../deploy/postgres/00-roles.sql), [01-create-databases.sql](../../../deploy/postgres/01-create-databases.sql)):

- `<svc>_owner` owns the database and runs migrations;
- `<svc>_app` is what the service runs as: data only, never schema.

`CONNECT` is revoked from `PUBLIC`, and each app role may connect only to its own database. Services never read each other's tables: they call APIs or consume events.

```mermaid
flowchart LR
    subgraph pg["Postgres server"]
        a[("auth")]
        w[("wallet")]
        t[("transfer")]
        n[("notification")]
        h[("webhook")]
    end
    auth -->|"auth_app"| a
    wallet -->|"wallet_app"| w
    transfer -->|"transfer_app"| t
    notification -->|"notification_app"| n
    webhook -->|"webhook_app"| h
    transfer -->|"gRPC"| wallet
    notification -->|"HTTPS"| auth
    wallet -.->|"events"| notification
    transfer -.->|"events"| notification
    transfer -.->|"events"| webhook
```

## Consequences

**Easier**

- A failure stays where it starts: SMTP down only stalls notifications; NATS down only delays events (outboxes hold them).
- Each service scales on its own (the Helm chart autoscales the wallet 2–4 replicas).
- The ledger's blast radius is small: only the wallet's code, as `wallet_app`, touches money tables.
- Schemas can evolve per service.

**Harder**

- No cross-database transactions. Moving money between services needs a saga ([0006](0006-orchestrated-sagas-with-holds.md)), and telling others needs an outbox ([0005](0005-transactional-outbox-nats-jetstream.md)).
- No cross-service joins: the notification service must ask auth for email addresses, and caches them.
- More moving parts to deploy, observe and secure; hence mTLS ([0008](0008-mtls-service-identity.md)) and tracing ([0014](0014-tracing-through-outbox-and-nats.md)).

**Accepted risk:** all five databases share one Postgres server in the provided manifests. Isolation is by database and role, not by hardware; a production deployment may split them.
