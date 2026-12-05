# Reliability Playbook

Payments moves money, so "it usually works" is not good enough: every request may be retried, every process may die between any two lines, every network hop may time out after the work was done, and every dependency may disappear for a while. This document explains, mechanism by mechanism, how the system keeps three promises under those conditions — **no money is lost, none is made up, none moves twice** — and what each component does when something it depends on is down. Every number here is the value in the code; links point to where it lives. For the request-by-request view, see [flows.md](flows.md).

## Contents

1. [Delivery guarantees at a glance](#1-delivery-guarantees-at-a-glance)
2. [The ledger's own invariants](#2-the-ledgers-own-invariants)
3. [Transactional outbox](#3-transactional-outbox)
4. [Idempotency engine](#idempotency-engine)
5. [Saga orchestration](#saga-orchestration)
6. [Concurrency control](#6-concurrency-control)
7. [Leader election and scheduled jobs](#7-leader-election-and-scheduled-jobs)
8. [Idempotent consumers](#8-idempotent-consumers)
9. [Retry and backoff catalogue](#9-retry-and-backoff-catalogue)
10. [Timeout catalogue](#10-timeout-catalogue)
11. [Graceful degradation matrix](#11-graceful-degradation-matrix)
12. [Health, readiness and draining](#12-health-readiness-and-draining)
13. [Startup resilience](#13-startup-resilience)
14. [Proof: the chaos game day](#14-proof-the-chaos-game-day)
15. [Known limitations](#15-known-limitations)

---

## 1. Delivery guarantees at a glance

Distributed systems cannot deliver *exactly once* over a network; they can deliver *at least once* and make the receiver idempotent, which gives **effectively once**. The table says which applies where, and which mechanism provides it.

| Operation | Guarantee | Mechanism | Code |
|---|---|---|---|
| Posting a ledger transaction | Atomic: all entries or none; balanced per currency or rejected at `COMMIT` | One DB transaction; deferred constraint triggers `transactions_balanced`, `entries_balanced` | [000001_init_ledger.up.sql](../../db/wallet/migrations/000001_init_ledger.up.sql) |
| Deposit, direct wallet transfer, FX conversion | Exactly once per `(user, Idempotency-Key)` | Idempotency key completed in the same transaction as the money | [idempotency/store.go](../../internal/platform/idempotency/store.go) |
| Creating a transfer saga | Exactly once per `(user_id, idempotency_key)` | `UNIQUE (user_id, idempotency_key)` + `ON CONFLICT DO NOTHING` | [transfers.sql](../../db/transfer/queries/transfers.sql) |
| Saga step calls to the wallet (`Hold`, `Capture`, `Release`) | At-least-once calls, **effectively once** effect | Hold ID = transfer ID; repeating a settled step with the same terms is a no-op | [holds.go](../../internal/wallet/holds.go) |
| Saga state transitions | Exactly once | Optimistic `version` check in `AdvanceTransfer` / `RetryTransfer` | [store.go](../../internal/transfer/store.go) |
| Event creation | Exactly once, iff the business change commits | Outbox row in the same transaction | [events.go](../../internal/wallet/events.go), [transfer/store.go](../../internal/transfer/store.go) |
| Event publication to NATS | At least once; duplicates within 10 min dropped by JetStream | `Nats-Msg-Id` = event ID, stream `Duplicates: 10m` | [relay.go](../../internal/platform/outbox/relay.go) |
| Event consumption | At least once (explicit acks, redelivery) | JetStream durable consumers | [consume.go](../../internal/notification/consume.go), [fanout.go](../../internal/webhook/fanout.go) |
| Notification record | Effectively once per event | `notifications.event_id PRIMARY KEY` | [store.go](../../internal/notification/store.go) |
| Email actually sent | At least once (rare duplicate, see below) | Send happens inside the DB transaction, before `COMMIT` | [store.go](../../internal/notification/store.go) |
| Webhook delivery row | Effectively once per (endpoint, event) | `UNIQUE (endpoint_id, event_id)` | [000001_webhooks.up.sql](../../db/webhook/migrations/000001_webhooks.up.sql) |
| Webhook POST to a merchant | At least once; stable `Webhook-Id` lets receivers dedupe | Retry schedule + lease expiry | [worker.go](../../internal/webhook/worker.go) |
| Scheduled job (reconciliation) | At most once per slot, on one leader | Advisory lock + `UNIQUE (job, slot)` | [jobs.go](../../internal/platform/jobs/jobs.go) |
| Velocity counter increment | Once per transfer | Redis `ZADD NX` on member `id:amount` | [velocity.lua](../../internal/transfer/risk/velocity.lua) |
| Refresh token use | Once; a second use revokes the family | Row lock + `rotated_at` | [auth/service.go](../../internal/auth/service.go) |

```mermaid
flowchart LR
    subgraph EO["Exactly once, inside one database transaction"]
        L["Ledger posting"]
        K["Idempotency key"]
        O["Outbox row"]
        S["Saga state + step history"]
    end
    subgraph ALO["At least once, across the network"]
        P["Relay publish"]
        C["Consumer delivery"]
        G["Saga gRPC calls"]
        H["Webhook POST"]
    end
    subgraph EFF["Effectively once, at the receiver"]
        JS["JetStream Msg-Id dedupe"]
        NPK["notifications PK"]
        WU["webhook_deliveries UNIQUE"]
        HID["hold id = transfer id"]
        RID["receiver dedupes Webhook-Id"]
    end
    O --> P --> JS
    C --> NPK
    C --> WU
    G --> HID
    H --> RID
```

---

## 2. The ledger's own invariants

Before any distributed mechanism, the database itself refuses to record wrong money:

| Invariant | Enforced by |
|---|---|
| Every transaction has entries, and debits = credits **per currency** | Deferred constraint triggers calling `check_transaction_balanced()` at `COMMIT` |
| An entry's currency equals its account's currency | Composite FK `entries (account_id, currency) → accounts (id, currency)` |
| Amounts are positive | `CHECK (amount > 0)` on `entries`, `holds`, `transfers`, `fx_quotes` |
| History is never rewritten | `BEFORE UPDATE OR DELETE` triggers raising `restrict_violation` **and** `REVOKE UPDATE, DELETE ON transactions, entries FROM wallet_app` (migration 000009) |
| Balances are never stored, always derived | View `account_balances` sums entries |
| One wallet per owner and currency | Partial unique index `accounts_wallet_owner_currency_idx` |
| A wallet has an owner, a system account never does | `CHECK ((kind = 'wallet') = (owner_id IS NOT NULL))` |
| A settled hold has its settling transaction | `CHECK ((status = 'held') = (settle_tx_id IS NULL))` |
| A quote is used at most once | `fx_quotes.transaction_id UNIQUE` |
| A completed idempotency key has its response | `CHECK ((status = 'completed') = (response_code IS NOT NULL AND response_body IS NOT NULL))` |
| A failed/compensating/reversed transfer says why | `CHECK ((state IN ('compensating','failed','reversed')) = (failure_reason <> ''))` |

And, after the fact, the nightly [reconciliation](#7-leader-election-and-scheduled-jobs) re-checks the global ones from a snapshot.

---

## 3. Transactional outbox

**Problem:** a service must change its database *and* publish an event. Doing both directly is a dual write: a crash between them loses the event or publishes a lie.

**Solution:** write the event to an `outbox` table **in the same transaction** as the change; a separate relay publishes committed rows.

```mermaid
flowchart LR
    subgraph TX["One Postgres transaction"]
        BIZ["Business rows: entries, holds, transfers"]
        OB["INSERT outbox: event_id, subject, payload json, trace_context"]
    end
    TX -- COMMIT --> TRG["Statement trigger outbox_notify: pg_notify outbox"]
    TRG --> LIS["Relay listener: LISTEN outbox on a hijacked connection"]
    LIS -- wake --> REL["Relay.PublishBatch"]
    REL -- "SELECT unpublished ORDER BY seq LIMIT 100 FOR UPDATE SKIP LOCKED" --> TX2["Relay transaction"]
    REL -- "PublishMsg, Nats-Msg-Id = event_id, traceparent header" --> JS["JetStream stream WALLET or TRANSFER"]
    REL -- "UPDATE published_at WHERE seq = ANY" --> TX2
```

### Properties

| Property | How |
|---|---|
| An event exists iff its change committed | Same transaction; `NOTIFY` is transactional and fires only on commit |
| Order | `seq` is an identity column; the relay reads `ORDER BY seq` and **stops at the first publish failure** so nothing overtakes it |
| Several relays (replicas) never publish the same row at the same time | `FOR UPDATE SKIP LOCKED` |
| Crash after publish, before marking | Row is republished; both copies carry `Nats-Msg-Id = event_id`; the stream's `Duplicates: 10 * time.Minute` window stores it once |
| Bytes preserved | `payload json` (not `jsonb`, which would reorder keys) |
| Small hot index | Partial index `outbox_unpublished_idx ON outbox (seq) WHERE published_at IS NULL` |
| Trace continuity | `trace_context jsonb` is extracted, a producer span is started, and injected into NATS headers |
| Partial success | What did publish is still marked, even if a later row failed |

### Relay loop timing ([relay.go](../../internal/platform/outbox/relay.go))

```mermaid
stateDiagram-v2
    [*] --> Publish
    Publish --> Publish: full batch of 100, go again now
    Publish --> Wait: fewer than 100
    Wait --> Publish: NOTIFY wake, wait reset to 50ms
    Wait --> Publish: timer fired, wait doubles up to MaxWait 5s
    Wait --> [*]: context cancelled
```

| Parameter | Value |
|---|---|
| `BatchSize` | 100 events per transaction |
| Minimum wait | 50 ms |
| `MaxWait` | 5 s (doubling while idle) |
| Listener reconnect | 5 s after a failed `LISTEN`; polling continues meanwhile |
| Shutdown | Relay has its own context: it keeps publishing while servers drain, and stops after them |

### Observability

`outbox_pending_events` and `outbox_lag_seconds` ([metrics.go](../../internal/platform/outbox/metrics.go)) are read from the database at every scrape. The Grafana "Outbox lag" panel plots the latter; the reconciliation's `outbox_lag` check flags any event waiting more than 5 minutes.

---

## Idempotency engine

Every request that moves money in the wallet carries an `Idempotency-Key` (1–255 characters). The engine in [internal/platform/idempotency](../../internal/platform/idempotency) guarantees the work runs once per `(scope, key)`, where scope is the authenticated user's ID — keys are client-chosen, so they are only unique per caller.

### What identifies a request

| Field | REST | gRPC |
|---|---|---|
| Scope | caller's user ID | caller's user ID |
| Key | `Idempotency-Key` header | `idempotency_key` field |
| Fingerprint | SHA-256 of `METHOD PATH\n` + the decoded body re-encoded (so whitespace and field order don't matter, any value does) | SHA-256 of `gRPC <full method>\n` + deterministic protobuf encoding of the request |

### Lifecycle of a key

```mermaid
stateDiagram-v2
    [*] --> absent
    absent --> in_progress: claim INSERT, expires_at now + 24h
    in_progress --> completed: work + UPDATE in the same transaction
    in_progress --> absent: work failed, release DELETE
    in_progress --> in_progress: abandoned over 1 min, taken over, locked_at = now
    completed --> completed: same fingerprint, replay stored bytes
    completed --> absent: Cleanup deletes after expires_at
```

### Decision table for an incoming request

| Redis cache | Postgres row | Fingerprint | Outcome |
|---|---|---|---|
| hit | — | same | Replay from Redis (`Idempotent-Replayed: true`) |
| hit | — | different | `422 idempotency_key_reused` |
| miss / down | none | — | Claim and run |
| miss / down | `completed` | same | Replay from Postgres, then cache it |
| miss / down | any | different | `422 idempotency_key_reused` |
| miss / down | `in_progress`, `locked_at` < 1 min ago | same | `409 request_in_progress` |
| miss / down | `in_progress`, older than the 1 min lease | same | Take over and run |
| miss / down | vanished between insert and lock (released a moment ago) | — | `409 request_in_progress` (retry) |

### Why it is safe

```mermaid
sequenceDiagram
    participant R1 as Request 1
    participant R2 as "Request 2, same key"
    participant PG as Postgres
    R1->>PG: INSERT key in_progress, commit
    R2->>PG: INSERT key, conflict
    R2->>PG: SELECT FOR UPDATE, in_progress, recent
    R2-->>R2: 409 request_in_progress
    R1->>PG: BEGIN, move money, UPDATE key completed WHERE status in_progress, COMMIT
    R2->>PG: retry, SELECT FOR UPDATE, completed
    R2-->>R2: replay R1's response byte for byte
```

- **Work and completion commit together.** If the process dies mid-work, nothing committed; after the 1-minute lease a retry takes the key over.
- **The completion is conditional** (`WHERE status = 'in_progress'`). If another request completed it first, this one's update touches 0 rows and it rolls back with `ErrInProgress` — its money never moved.
- **Failures release the key** with a 5-second, cancellation-proof `DELETE`, so a client can fix a 422 and resend with the same key. If even that fails, the lease expires.
- The whole attempt is wrapped in `postgres.Retry` for serialization failures and deadlocks.

| Constant | Value | Purpose |
|---|---|---|
| `TTL` | 24 h | How long a key is remembered — covers a phone offline overnight |
| `lease` | 1 min | When an `in_progress` claim counts as abandoned |
| `cacheTTL` | 1 h | Redis copy of completed responses |
| Cleanup interval | 1 h (`keys.Cleanup(ctx, time.Hour)` in [cmd/wallet/main.go](../../cmd/wallet/main.go)) | Deletes expired keys |

The transfer service does **not** use this engine; a transfer's idempotency is the `UNIQUE (user_id, idempotency_key)` constraint on `transfers` itself, plus a terms comparison on replay ([http.go](../../internal/transfer/http.go)).

---

## Saga orchestration

A transfer touches money in the wallet and state in the transfer service — two databases. It runs as an **orchestrated saga**: a durable state machine in the `transfers` table, driven step by step by [`Orchestrator`](../../internal/transfer/saga.go), with compensation when a later step is refused.

### State machine

```mermaid
stateDiagram-v2
    [*] --> pending: POST /v1/transfers, 202
    pending --> funds_held: screen allow, Hold ok
    pending --> in_review: screen review, Hold ok
    pending --> failed: screen deny, or Hold rejected
    in_review --> funds_held: reviewer approves
    in_review --> compensating: reviewer rejects, or review_timed_out
    funds_held --> completed: Capture ok
    funds_held --> compensating: Capture rejected
    compensating --> reversed: Release ok, retried until it is
    completed --> [*]
    failed --> [*]
    reversed --> [*]
```

`transitions` in [state.go](../../internal/transfer/state.go) is the authority; `Advance` refuses any move not listed. `Final()` = no outgoing transitions.

### The saga as data

| State | Step name | Action | On success | On `Rejection` | Event written on entering |
|---|---|---|---|---|---|
| `pending` | `hold` | screen, then `HoldService.Hold` | `funds_held` (or `in_review` if screened to review) | `failed` | — |
| `in_review` | `review` | `timedOut` (always rejects; only claimed after the timeout) | — | `compensating` | `transfer.review_required.v1` on entering `in_review` |
| `funds_held` | `capture` | `HoldService.Capture` | `completed` | `compensating` | — |
| `compensating` | `release` | `HoldService.Release` | `reversed` | *none — retried* | — |
| `completed` | — | — | — | — | `transfer.completed.v1` |
| `failed` / `reversed` | — | — | — | — | `transfer.failed.v1` |

### Orchestrator parameters

| Field | Default | Meaning |
|---|---|---|
| `BatchSize` | 10 | Transfers per claim; each runs in its own goroutine |
| `Lease` | 10 s | Claim sets `next_attempt_at = now + Lease`; longer than any step (wallet calls get 3 s) |
| `Poll` | 1 s | Idle polling interval; `Wake()` short-circuits it |
| `Backoff` | 1 s | First retry delay |
| `Store.ReviewTimeout` | 24 h (`TRANSFER_REVIEW_TIMEOUT`) | When an `in_review` transfer becomes due |

### Retry delay

```
d     = min(Backoff << min(attempts, 16), 1 minute)
delay = d/2 + random(0 .. d/2)          // "half jitter"
```

| attempts | d | delay range |
|---|---|---|
| 0 | 1 s | 0.5 – 1 s |
| 1 | 2 s | 1 – 2 s |
| 2 | 4 s | 2 – 4 s |
| 3 | 8 s | 4 – 8 s |
| 4 | 16 s | 8 – 16 s |
| 5 | 32 s | 16 – 32 s |
| ≥ 6 | 60 s | 30 – 60 s |

There is no maximum number of attempts: a transient error (wallet down, timeout) is retried forever, at most once a minute. `attempts` resets to 0 whenever the transfer advances.

### What makes it safe

```mermaid
flowchart TD
    C["Claim: UPDATE ... FOR UPDATE SKIP LOCKED, version+1, lease 10s"] --> S["Step runs with context.WithoutCancel"]
    S --> R{"Result"}
    R -- ok --> A["AdvanceTransfer WHERE id AND state AND version"]
    R -- Rejection --> A2["AdvanceTransfer to the rejected state"]
    R -- other error --> RT["RetryTransfer WHERE id AND version, attempts+1"]
    A --> V{"rows?"}
    A2 --> V
    RT --> V
    V -- 1 --> OK["committed with transfer_steps and outbox in one tx"]
    V -- 0 --> ST["ErrStale: someone else moved it, log and drop"]
```

| Hazard | Defence |
|---|---|
| Two orchestrators pick the same transfer | `FOR UPDATE SKIP LOCKED` in `ClaimTransfers` |
| A slow orchestrator finishes after its lease expired and another one took over | `version` was bumped by the second claim; the stale `AdvanceTransfer` matches 0 rows → `ErrStale` |
| Crash after the wallet call, before recording it | Lease expires, step re-runs; the wallet call is idempotent (hold ID = transfer ID) |
| Timeout where the call actually succeeded | Same: retry is the same idempotent call |
| Shutdown in the middle of a step | Steps run with `context.WithoutCancel(ctx)`: a step that has started finishes and is recorded; the orchestrator stops before the relay |
| A step history that lies | `transfer_steps` rows are inserted in the same transaction as the state change; `transfer_app` cannot `UPDATE`/`DELETE` them |
| Compensation that gives up | `release` has no rejected target: every error is retried |
| Money held forever in review | `in_review` is due again at `ReviewTimeout` and rejected as `review_timed_out` |
| Screening counted twice on retry | Velocity uses `ZADD NX`; note `risk_decisions` *does* get a new row each time the `pending` step is re-screened |

Metrics: `transfers_finished_total{state}`, `transfer_step_retries_total{step}`, `risk_decisions_total{decision}` ([metrics.go](../../internal/transfer/metrics.go)). `loadtest/sagas.sql` (`make sagas`) reports saga latency percentiles from the 202 to the final state.

---

## 6. Concurrency control

| Technique | Where | Why |
|---|---|---|
| Row locks `SELECT … FOR UPDATE` on accounts (`LockAccount`) | Wallet transfer, hold, conversion | Balance check and debit are atomic with respect to other movers of the same account |
| Lock both accounts **in UUID byte order** (`lockInOrder`) | [transfer.go](../../internal/wallet/transfer.go), FX convert | Two transfers A→B and B→A can never wait on each other: no deadlocks |
| Explicit `READ COMMITTED` (`pgx.TxOptions{IsoLevel: pgx.ReadCommitted}`) | `Store.tryTx`, idempotency `attempt` | Row-lock reasoning depends on each statement seeing work committed before it started; a different server default must not silently break that |
| `postgres.Retry`: up to `MaxAttempts` = 5, full jitter starting at 10 ms, doubling, on `40001` (serialization_failure) and `40P01` (deadlock_detected) | [retry.go](../../internal/platform/postgres/retry.go) | Both errors mean nothing happened; the whole transaction is re-run. `Store.inTx` skips it when already inside a caller's transaction |
| `FOR UPDATE` on `refresh_tokens` | `GetRefreshTokenForUpdate` | Two refreshes with one token take turns; the second sees it rotated |
| `FOR UPDATE` on `fx_quotes` | `LockQuote` | Two conversions of one quote take turns; the second sees it used |
| `FOR UPDATE` on `holds` | `LockHold` | A capture and a release of one hold cannot both succeed |
| `FOR UPDATE` on `idempotency_keys` | `existing` | Deciding replay vs in-progress vs takeover is race-free |
| `FOR UPDATE SKIP LOCKED` queues | `outbox`, `transfers` claim, `webhook_deliveries` claim | Many workers share work without blocking or double-processing |
| Optimistic concurrency `version` | `transfers` | Lease holders can't overwrite each other |
| Redis Lua scripts | rate limiter, velocity | Redis runs a script atomically; `TestLimiterIsAtomic`, `TestVelocityIsAtomic` prove no lost updates; both use Redis's own `TIME` so instances agree on the clock |

`TestConcurrentTransfersConserveMoney` and `TestBooksBalanceUnderLoad` ([internal/wallet](../../internal/wallet)) hammer these paths concurrently and assert that the total is conserved and the books balance.

---

## 7. Leader election and scheduled jobs

Some work must run on exactly one replica: the reconciliation.

```mermaid
flowchart TD
    E["Elector.Run, every replica"] --> CONN["pgx.Connect: a connection of its own, not from the pool"]
    CONN --> LOCK["SELECT pg_advisory_lock hashtext wallet-jobs, blocks until free"]
    LOCK --> LEAD["leading: jobs_leader = 1, start Runner.Run"]
    LEAD --> PING{"every 5s: ping the session"}
    PING -- ok --> PING
    PING -- failed --> LOST["lost the session and the lock: stop jobs, wait, close conn"]
    LEAD -- shutdown --> STEP["stepping down: cancel jobs, wait for them, then close conn"]
    LOST --> RETRY["wait 5s, campaign again"]
    RETRY --> CONN
```

| Aspect | Detail |
|---|---|
| Lock scope | Postgres session; if the process, the connection or the network dies, Postgres frees it and the next waiting replica acquires it |
| Why not a pooled connection | The pool would hand the session (and the lock) to someone else |
| Handover order | Deferred calls cancel the jobs, **wait for them**, and only then close the connection — two leaders never run jobs at once |
| Slot computation | `Job.Next(t) = (t − At).Truncate(Every) + Every + At` — every replica computes the same slots without talking |
| Belt and braces | `INSERT INTO job_runs (job, slot) ON CONFLICT DO NOTHING RETURNING id` — a slot already claimed is skipped, even if two replicas think they lead |
| Overlap | Each run gets `context.WithDeadline(ctx, j.Next(slot))` |
| History | `job_runs.status` `running` → `succeeded`/`failed`, `summary jsonb`, written with `context.WithoutCancel` so even a cancelled run is recorded |
| Metrics | `jobs_leader` (sums to 1 across replicas), `job_runs_total{job,status}`, `reconciliation_discrepancies` |
| Migrations | `postgres.Migrate` relies on golang-migrate's own advisory lock, so concurrent `-migrate` runs are safe |

---

## 8. Idempotent consumers

| Consumer | Durable name | Stream / filter | Dedupe key | Duplicate behaviour |
|---|---|---|---|---|
| Notification | `notification` | `TRANSFER` `transfer.events.>` | `notifications.event_id` PK | `INSERT … ON CONFLICT DO NOTHING` returns 0 → "already sent, skipping", ack |
| Notification | `notification` | `WALLET` `wallet.events.transfer.completed.v1` | same | same |
| Webhook fan-out | `webhook` | `TRANSFER` `transfer.events.>` | `UNIQUE (endpoint_id, event_id)` | Inserts nothing, acks |
| Dead-letter store | — | — | `PRIMARY KEY (stream, seq)` | Re-dead-lettering is a no-op |
| `cmd/eventlog` (dev tool) | `eventlog` | `WALLET` `wallet.events.>` | — | prints again |

**The email duplicate window.** `Store.Deliver` inserts the `notifications` row, sends SMTP, then commits. If the send succeeds and the commit fails (or the process dies right after sending), the row rolls back and the message is redelivered — the user may get a second email. The inserted-but-uncommitted row *does* stop two concurrent deliveries of the same event from both sending (the second waits on the row lock). `Message-ID` is set to the event ID so mail systems can drop the copy.

---

## 9. Retry and backoff catalogue

| Where | Trigger | Attempts | Delay | Code |
|---|---|---|---|---|
| gRPC client → wallet: `GetWallet`, `GetBalance` | `UNAVAILABLE` | 3 | 0.1 s → 1 s, ×2 | [walletclient](../../internal/wallet/walletclient/client.go) |
| gRPC client → wallet: `Deposit`, `Transfer`, all `HoldService` | `UNAVAILABLE`, `ABORTED` | 3 | 0.2 s → 2 s, ×2 | same; `retryThrottling` maxTokens 10, ratio 0.1 |
| Postgres transaction | `40001`, `40P01` | 5 | full jitter, 10 ms doubling | [retry.go](../../internal/platform/postgres/retry.go) |
| Saga step | any non-rejection error | unlimited | `min(1s << n, 1m)`, half jitter | [saga.go](../../internal/transfer/saga.go) |
| Outbox relay | publish error | unlimited | next loop: 50 ms → 5 s | [relay.go](../../internal/platform/outbox/relay.go) |
| Outbox `LISTEN` | connection error | unlimited | 5 s | same |
| Leader campaign | any error | unlimited | 5 s | [leader.go](../../internal/platform/jobs/leader.go) |
| Notification consumer | transient error | `MaxDeliver` 5 | `min(1s << (n−1), 1m)`, half jitter via `NakWithDelay` | [consume.go](../../internal/notification/consume.go) |
| Notification redelivery after crash | no ack within `AckWait` | until `MaxDeliver` | 30 s | same |
| Webhook fan-out | DB error | unlimited (no `MaxDeliver` set) | `NakWithDelay(5s)` | [fanout.go](../../internal/webhook/fanout.go) |
| Webhook delivery | network error or non-2xx | 8 attempts | 5 s, 5 m, 30 m, 2 h, 5 h, 10 h, 10 h, each + up to 10 % | [worker.go](../../internal/webhook/worker.go) |
| Webhook delivery after worker crash | lease expiry | — | 1 min | `ClaimDue` |
| NATS connection | disconnect | unlimited (`MaxReconnects(-1)`) | 1 s | [natsx.go](../../internal/platform/natsx/natsx.go) |
| Redis client | — | **none** (`MaxRetries = -1`, `DialerRetries = 1`) | — | [redis.go](../../internal/platform/redis/redis.go): a slow cache is worse than none |
| `cmd/chaos` client | no answer, 5xx, 429, `request_in_progress` | until 2 min | random up to a cap doubling from 250 ms to 5 s | [cmd/chaos/client.go](../../cmd/chaos/client.go) |
| Webhook receiver (merchant) | — | — | — | Should dedupe on `Webhook-Id` |

---

## 10. Timeout catalogue

| Layer | Timeout | Value | Code |
|---|---|---|---|
| Gateway server | `ReadHeaderTimeout` | 5 s (slowloris) | [cmd/gateway/main.go](../../cmd/gateway/main.go) |
| Gateway server | `ReadTimeout` | 10 s | same |
| Gateway server | `WriteTimeout` | 15 s | same |
| Gateway server | `IdleTimeout` | 60 s | same |
| Gateway server | `MaxHeaderBytes` | 16 KiB | same |
| Gateway route | auth | 5 s | [gateway.go](../../internal/gateway/gateway.go) |
| Gateway route | wallet, transfer, webhook, fx | 3 s | same |
| Gateway route | statement.csv | 1 min | same |
| Gateway proxy transport | dial / response headers / idle | 2 s / 10 s / 90 s | [proxy.go](../../internal/gateway/proxy.go) |
| Every other service | `ReadHeaderTimeout` | 5 s | `cmd/*/main.go` |
| Wallet gRPC client | per call, retries included | 5 s (gateway), 3 s (transfer) | `walletclient.New(..., timeout)` |
| gRPC server | `MaxConnectionAge` + grace | 30 s + 10 s, so clients rebalance onto new replicas | [interceptors.go](../../internal/platform/grpcx/interceptors.go) |
| Notification → auth | HTTP client | 5 s | [cmd/notification/main.go](../../cmd/notification/main.go) |
| Notification message handling | context | 15 s (`ackWait / 2`) | [consume.go](../../internal/notification/consume.go) |
| SMTP | connection deadline | the message context's deadline | [sender.go](../../internal/notification/sender.go) |
| Webhook fan-out handling | context | 15 s | [fanout.go](../../internal/webhook/fanout.go) |
| Webhook delivery | whole request / dial / TLS | 10 s / 5 s / 5 s | [client.go](../../internal/webhook/client.go) |
| Redis | dial / read / write | 500 ms / 200 ms / 200 ms | [redis.go](../../internal/platform/redis/redis.go) |
| Postgres | connect / startup ping | 5 s / 5 s | [postgres.go](../../internal/platform/postgres/postgres.go) |
| NATS | connect | 2 s | [natsx.go](../../internal/platform/natsx/natsx.go) |
| NATS stream setup | `EnsureStream` | 5 s | same |
| Readiness checks | all checks together | 2 s | [health.go](../../internal/platform/health/health.go) |
| Docker health probe | HTTP | 2 s | `health.Probe` |
| Outbox metrics / reconciliation gauge | query | 1 s | metrics files |
| Idempotency key release | cancellation-proof | 5 s | [store.go](../../internal/platform/idempotency/store.go) |
| Shutdown | `*_SHUTDOWN_TIMEOUT` | 10 s | `cmd/*/config.go` |
| Drain | `*_DRAIN_DELAY` | 0 (Compose), 5 s (Helm `drainDelay`) | [values.yaml](../../deploy/helm/payments/values.yaml) |
| Kubernetes | `terminationGracePeriodSeconds` | 30 s | [deployment.yaml](../../deploy/helm/payments/templates/deployment.yaml) |

> **Note — statement downloads vs the gateway's `WriteTimeout`.** The statement route has a 1-minute context timeout, but `http.Server.WriteTimeout` on the gateway is 15 s and applies to the whole response write. A statement that takes longer than ~15 s to stream through the gateway is likely to be cut short by the server before the route's own timeout. The comment next to `WriteTimeout` ("longer than any upstream timeout") predates the 1-minute report route. Worth revisiting if large statements become common.

---

## 11. Graceful degradation matrix

What happens when one dependency is unavailable, with everything else healthy.

### Postgres down

| Service | Behaviour |
|---|---|
| wallet, auth, transfer, notification, webhook | `/readyz` fails the `postgres` check → removed from load balancing; requests that reach them fail with `500 internal`. On startup, `NewPool` pings and the process exits (Kubernetes restarts it; `startupProbe` allows a minute). |
| gateway | Stays ready (it has no checks by design); upstream calls fail → `502 upstream_unavailable` / `504 upstream_timeout` / mapped gRPC errors. |
| wallet jobs | Leader's session ping fails → steps down; re-campaigns every 5 s. |
| relays | Publish batches fail; nothing is lost (events are in the database). |
| notification / webhook consumers | Writes fail → transient → `NakWithDelay`; notification may dead-letter after 5 deliveries (dead-lettering also needs Postgres, so it `Nak`s instead). |
| transfer sagas | Paused; resume from the table when Postgres is back. |

### Redis down

| Service | Behaviour |
|---|---|
| gateway | Rate limiter **fails open**: request allowed, warning `rate limiter unavailable, request allowed`. No `X-RateLimit-*` headers. |
| wallet | Idempotency fast path skipped, Postgres decides (warning `idempotency cache unavailable, using postgres`). Startup logs `redis unreachable, idempotency keys use postgres only` and continues. |
| transfer | Velocity unavailable → `RecentUnknown` → rule `velocity_unknown` → **Review**. Every new transfer is held and parked in `in_review` until a reviewer decides or 24 h pass. This is deliberate: *never fail open with money, never let a cache stop every payment*. |
| everything | Readiness never checks Redis. |

### NATS down

| Service | Behaviour |
|---|---|
| wallet, transfer | Keep serving. Events accumulate in `outbox`; `outbox_lag_seconds` grows; reconciliation reports `outbox_lag` after 5 min. Publishing fails immediately (`ReconnectBufSize(-1)`: no in-memory buffer that dies with the process). Required at **startup** (stream must exist). |
| notification, webhook | `/readyz` fails the `nats` check. Consumers resume from their durable position on reconnect. |
| chaos game day | Stops NATS for 30 s and verifies every event is eventually delivered. |

### Wallet down

| Caller | Behaviour |
|---|---|
| gateway wallet routes | gRPC client retries `UNAVAILABLE` up to 3 times, then `502 upstream_unavailable` (or `504`). Statements/FX proxies → 502/504. |
| transfer sagas | `DescribeWallet` / `Hold` / `Capture` / `Release` fail → retried with backoff indefinitely; states stay `pending`/`funds_held`/`compensating`. New transfers are still accepted (`202`). |

### Auth down

| Caller | Behaviour |
|---|---|
| Clients | Register/login/refresh/logout/me → 502/504. **Existing access tokens keep working everywhere** — every service verifies them locally with the public key — until they expire (≤ 15 min). |
| notification | Email lookups fail (unless cached in the last minute) → retried → dead-lettered after 5 deliveries; `make replay-dead-letters` later. |

### Transfer service down

New transfers through the gateway → 502. In-flight sagas are simply paused; any replica resumes them from the table.

### SMTP (Mailpit / provider) down

Transient → retried up to 5 deliveries → dead letters. A `5xx` SMTP reply (e.g. no such mailbox) is permanent → dead letter immediately.

### Merchant webhook receiver down or slow

Each delivery follows the 8-attempt schedule (~27.6 h); then `failed`. The user can replay via the API. A slow receiver (> 10 s) counts as down.

### Jaeger / OTLP collector down

The batch exporter's errors go to the OTel error handler (warning `telemetry`); requests are unaffected. With `OTEL_EXPORTER_OTLP_ENDPOINT` unset, tracing is fully off.

### Prometheus / Grafana down

No effect on the services.

```mermaid
flowchart LR
    subgraph Hard["Hard dependencies: readiness fails"]
        PG[("Postgres")]
        NATSN["NATS for notification and webhook"]
    end
    subgraph Soft["Soft dependencies: degrade, keep serving"]
        RD[("Redis")]
        NATSW["NATS for wallet and transfer: outbox buffers"]
        AU["Auth: tokens verify offline"]
        SMTP["SMTP: retries, dead letters"]
        RCV["Merchant receivers: retry schedule"]
        OTEL["Jaeger"]
    end
```

---

## 12. Health, readiness and draining

[`internal/platform/health`](../../internal/platform/health/health.go):

| Probe | Path | Checks | Rationale |
|---|---|---|---|
| Liveness | `GET /healthz` | nothing | If it checked the database, an outage would restart every instance — which fixes nothing and makes it worse |
| Readiness | `GET /readyz` | per service, 2 s total | "Can I do my job right now?" |
| Drain | readiness returns `503 {"status":"draining"}` | — | Set first on SIGTERM |

| Service | Readiness checks | Probe port |
|---|---|---|
| gateway | none — if it checked upstreams, one bad service would take every gateway out | `metrics` 9080 |
| wallet | `postgres` (+ gRPC health server set `NOT_SERVING` on shutdown) | 8081 |
| auth | `postgres` | 8082 |
| transfer | `postgres` | 8083 |
| notification | `postgres`, `nats` | 8084 |
| webhook | `postgres`, `nats` | 8085 |

Container images have no shell or curl, so the binary checks itself: `/service -healthcheck` calls `health.Probe`, which GETs `http://127.0.0.1:<port>/readyz` ([Dockerfile](../../Dockerfile) `HEALTHCHECK`, every 1 s during a 30 s start period, then every 10 s).

Kubernetes probes ([deployment.yaml](../../deploy/helm/payments/templates/deployment.yaml)): `startupProbe` `/healthz` every 2 s × 30 (a minute to start), `livenessProbe` `/healthz` every 10 s, `readinessProbe` `/readyz` every 5 s. Rolling updates use `maxSurge: 1, maxUnavailable: 0`, and a `PodDisruptionBudget` with `maxUnavailable: 1`.

Shutdown order is in [flows.md § v](flows.md#v-graceful-shutdown).

---

## 13. Startup resilience

| Concern | Behaviour |
|---|---|
| Configuration | Every missing/invalid variable is reported **at once**, exit code 2 ([config.go](../../internal/platform/config/config.go)) |
| Postgres | Pinged at startup; unreachable → exit 1 |
| NATS (wallet, transfer) | Connect and `EnsureStream` (create or update, idempotent) at startup |
| NATS streams (notification, webhook) | `WaitForStream` polls every second until the publishing service has created it — Kubernetes starts pods in any order |
| Redis | Lazy; never blocks startup |
| Migrations | A separate one-shot `-migrate` run as the owner role (Compose `*-migrate` service, Kubernetes `initContainer`), embedded in the binary so an image always carries exactly its schema ([db/migrations.go](../../db/migrations.go)) |
| Ordering in Compose | `depends_on` with `service_healthy` / `service_completed_successfully` |

---

## 14. Proof: the chaos game day

`go run ./cmd/chaos -faults chaos/gameday.sh` (after `make chaos-up`) is an executable argument that the mechanisms above work together.

```mermaid
flowchart LR
    subgraph Setup
        SU["20 customers, 50 USD each, plus 1 EUR wallet"]
    end
    subgraph Load["Load: 20 transfers per second for 1 min"]
        L1["1 to 5 USD to a random customer"]
        L2["1 in 50 to the EUR wallet: held, then reversed"]
        L3["Every request retried with the same key until a final answer"]
    end
    subgraph Faults["chaos/gameday.sh"]
        F1["kill wallet 15s"]
        F2["kill transfer 10s"]
        F3["stop NATS 30s"]
        F4["Toxiproxy 2500ms latency to wallet gRPC 20s"]
        F5["Toxiproxy cut to wallet gRPC 15s"]
        F6["restart Postgres"]
    end
    subgraph Verdicts
        V["6 invariants checked against the databases"]
    end
    SU --> L1
    SU --> L2
    L1 --> L3
    L2 --> L3
    L3 --> V
    F1 --> F2
    F2 --> F3
    F3 --> F4
    F4 --> F5
    F5 --> F6
    F6 --> V
```

Toxiproxy ([deploy/chaos/toxiproxy.json](../../deploy/chaos/toxiproxy.json)) sits between the gateway and the transfer service (`:18083`) and between the transfer service and the wallet's gRPC port (`:19081`).

After the load, the harness waits up to 3 min (`-settle`) for every saga to end and every outbox and consumer to drain, then checks ([cmd/chaos/check.go](../../cmd/chaos/check.go)):

| # | Promise | Check |
|---|---|---|
| 1 | every request made one transfer | each sent key maps to exactly one `transfers` row whose ID the API returned; count of rows = count of requests |
| 2 | no transfer stuck | every transfer is `completed`, `failed` or `reversed` |
| 3 | the ledger agrees with every saga | completed ⇒ hold `captured` to the receiver; reversed ⇒ hold `released` to the sender; failed ⇒ no hold; amounts match |
| 4 | every balance matches its transfers | each wallet = deposit − sent + received over completed transfers; total = what was deposited |
| 5 | every event delivered | `outbox` empty in both databases, and no pending/ack-pending messages on any consumer |
| 6 | the reconciliation finds nothing | the next `reconcile` run after the settle has 0 discrepancies |

Exit code 0 prints **"No money lost, made up, or moved twice."**; any failure exits 1. `chaos/saga.sql` prints the step-by-step history of the transfer that needed the most retries, showing the exponential backoff in action.

---

## 15. Known limitations

| Limitation | Impact | Where |
|---|---|---|
| Email can be sent twice in a crash between SMTP send and commit | Rare duplicate email; `Message-ID` helps | [notification/store.go](../../internal/notification/store.go) |
| Webhook fan-out consumer has no `MaxDeliver` | A permanently failing (non-decode) DB error would be retried indefinitely every 5 s | [fanout.go](../../internal/webhook/fanout.go) |
| Re-screening on a retried `pending` step writes another `risk_decisions` row | History shows repeated assessments; decision may differ if signals changed | [saga.go](../../internal/transfer/saga.go) |
| Redis outage sends **all** transfers to review | Safe for money, but a review backlog; they auto-reverse after 24 h | [screen.go](../../internal/transfer/screen.go) |
| Single Postgres, single Redis, single NATS node in Compose and kind | No HA in the provided environments; stream replicas configurable via `*_NATS_REPLICAS` | [docker-compose.yml](../../docker-compose.yml), [deploy/kind/infra.yaml](../../deploy/kind/infra.yaml) |
| Gateway `WriteTimeout` 15 s vs 1-minute statement route | Long statements may be cut | [cmd/gateway/main.go](../../cmd/gateway/main.go) |
| Notification `DeliverNewPolicy` | A brand-new consumer does not email about history (by design) | [consume.go](../../internal/notification/consume.go) |
| Logout does not invalidate access tokens | Up to `AUTH_ACCESS_TOKEN_TTL` of continued access | [auth/service.go](../../internal/auth/service.go) |
