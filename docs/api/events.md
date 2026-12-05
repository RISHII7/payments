# Event Catalog

Payments services announce facts about money as events on NATS JetStream. The wallet publishes to the `WALLET` stream and the transfer service to the `TRANSFER` stream; the notification and webhook services consume them. Events are written to a transactional **outbox** in the same database transaction as the change they describe and published by a relay, so an event exists if and only if its change committed. Delivery is at least once, JetStream drops duplicate publishes within ten minutes, and every consumer is idempotent by event ID. This document is the contract: the envelope, the streams, every event type with its schema and an example, the consumers, and the guarantees.

## Contents

- [Event flow](#event-flow)
- [The envelope](#the-envelope)
- [Naming and versioning](#naming-and-versioning)
- [Streams](#streams)
- [Event types](#event-types)
  - [wallet.wallet.created.v1](#walletwalletcreatedv1)
  - [wallet.deposit.completed.v1](#walletdepositcompletedv1)
  - [wallet.transfer.completed.v1](#wallettransfercompletedv1)
  - [wallet.conversion.completed.v1](#walletconversioncompletedv1)
  - [transfer.completed.v1](#transfercompletedv1)
  - [transfer.failed.v1](#transferfailedv1)
  - [transfer.review_required.v1](#transferreview_requiredv1)
- [When the transfer saga emits](#when-the-transfer-saga-emits)
- [Publishing: the outbox relay](#publishing-the-outbox-relay)
- [Consumers](#consumers)
- [Delivery guarantees](#delivery-guarantees)
- [Tracing across events](#tracing-across-events)
- [Operating the streams](#operating-the-streams)
- [Known gaps](#known-gaps)

Pattern background: [../architecture/reliability.md](../architecture/reliability.md). Outbox table: [../data/data-model.md](../data/data-model.md#outbox-wallet-and-transfer-share-this-shape).

---

## Event flow

```mermaid
flowchart LR
    subgraph Wallet["wallet service"]
        WTX["ledger transaction"] --> WOB[("outbox table")]
        WOB --> WR["outbox relay"]
    end
    subgraph Transfer["transfer service"]
        TTX["saga step"] --> TOB[("outbox table")]
        TOB --> TR["outbox relay"]
    end
    WR -->|"wallet.events.*"| WS[["WALLET stream"]]
    TR -->|"transfer.events.*"| TS[["TRANSFER stream"]]
    WS -->|"durable notification"| N["notification service"]
    TS -->|"durable notification"| N
    TS -->|"durable webhook"| H["webhook service"]
    WS -.->|"durable eventlog, dev tool"| E["cmd/eventlog"]
    N --> M["email via SMTP"]
    H --> R["merchant endpoints"]
```

## The envelope

Every event, from every service, travels in the same envelope ([`internal/platform/events`](../../internal/platform/events/events.go)):

| Field | Type | Meaning |
|---|---|---|
| `id` | UUID (v7) | Unique per event. Time-sortable. Consumers skip IDs they've seen. Also the NATS `Nats-Msg-Id`. |
| `type` | string | What happened and the version of `data`, e.g. `wallet.transfer.completed.v1`. |
| `aggregate_id` | UUID | What it happened to: a wallet or a transfer. |
| `occurred_at` | RFC 3339 timestamp, UTC | When the event was created (inside the business transaction). |
| `data` | object | The type-specific payload below. |

```json
{
  "id": "0193a8f7-5e6f-7a80-9b1c-2d3e4f5a6b7c",
  "type": "transfer.completed.v1",
  "aggregate_id": "0193a8f7-4d5e-7f60-8172-8394a5b6c7d8",
  "occurred_at": "2026-12-06T09:21:00.398712Z",
  "data": { "...": "..." }
}
```

The payload is stored in the outbox as `json` (not `jsonb`) so the published bytes are exactly the bytes written.

## Naming and versioning

| Element | Rule | Example |
|---|---|---|
| Event type | `<service>.<thing>.<what happened>.v<N>` | `wallet.deposit.completed.v1` |
| Subject | `<service>.events.` + type without the service prefix | `wallet.events.deposit.completed.v1` |
| Stream | One per publishing service, uppercase | `WALLET`, `TRANSFER` |
| Filters | Consumers filter on subject wildcards | `transfer.events.>`, `wallet.events.transfer.completed.v1` |
| Versioning | A breaking change to `data` is a **new version**, published next to the old one; consumers migrate, then the old version stops | `…v2` |

Contracts live in Go: [`walletevents`](../../internal/wallet/walletevents/events.go) and [`transferevents`](../../internal/transfer/transferevents/events.go).

## Streams

Each publishing service creates or updates its stream at startup with `natsx.EnsureStream` (`CreateOrUpdateStream`), so config changes roll out with a deploy. Consumers wait for the stream (`natsx.WaitForStream`) rather than creating it.

| Setting | `WALLET` | `TRANSFER` |
|---|---|---|
| Subjects | `wallet.events.>` | `transfer.events.>` |
| Description | "Everything that happens to wallets" | — |
| Storage | File | File |
| Replicas | `WALLET_NATS_REPLICAS` (default 1, 1–5; 3 in production) | `TRANSFER_NATS_REPLICAS` (default 1, 1–5) |
| Retention | Limits: events stay whether read or not | Limits (default) |
| Max age | 30 days | 30 days |
| Max bytes | 1 GiB, discard oldest | unlimited (default) |
| Duplicate window | 10 minutes | 10 minutes |
| Created by | wallet service | transfer service |

Thirty days of retention lets a new consumer replay history and a broken one catch up after a fix.

---

## Event types

### Summary

| Type | Subject | Stream | Aggregate | Emitted by | Consumed by |
|---|---|---|---|---|---|
| `wallet.wallet.created.v1` | `wallet.events.wallet.created.v1` | `WALLET` | wallet ID | `Store.CreateAccount` (wallets only) | eventlog |
| `wallet.deposit.completed.v1` | `wallet.events.deposit.completed.v1` | `WALLET` | wallet ID | `Store.Deposit` | eventlog |
| `wallet.transfer.completed.v1` | `wallet.events.transfer.completed.v1` | `WALLET` | sender wallet ID | `Store.Transfer`, `Store.SettleHold` (capture) | notification, eventlog |
| `wallet.conversion.completed.v1` | `wallet.events.conversion.completed.v1` | `WALLET` | sell wallet ID | `Store.Convert` | eventlog |
| `transfer.completed.v1` | `transfer.events.completed.v1` | `TRANSFER` | transfer ID | saga reaches `completed` | notification, webhook |
| `transfer.failed.v1` | `transfer.events.failed.v1` | `TRANSFER` | transfer ID | saga reaches `failed` or `reversed` | notification, webhook |
| `transfer.review_required.v1` | `transfer.events.review_required.v1` | `TRANSFER` | transfer ID | saga enters `in_review` | notification, webhook |

The wallet's events share one nested shape for wallets:

| `Wallet` field | Type | Meaning |
|---|---|---|
| `id` | UUID | Wallet ID |
| `owner_id` | UUID | The user who owns it |
| `currency` | string | ISO 4217 |

### `wallet.wallet.created.v1`

A customer opened a wallet. `data` is a `Wallet`.

```json
{
  "id": "0193a8f3-1d2f-7000-8000-000000000001",
  "type": "wallet.wallet.created.v1",
  "aggregate_id": "0193a8f3-1d2e-7f40-8a9b-0c1d2e3f4a5b",
  "occurred_at": "2026-12-06T09:16:11.902Z",
  "data": {
    "id": "0193a8f3-1d2e-7f40-8a9b-0c1d2e3f4a5b",
    "owner_id": "0193a8f2-6b1c-7d2e-9f30-4a5b6c7d8e9f",
    "currency": "USD"
  }
}
```

### `wallet.deposit.completed.v1`

Money came into a wallet from outside (debit `settlement`, credit wallet).

| Field | Type | Meaning |
|---|---|---|
| `transaction_id` | UUID | Ledger transaction |
| `wallet` | `Wallet` | The credited wallet |
| `amount` | int64 | Minor units of the wallet's currency |

```json
{
  "id": "0193a8f4-0a1c-7000-8000-000000000002",
  "type": "wallet.deposit.completed.v1",
  "aggregate_id": "0193a8f3-1d2e-7f40-8a9b-0c1d2e3f4a5b",
  "occurred_at": "2026-12-06T09:17:40.125Z",
  "data": {
    "transaction_id": "0193a8f4-0a1b-7c2d-8e3f-405162738495",
    "wallet": {"id": "0193a8f3-1d2e-7f40-8a9b-0c1d2e3f4a5b", "owner_id": "0193a8f2-6b1c-7d2e-9f30-4a5b6c7d8e9f", "currency": "USD"},
    "amount": 5000
  }
}
```

### `wallet.transfer.completed.v1`

Money moved from one wallet to another: either a direct wallet transfer, or the **capture** of a saga's hold (in which case the ledger movement is `holds` → receiver, but `from` is still the sender's wallet).

| Field | Type | Meaning |
|---|---|---|
| `transaction_id` | UUID | Ledger transaction that credited the receiver |
| `from` | `Wallet` | Sender |
| `to` | `Wallet` | Receiver |
| `amount` | int64 | Minor units |

```json
{
  "id": "0193a8f7-5e70-7000-8000-000000000003",
  "type": "wallet.transfer.completed.v1",
  "aggregate_id": "0193a8f3-1d2e-7f40-8a9b-0c1d2e3f4a5b",
  "occurred_at": "2026-12-06T09:21:00.390Z",
  "data": {
    "transaction_id": "0193a8f7-5e6e-7aaa-8bbb-cccdddeeefff",
    "from": {"id": "0193a8f3-1d2e-7f40-8a9b-0c1d2e3f4a5b", "owner_id": "0193a8f2-6b1c-7d2e-9f30-4a5b6c7d8e9f", "currency": "USD"},
    "to": {"id": "0193a8f3-9e8d-7c6b-8a59-483726150493", "owner_id": "0193a8f2-7777-7888-8999-aaaabbbbcccc", "currency": "USD"},
    "amount": 1500
  }
}
```

The notification service emails the **receiver** (`to.owner_id`): "You received 15.00 USD".

### `wallet.conversion.completed.v1`

A customer sold one currency for another between their own wallets.

| Field | Type | Meaning |
|---|---|---|
| `transaction_id` | UUID | Ledger transaction |
| `quote_id` | UUID | The quote used |
| `from` | `Wallet` | Sell wallet |
| `to` | `Wallet` | Buy wallet |
| `sold` | int64 | Minor units of `from` currency, excluding the fee |
| `fee` | int64 | On top, in `from` currency |
| `bought` | int64 | Minor units of `to` currency |
| `rate` | string | Decimal rate, `to` per `from`, e.g. `"0.9215"` |

```json
{
  "id": "0193a8f6-9c90-7000-8000-000000000004",
  "type": "wallet.conversion.completed.v1",
  "aggregate_id": "0193a8f3-1d2e-7f40-8a9b-0c1d2e3f4a5b",
  "occurred_at": "2026-12-06T09:20:05.000Z",
  "data": {
    "transaction_id": "0193a8f6-9c8d-7e6f-8a5b-4c3d2e1f0a9b",
    "quote_id": "0193a8f6-2b3c-7d4e-9f50-61728394a5b6",
    "from": {"id": "0193a8f3-1d2e-7f40-8a9b-0c1d2e3f4a5b", "owner_id": "0193a8f2-6b1c-7d2e-9f30-4a5b6c7d8e9f", "currency": "USD"},
    "to": {"id": "0193a8f6-0000-7111-8222-333344445555", "owner_id": "0193a8f2-6b1c-7d2e-9f30-4a5b6c7d8e9f", "currency": "EUR"},
    "sold": 10000,
    "fee": 50,
    "bought": 9215,
    "rate": "0.9215"
  }
}
```

### Transfer event data

All three transfer events share one `data` shape ([`transferevents.Transfer`](../../internal/transfer/transferevents/events.go)):

| Field | Type | Meaning |
|---|---|---|
| `id` | UUID | Transfer ID |
| `user_id` | UUID | Sender user |
| `from_wallet_id` | UUID | |
| `to_wallet_id` | UUID | |
| `amount` | int64 | Minor units |
| `currency` | string | |
| `state` | string | `completed`, `failed`, `reversed` or `in_review` |
| `failure_reason` | string | Omitted when empty; see [errors.md](errors.md#transfer-failure-reasons) |

### `transfer.completed.v1`

The saga finished and the receiver has the money.

```json
{
  "id": "0193a8f7-5e6f-7a80-9b1c-2d3e4f5a6b7c",
  "type": "transfer.completed.v1",
  "aggregate_id": "0193a8f7-4d5e-7f60-8172-8394a5b6c7d8",
  "occurred_at": "2026-12-06T09:21:00.398Z",
  "data": {
    "id": "0193a8f7-4d5e-7f60-8172-8394a5b6c7d8",
    "user_id": "0193a8f2-6b1c-7d2e-9f30-4a5b6c7d8e9f",
    "from_wallet_id": "0193a8f3-1d2e-7f40-8a9b-0c1d2e3f4a5b",
    "to_wallet_id": "0193a8f3-9e8d-7c6b-8a59-483726150493",
    "amount": 1500,
    "currency": "USD",
    "state": "completed"
  }
}
```

Email to the sender: "You sent 15.00 USD".

### `transfer.failed.v1`

The transfer is over and **nothing moved**: either it was refused before any hold (`state: failed`), or the hold was returned (`state: reversed`).

```json
{
  "id": "0193a8f7-ab00-7000-8000-000000000005",
  "type": "transfer.failed.v1",
  "aggregate_id": "0193a8f7-aaaa-7bbb-8ccc-ddddeeeeffff",
  "occurred_at": "2026-12-06T09:22:10.080Z",
  "data": {
    "id": "0193a8f7-aaaa-7bbb-8ccc-ddddeeeeffff",
    "user_id": "0193a8f2-6b1c-7d2e-9f30-4a5b6c7d8e9f",
    "from_wallet_id": "0193a8f3-1d2e-7f40-8a9b-0c1d2e3f4a5b",
    "to_wallet_id": "0193a8f3-9e8d-7c6b-8a59-483726150493",
    "amount": 900000,
    "currency": "USD",
    "state": "failed",
    "failure_reason": "insufficient_funds"
  }
}
```

Email to the sender: "Your transfer of 9000.00 USD didn't go through", body "Reason: insufficient_funds. Nothing left your wallet."

### `transfer.review_required.v1`

Risk screening asked for a human review. The money is **held**, and the transfer waits in `in_review` until a reviewer approves or rejects it, or `TRANSFER_REVIEW_TIMEOUT` (24 h) passes.

```json
{
  "id": "0193a8f8-0000-7000-8000-000000000006",
  "type": "transfer.review_required.v1",
  "aggregate_id": "0193a8f8-1234-7567-89ab-cdef01234567",
  "occurred_at": "2026-12-06T09:25:00.000Z",
  "data": {
    "id": "0193a8f8-1234-7567-89ab-cdef01234567",
    "user_id": "0193a8f2-6b1c-7d2e-9f30-4a5b6c7d8e9f",
    "from_wallet_id": "0193a8f3-1d2e-7f40-8a9b-0c1d2e3f4a5b",
    "to_wallet_id": "0193a8f3-9e8d-7c6b-8a59-483726150493",
    "amount": 150000,
    "currency": "USD",
    "state": "in_review"
  }
}
```

The risk reasons are not in the event; they are in the `risk_decisions` table. Email to the sender: "Your transfer of 1500.00 USD is being reviewed".

## When the transfer saga emits

Only three moments of a saga produce events ([`enqueue`](../../internal/transfer/store.go)); intermediate states (`pending`, `funds_held`, `compensating`) produce none.

```mermaid
stateDiagram-v2
    [*] --> pending
    pending --> funds_held
    pending --> in_review: emits review_required
    pending --> failed: emits failed
    in_review --> funds_held
    in_review --> compensating
    funds_held --> completed: emits completed
    funds_held --> compensating
    compensating --> reversed: emits failed
    completed --> [*]
    failed --> [*]
    reversed --> [*]
```

A completed saga therefore produces **two** events from two services: `wallet.transfer.completed.v1` (from the capture, in the wallet's transaction) and `transfer.completed.v1` (from the state change, in the transfer service's transaction). The notification service uses one to email the receiver and the other to email the sender.

```mermaid
sequenceDiagram
    participant O as "transfer orchestrator"
    participant W as wallet
    participant WO as "wallet outbox"
    participant TO as "transfer outbox"
    participant N as notification
    O->>W: Capture hold
    W->>WO: wallet.transfer.completed.v1, same tx as the ledger entries
    W-->>O: captured
    O->>TO: transfer.completed.v1, same tx as state completed
    WO-->>N: via relay and WALLET stream
    N->>N: email receiver, You received
    TO-->>N: via relay and TRANSFER stream
    N->>N: email sender, You sent
```

## Publishing: the outbox relay

[`outbox.Relay`](../../internal/platform/outbox/relay.go) runs in the wallet and transfer services.

```mermaid
sequenceDiagram
    participant PG as Postgres
    participant R as Relay
    participant JS as JetStream
    Note over PG: business tx commits, trigger runs pg_notify outbox
    PG-->>R: NOTIFY outbox on a dedicated LISTEN connection
    R->>PG: BEGIN, SELECT up to 100 unpublished ORDER BY seq FOR UPDATE SKIP LOCKED
    loop each row in order
        R->>JS: PublishMsg subject, payload, Nats-Msg-Id = event id, traceparent
        JS-->>R: ack, or duplicate ack
    end
    R->>PG: UPDATE published_at = now() for those published, COMMIT
    Note over R: on a publish error stop the batch so nothing overtakes it
```

| Behaviour | Value |
|---|---|
| Batch size | 100 events per transaction |
| Order | By `outbox.seq`; a failed publish stops the batch so later events don't overtake it |
| Wake-up | Postgres `NOTIFY outbox` (sent at commit by a statement trigger) |
| Fallback polling | 50 ms, doubling to `MaxWait` = 5 s when idle |
| Full batch | Runs again immediately |
| Multiple replicas | `FOR UPDATE SKIP LOCKED` lets several relays share the work without publishing the same rows at once |
| NATS down | Publishing fails fast (`ReconnectBufSize(-1)`), events wait in the outbox, payments continue; readiness does not depend on NATS for wallet and transfer |
| Shutdown | Relays stop **after** the HTTP and gRPC servers drain, so events from the last requests are published |
| Metrics | `outbox_pending_events`, `outbox_lag_seconds` |
| Reconciliation | `outbox_lag` check fires when the oldest unpublished event is older than 5 minutes |

## Consumers

| Consumer (durable name) | Service | Stream | Filter subjects | Deliver policy | Ack wait | Max deliver | Max ack pending | Handling |
|---|---|---|---|---|---|---|---|---|
| `notification` | notification | `TRANSFER` | `transfer.events.>` | New | 30 s | 5 | 100 | Email the sender |
| `notification` | notification | `WALLET` | `wallet.events.transfer.completed.v1` | New | 30 s | 5 | 100 | Email the receiver |
| `webhook` | webhook | `TRANSFER` | `transfer.events.>` | New | 30 s | unlimited (server default) | server default | Fan out to endpoints |
| `eventlog` | `cmd/eventlog` (dev tool) | `WALLET` | `wallet.events.>` | All | 30 s | 5 | server default | Print to stdout |

All use explicit acks and pull consumption (`consumer.Consume`). `DeliverNew` means a newly created consumer starts at the next event ("no emails about last month"); `eventlog` starts from the first stored event.

### Notification consumer outcomes

```mermaid
flowchart TB
    M["message"] --> D{"decode envelope, has id?"}
    D -- no --> P["permanent error"]
    D -- yes --> C{"type we email about?"}
    C -- no --> ACK["Ack"]
    C -- yes --> U["look up email from auth, cached 1 min"]
    U -- "user 404" --> P
    U -- error --> T["transient error"]
    U --> S["insert notifications row and send SMTP in one tx"]
    S -- "already sent" --> ACK
    S -- ok --> ACK
    S -- "SMTP 5xx" --> P
    S -- "other error" --> T
    T --> N{"deliveries < 5?"}
    N -- yes --> NAK["NakWithDelay, 1s doubling to 1 min, jitter"]
    N -- no --> DL["dead_letters row, Term"]
    P --> DL
```

Handling has a 15 s budget (half the ack wait). Dead letters increment `notification_dead_letters_total` and are replayed with `make replay-dead-letters` (`notification -replay-dead-letters`), which runs them through the same idempotent code.

### Webhook fan-out outcomes

| Result | Action |
|---|---|
| Envelope or `data` doesn't decode | `Term` (logged, dropped) |
| Database error | `NakWithDelay(5s)` |
| Success | Insert one `webhook_deliveries` row per matching endpoint (`ON CONFLICT DO NOTHING`), wake the worker if any, `Ack` |

## Delivery guarantees

| Guarantee | Mechanism |
|---|---|
| No event without its change, no change without its event | Outbox row written in the business transaction |
| At least once from outbox to stream | Relay marks rows published only after JetStream acks; a crash in between publishes again |
| Duplicate publishes stored once | `Nats-Msg-Id` = event ID, 10-minute `Duplicates` window |
| At least once from stream to consumer | Explicit acks; unacked messages are redelivered after 30 s |
| Effectively once side effects | Notification: `notifications.event_id` primary key in the same transaction as the send. Webhook: `UNIQUE (endpoint_id, event_id)`. Receivers dedupe on `Webhook-Id`. |
| Ordering | Per service, by outbox sequence, best effort. Not guaranteed across services or across concurrent relay replicas; consumers must not depend on order. |

## Tracing across events

The trace context of the business transaction is saved in `outbox.trace_context` (W3C `traceparent`/`tracestate` via `telemetry.Carry`). The relay continues that trace in a `publish <subject>` producer span and injects it into the NATS message headers (`natsx.HeaderCarrier`). Consumers extract it and start `process <subject>` (notification) or `fan out <subject>` (webhook) consumer spans. In Jaeger a transfer shows as one trace from the HTTP request through every saga step, publish, email and webhook fan-out.

## Operating the streams

```bash
# Watch wallet events live (durable: resumes where it stopped).
go run ./cmd/eventlog                 # NATS_URL defaults to nats://localhost:4222

# Stream and consumer state, from the NATS monitoring port.
curl -s localhost:8222/jsz?streams=true | jq '.account_details[0].stream_detail[] | {name, state: .state.messages}'
curl -s 'localhost:8222/jsz?consumers=true' | jq '.account_details[0].stream_detail[].consumer_detail[] | {name, num_pending, num_ack_pending}'

# Unpublished events in each outbox.
docker compose exec -T postgres psql -U payments -d wallet -c "SELECT count(*), min(created_at) FROM outbox WHERE published_at IS NULL"
```

The chaos tool ([`cmd/chaos`](../../cmd/chaos)) checks after every game day that every outbox is empty and every consumer has nothing pending ("every event delivered").

## Known gaps

- **Unused wallet events.** `wallet.wallet.created.v1`, `wallet.deposit.completed.v1` and `wallet.conversion.completed.v1` have no production consumer (only the development `eventlog`).
- **Direct wallet transfers email the receiver only.** `wallet.transfer.completed.v1` from `WalletService.Transfer` or the wallet's REST `POST /v1/transfers` has no matching `transfer.*` event, so the sender gets no email.
- **No published schema registry.** Schemas are Go structs; this document is the human contract.
- **Outbox rows are never deleted.**
- **The webhook consumer has no `MaxDeliver`**, so a persistent database error is retried every 5 seconds indefinitely.
