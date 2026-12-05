# 0005. Publish events through a transactional outbox to NATS JetStream

**Status:** Accepted

This record explains how a service tells others that something happened, without ever announcing a change that rolled back or losing one that committed.

## Contents

- [Context](#context)
- [Decision](#decision)
- [Consequences](#consequences)

## Context

Writing to the database and publishing to a broker are two writes to two systems. Publish first, and a rollback leaves an event about nothing. Commit first, and a crash before publishing loses the event. The broker may also be down while the database is up, and payments must not stop for it.

## Decision

We will write events to an `outbox` table **in the same transaction** as the change they describe, and relay them to NATS JetStream afterwards ([outbox relay](../../../internal/platform/outbox/relay.go), migrations [wallet 000004](../../../db/wallet/migrations/000004_outbox.up.sql), [transfer 000002](../../../db/transfer/migrations/000002_outbox.up.sql)).

- **Outbox row:** `seq` (identity, publish order), `event_id` (UUIDv7, unique), `subject`, `payload` as `json` (keeps our bytes exactly; `jsonb` would reorder keys), `trace_context`, `published_at`.
- **Relay:** selects up to 100 unpublished rows `ORDER BY seq FOR UPDATE SKIP LOCKED`, publishes each in order with `Nats-Msg-Id = event_id`, stops at the first failure so nothing overtakes it, marks the published ones, commits.
- **Wake-up:** an `AFTER INSERT ... FOR EACH STATEMENT` trigger calls `pg_notify('outbox')`; the relay `LISTEN`s on a dedicated connection, and otherwise polls with backoff from 50 ms to 5 s.
- **Deduplication:** streams keep a 10-minute `Duplicates` window, so a relay crash between publish and mark stores the event once.
- **Streams:** `WALLET` (`wallet.events.>`) and `TRANSFER` (`transfer.events.>`), file storage, 30-day retention, replicas configurable (`*_NATS_REPLICAS`). Each publisher creates or updates its own stream at startup (`EnsureStream`); consumers wait for it (`WaitForStream`).
- **Consumers** are durable, explicit-ack, and idempotent on `event_id`.

```mermaid
flowchart LR
    subgraph tx["One database transaction"]
        CH["business change"]
        OB["INSERT outbox row"]
    end
    tx -->|"COMMIT fires NOTIFY outbox"| RL["relay"]
    RL -->|"PublishMsg, Nats-Msg-Id"| JS[["JetStream stream"]]
    RL -->|"UPDATE published_at"| OBT[("outbox")]
    JS --> C1["notification consumer"]
    JS --> C2["webhook consumer"]
    JS --> C3["eventlog"]
```

## Consequences

**Easier**

- An event exists if and only if its change committed.
- NATS can be down: events wait (`outbox_pending_events`, `outbox_lag_seconds`, reconciliation's `outbox_lag` check), and payments continue. The wallet's readiness doesn't depend on NATS.
- Events are ordered per outbox; several relay replicas share the work safely.
- 30 days of history lets a new consumer replay, or a broken one catch up.

**Harder**

- Delivery is at least once: every consumer must deduplicate.
- Events arrive after the commit, with a small lag.
- Ordering is per publishing service, not global.
- Each publishing service carries a relay goroutine and a dedicated `LISTEN` connection.
