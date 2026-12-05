# Architecture decision records

An architecture decision record (ADR) captures one significant decision: the forces at play when it was made, what was decided, and what follows from it, good and bad. These records were reconstructed from the code and its comments, which explain almost every choice in place; each ADR links to the code that carries it out. Read them to understand why the system is shaped the way it is before you change it.

## Contents

- [Format](#format)
- [Index](#index)
- [How the decisions fit together](#how-the-decisions-fit-together)
- [Writing a new ADR](#writing-a-new-adr)

## Format

Every record follows Michael Nygard's template:

| Section | Holds |
|---|---|
| **Title** | `NNNN. Short imperative phrase` |
| **Status** | Proposed, Accepted, Deprecated, or Superseded by NNNN. All records below are Accepted. |
| **Context** | The problem and the forces: what had to be true, what could go wrong. |
| **Decision** | What we do, stated actively: "We will…" |
| **Consequences** | What becomes easier, what becomes harder, and what we now have to live with. |

Records are immutable once accepted: to change a decision, write a new record that supersedes the old one, and update the old one's status.

## Index

| # | Decision | Area |
|---|---|---|
| [0001](0001-microservices-database-per-service.md) | Split into services, each with its own database | Structure |
| [0002](0002-double-entry-append-only-ledger.md) | Keep money in a double-entry, append-only ledger; derive balances | Money |
| [0003](0003-integer-money-fixed-point-rates.md) | Represent money as int64 minor units and FX rates as fixed-point int64 | Money |
| [0004](0004-idempotency-keys-postgres-redis.md) | Make money-moving requests idempotent, with keys in Postgres and a Redis cache | Reliability |
| [0005](0005-transactional-outbox-nats-jetstream.md) | Publish events through a transactional outbox to NATS JetStream | Messaging |
| [0006](0006-orchestrated-sagas-with-holds.md) | Run transfers as orchestrated sagas over wallet holds | Workflow |
| [0007](0007-ed25519-jwt-rotating-refresh-tokens.md) | Authenticate users with Ed25519 JWTs and rotating refresh tokens | Security |
| [0008](0008-mtls-service-identity.md) | Authenticate services with mTLS certificates that name them | Security |
| [0009](0009-grpc-inside-rest-at-the-edge.md) | Use gRPC between services and REST at the edge | Interfaces |
| [0010](0010-sqlc-and-pgx.md) | Write SQL, generate Go with sqlc, run it with pgx | Persistence |
| [0011](0011-leader-election-advisory-lock.md) | Elect a leader with a Postgres advisory lock for scheduled jobs | Operations |
| [0012](0012-pure-risk-rules.md) | Make risk rules pure functions of pre-gathered signals | Risk |
| [0013](0013-standard-webhooks-ssrf-safe.md) | Sign webhooks per Standard Webhooks and deliver them SSRF-safely | Integrations |
| [0014](0014-tracing-through-outbox-and-nats.md) | Carry OpenTelemetry traces through the outbox and NATS | Observability |
| [0015](0015-embedded-migrations-owner-role.md) | Embed migrations in binaries and run them as the owner role | Operations |
| [0016](0016-distroless-containers-helm.md) | Ship distroless, read-only containers, deployed by one Helm chart | Operations |

## How the decisions fit together

```mermaid
flowchart TB
    D1["0001 database per service"] --> D5["0005 outbox and JetStream"]
    D1 --> D9["0009 gRPC inside, REST outside"]
    D1 --> D6["0006 sagas with holds"]
    D2["0002 double-entry ledger"] --> D6
    D3["0003 integer money"] --> D2
    D4["0004 idempotency keys"] --> D6
    D5 --> D6
    D5 --> D13["0013 webhooks"]
    D5 --> D14["0014 tracing through events"]
    D7["0007 JWT users"] --> D8["0008 mTLS services"]
    D9 --> D8
    D10["0010 sqlc and pgx"] --> D2
    D11["0011 leader election"] --> R["reconciliation job"]
    D2 --> R
    D12["0012 pure risk rules"] --> D6
    D15["0015 embedded migrations"] --> D16["0016 distroless and Helm"]
```

The money core (0002, 0003) makes every posting provably balanced. Because services own their data (0001), moving money across services needs sagas (0006), which need idempotent steps (0004) and reliable events (0005). Security splits into who the user is (0007) and who the calling service is (0008). The rest keeps it operable.

## Writing a new ADR

1. Copy the format above into `NNNN-short-title.md`, with the next free number.
2. Write the Context before the Decision: if you can't state the forces, the decision isn't ready.
3. List real consequences, including the costs.
4. Add it to the index, and link it from the code it affects, in a comment.
