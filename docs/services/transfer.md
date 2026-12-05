# Transfer service

The transfer service moves money between wallets as a **saga**: a sequence of idempotent steps against the wallet's `HoldService`, recorded in its own database so that it survives crashes, timeouts and restarts. A client's `POST /v1/transfers` is accepted at once with `202 Accepted` and a URL to follow; an orchestrator then screens the transfer with a rule-based risk engine, holds the sender's money, and either captures it into the receiver's wallet, parks it for a human reviewer, or gives it back. Every step, every risk decision and every reviewer's verdict is recorded, and the outcome is published as an event through a transactional outbox.

Source: [`cmd/transfer`](../../cmd/transfer), [`internal/transfer`](../../internal/transfer), [`internal/transfer/risk`](../../internal/transfer/risk), [`db/transfer`](../../db/transfer).

## Contents

- [Responsibilities and boundaries](#responsibilities-and-boundaries)
- [Component diagram](#component-diagram)
- [Listeners and ports](#listeners-and-ports)
- [Routes](#routes)
- [Creating a transfer](#creating-a-transfer)
- [The saga](#the-saga)
- [State machine](#state-machine)
- [The orchestrator loop](#the-orchestrator-loop)
- [Concurrency: claims, leases and versions](#concurrency-claims-leases-and-versions)
- [Rejections versus failures](#rejections-versus-failures)
- [Risk screening](#risk-screening)
- [Velocity counters in Redis](#velocity-counters-in-redis)
- [Manual review](#manual-review)
- [Audit log](#audit-log)
- [Events](#events)
- [Worked examples](#worked-examples)
- [Database](#database)
- [Startup and shutdown](#startup-and-shutdown)
- [Readiness](#readiness)
- [Configuration](#configuration)
- [Metrics](#metrics)
- [Failure behaviour](#failure-behaviour)
- [Limitations and known gaps](#limitations-and-known-gaps)

## Responsibilities and boundaries

| Owns | Never does |
|---|---|
| The `transfers` table: one row per transfer, where its saga is, at all times | Move money itself: only the wallet posts ledger entries |
| `transfer_steps`: every try of every step | Hold money without a hold ID equal to the transfer ID |
| Risk decisions (`risk_decisions`) and the audit log (`audit_log`) | Let a client pick the reviewer's identity (it comes from the reviewer's token) |
| Publishing `transfer.*` events | Fail open on risk: without Redis, transfers go to review |

## Component diagram

```mermaid
flowchart TB
    subgraph process["transfer process"]
        main["cmd/transfer/main.go"]
        subgraph http["http.Server on :8083 and :9083 TLS"]
            mw["Observe, RequestID, AccessLog, Recover"]
            v1["/v1/* verifier.Require, Handler create, get"]
            rev["/internal/* mtls.Allow ops, verifier.Require, RequireRole reviewer, approve, reject"]
            dbg["/internal/debug/* mtls.Allow ops"]
            pr["/healthz /readyz /metrics"]
        end
        store["Store, Create, Claim, Advance, Retry, Decide, Review"]
        orch["Orchestrator, Run loop, wake channel"]
        screener["RiskScreener"]
        engine["risk.Engine, 7 rules"]
        velocity["risk.Velocity, Lua sliding window"]
        wallet["holds adapter, Hold, Capture, Release"]
        relay["outbox.Relay"]
    end
    main --> mw
    mw --> v1
    mw --> rev
    v1 --> store
    v1 -.->|wake| orch
    rev --> store
    rev -.->|wake| orch
    orch --> store
    orch --> screener
    orch --> wallet
    screener --> engine
    screener --> velocity
    screener --> store
    screener --> wclient
    wallet --> wclient["walletclient.Client, gRPC mTLS, 3s, retries"]
    wclient --> walletsvc["wallet HoldService :9081"]
    velocity --> redis[("Redis")]
    store --> db[("transfer DB")]
    relay --> db
    relay --> nats[("NATS TRANSFER stream")]
```

## Listeners and ports

| Port | Env | Protocol | Routes | Auth |
|---|---|---|---|---|
| `8083` | `TRANSFER_HTTP_ADDR` | HTTP | `/v1/transfers*`, probes, `/metrics` | Bearer JWT on `/v1/*` |
| `9083` | `TRANSFER_INTERNAL_ADDR` | HTTPS mTLS, TLS 1.3 | the same handler; `/internal/*` only works here | `/internal/transfers/*`: client cert `ops` **and** a Bearer JWT **with role `reviewer`**. `/internal/debug/*`: cert `ops` only |

The review chain is `mtls.Allow("ops")` → `verifier.Require` → `authn.RequireRole("reviewer")`: the back-office tool proves itself with its certificate, and the person using it proves themselves with their own token.

## Routes

| Method and path | Who | Request | Response |
|---|---|---|---|
| `POST /v1/transfers` | user | header `Idempotency-Key` (1–255), body `{"from","to","amount","currency"}` | `202` transfer JSON + `Location: /v1/transfers/{id}`; replays add `Idempotent-Replayed: true` |
| `GET /v1/transfers/{id}` | the transfer's owner | — | `200` transfer JSON; someone else's transfer is `404` |
| `POST /internal/transfers/{id}/approve` | reviewer via ops tool | `{"note"}` (required) | `200` transfer JSON (state `funds_held`) |
| `POST /internal/transfers/{id}/reject` | reviewer via ops tool | `{"note"}` (required) | `200` transfer JSON (state `compensating`) |

Transfer JSON:

```json
{
  "id": "0193f1a2-...",
  "from": "wallet UUID",
  "to": "wallet UUID",
  "amount": 1500,
  "currency": "USD",
  "state": "completed",
  "failure_reason": "insufficient_funds",
  "created_at": "2026-12-06T10:00:00Z",
  "updated_at": "2026-12-06T10:00:00.120Z"
}
```

`failure_reason` is omitted when empty. Full detail: [api/rest.md](../api/rest.md).

## Creating a transfer

[`Handler.create`](../../internal/transfer/http.go) checks only what it can check alone ("the rest is the wallet's call"):

| Field | Rule | Error |
|---|---|---|
| `Idempotency-Key` header | present, ≤ 255 characters | `400 idempotency_key_required` |
| `from` | a UUID | `422 invalid_input` "must be a wallet ID" |
| `to` | a UUID, different from `from` | `422` |
| `amount` | 1 to `MaxAmount` (100 000 000) | `422` |
| `currency` | `^[A-Z]{3}$` | `422` |

Then `Store.Create` inserts a `pending` row with `ON CONFLICT (user_id, idempotency_key) DO NOTHING`, storing the request's trace context so that later saga steps continue the same trace. If the key was used before, it returns the existing transfer: the same request gets the same transfer and `Idempotent-Replayed: true`; a different request with the same key is `422 idempotency_key_reused`. A newly created transfer wakes the orchestrator immediately.

Ownership of the `from` wallet is **not** checked here: the wallet's `Hold` runs as the transfer's user, so someone else's wallet is "not found" and the transfer fails with `wallet_not_found` before any money moves.

## The saga

The saga is data ([`saga.go`](../../internal/transfer/saga.go)): for each state, the step to run, where success leads, and where a rejection leads.

| State | Step | Call | On success | On rejection |
|---|---|---|---|---|
| `pending` | `hold` | screen, then `HoldService.Hold(hold_id = transfer ID, owner, from, amount)` | `funds_held` (or `in_review` if the risk engine said review) | `failed` |
| `in_review` | `review` | `timedOut`: always a rejection `review_timed_out` | — | `compensating` |
| `funds_held` | `capture` | `HoldService.Capture(hold_id, to)` | `completed` | `compensating` |
| `compensating` | `release` | `HoldService.Release(hold_id)` | `reversed` | — (retried until it works) |

Because the hold ID **is** the transfer ID, every step is idempotent at the wallet: a retry after a timeout that actually succeeded finds the hold already placed, captured or released, and returns success.

## State machine

[`state.go`](../../internal/transfer/state.go) lists every legal move; `Store.advance` refuses anything else.

```mermaid
stateDiagram-v2
    [*] --> pending: POST /v1/transfers, 202
    pending --> funds_held: risk allow, hold placed
    pending --> in_review: risk review, hold placed
    pending --> failed: risk deny, or hold rejected
    in_review --> funds_held: reviewer approves
    in_review --> compensating: reviewer rejects, or review times out
    funds_held --> completed: capture succeeded
    funds_held --> compensating: capture rejected
    compensating --> reversed: release succeeded
    completed --> [*]
    failed --> [*]
    reversed --> [*]
```

| State | Meaning | Money |
|---|---|---|
| `pending` | accepted, nothing has moved | in the sender's wallet |
| `in_review` | held until a person decides, or time runs out (`TRANSFER_REVIEW_TIMEOUT`, 24 h) | in the `holds` account |
| `funds_held` | left the sender, into a hold | in the `holds` account |
| `completed` | final: the receiver has it | in the receiver's wallet |
| `compensating` | a later step failed: giving the hold back | in the `holds` account |
| `failed` | final: refused before anything moved | never left the sender |
| `reversed` | final: the hold went back to the sender | back in the sender's wallet |

The database enforces the same vocabulary with a `CHECK` on `state` (a `CHECK`, not an enum, "because the saga grows": migration 4 added `in_review`) and that `failure_reason` is non-empty exactly in `compensating`, `failed` and `reversed`.

## The orchestrator loop

```mermaid
flowchart TD
    run(["Run"]) --> claim["RunOnce: Claim up to BatchSize=10 due transfers, lease them for 10s"]
    claim --> par["run each transfer's step in parallel, context.WithoutCancel: a started step finishes"]
    par --> n{"claimed any?"}
    n -->|yes| claim
    n -->|no| wait["wait for: wake signal, Poll=1s, or shutdown"]
    wait --> claim
```

One step for one transfer:

```mermaid
flowchart TD
    s(["step t"]) --> span["start span 'saga hold' etc., in the trace that created t"]
    span --> screen{"state pending?"}
    screen -->|yes| risk["Screen, record decision"]
    risk -->|deny| rej["Rejection risk_declined"]
    risk -->|review| nextrev["next = in_review"]
    risk -->|allow| nextok["next = funds_held"]
    risk -->|error| retry
    screen -->|no| runStep
    nextrev --> runStep["run the step's wallet call"]
    nextok --> runStep
    runStep -->|ok| adv["Advance to next, step succeeded, event if final or in_review"]
    runStep -->|Rejection, and step has a rejected state| advrej["Advance to rejected state, failure_reason set"]
    rej --> advrej
    runStep -->|other error| retry["Retry: attempts+1, next_attempt_at = now + backoff, step failed"]
    adv --> stale{"ErrStale?"}
    advrej --> stale
    stale -->|yes| info["log: transfer moved on without us"]
```

| Setting | Default | Meaning |
|---|---|---|
| `BatchSize` | 10 | transfers per claim |
| `Lease` | 10 s | how long a claim lasts: longer than any step |
| `Poll` | 1 s | idle poll interval |
| `Backoff` | 1 s | first retry delay |

Retry delay: `d = min(Backoff << min(attempts, 16), 1 minute)`, then a random value in `[d/2, d]`, rounded to the millisecond. So roughly 0.5–1 s, 1–2 s, 2–4 s, 4–8 s, 8–16 s, 16–32 s, then 30–60 s forever. `attempts` resets to 0 on every state change. [`chaos/saga.sql`](../../chaos/saga.sql) shows the step history of the transfer that needed the most tries, where each retry waits about twice as long as the one before.

## Concurrency: claims, leases and versions

Any number of orchestrators, in any number of replicas, can run at once:

1. **Claim** (`ClaimTransfers`): `UPDATE transfers SET next_attempt_at = lease_until, version = version + 1 WHERE id IN (SELECT ... WHERE state IN (pending, in_review, funds_held, compensating) AND next_attempt_at <= now() ORDER BY next_attempt_at LIMIT n FOR UPDATE SKIP LOCKED)`. `SKIP LOCKED` lets replicas share the work without blocking; pushing `next_attempt_at` to the lease end hides the claimed rows from other claimers.
2. **Lease expiry** is crash recovery: if the replica dies mid-step, the row becomes due again 10 s later and another replica runs the (idempotent) step.
3. **Optimistic concurrency** (`AdvanceTransfer`, `RetryTransfer`): `WHERE id = @id AND state = @state AND version = @version`. If anyone else changed the row since it was claimed (a reviewer, another replica), the update matches nothing and returns `ErrStale`: "transfer moved on without us".
4. **One transaction per state change**: the new state, the `transfer_steps` row, optional extra work (a review's decision and audit row), and the outbox event commit together.

The partial index `transfers_due_idx ON transfers (next_attempt_at) WHERE state IN (...)` keeps the claim query cheap; finished transfers leave it.

`TestSagaResumesAfterCrash` exercises the lease takeover; `TestSaga` covers the happy path, insufficient funds, and capture rejection with compensation.

## Rejections versus failures

[`wallet.go`](../../internal/transfer/wallet.go) turns the wallet's gRPC answers into either a final `Rejection` or a transient error:

| Wallet answer | Interpreted as | `failure_reason` |
|---|---|---|
| `FailedPrecondition` with `ErrorInfo` | rejection | the reason: `insufficient_funds`, `wallet_frozen`, `currency_mismatch`, `hold_settled` |
| `FailedPrecondition` without details | rejection | `failed_precondition` |
| `NotFound` | rejection | `wallet_not_found` |
| `InvalidArgument` | rejection | `invalid_request` |
| anything else (`Unavailable`, `DeadlineExceeded`, `Internal`, `Aborted`, network) | transient: retry with backoff | — |

"A timeout doesn't mean it didn't happen: the retry is the same idempotent call." Other reasons the service itself sets: `risk_declined`, `review_rejected`, `review_timed_out`. The `release` step has no rejected state, so it is retried until it works: held money is always given back.

## Risk screening

Screening happens once a `pending` transfer is claimed, before the hold ([`screen.go`](../../internal/transfer/screen.go)). The screener gathers **signals** first, so rules never do I/O: they are fast and trivial to test.

```mermaid
sequenceDiagram
    autonumber
    participant O as Orchestrator
    participant S as RiskScreener
    participant FX as fx rates
    participant W as wallet HoldService
    participant DB as transfer DB
    participant R as Redis
    participant E as risk.Engine
    O->>S: Screen(t)
    S->>FX: amount in US cents, rounded up, if not USD
    S->>W: DescribeWallet(to)
    Note over S,W: unknown receiver means rejection wallet_not_found
    S->>DB: PaidBefore(user, to)
    S->>R: velocity Record(user, transfer, amount)
    Note over S,R: error means RecentUnknown = true
    S->>E: Evaluate(signals)
    E-->>S: decision and every reason
    S-->>O: Assessment
    O->>DB: INSERT risk_decisions, decided_by risk engine
```

### Signals

| Signal | Source |
|---|---|
| `Amount` | transfer amount in US cents, converted with `fx.Up` (dev rates) |
| `Recent.Count`, `Recent.Amount` | the sender's transfers in the count window, and their sum in the amount window, this one included |
| `RecentUnknown` | Redis didn't answer |
| `ReceiverFrozen` | `DescribeWallet(to).frozen` |
| `ReceiverAge` | now minus the receiving wallet's `create_time` |
| `PaidBefore` | the sender has a `completed` transfer to this wallet (`transfers_paid_idx`) |

### The seven rules

[`rules.go`](../../internal/transfer/risk/rules.go), in the order they run. Thresholds come from configuration: "tuning them is the risk team's job, not a release".

| # | Reason | Decision | Matches when | Default threshold |
|---|---|---|---|---|
| 1 | `receiver_frozen` | deny | receiving wallet is frozen | — |
| 2 | `velocity_count` | deny | `Recent.Count > MaxCount` | 5 transfers per 10 minutes |
| 3 | `velocity_amount` | review | `Recent.Amount > MaxAmount` | $2,000.00 (200 000 ¢) per 24 h |
| 4 | `velocity_unknown` | review | Redis didn't answer | — |
| 5 | `large_amount` | review | `Amount >= ReviewAbove` | $1,000.00 (100 000 ¢) |
| 6 | `new_wallet` | review | receiver younger than `NewWalletAge` **and** `Amount > FirstTimeAbove` | 24 h, $250.00 (25 000 ¢) |
| 7 | `new_recipient` | review | never paid this wallet before **and** `Amount > FirstTimeAbove` | $250.00 |

The [`Engine`](../../internal/transfer/risk/risk.go) runs **every** rule, even after a deny ("a record of everything that was wrong is worth more than the microseconds we'd save"). The decision is the strongest any rule asked for (`allow < review < deny`), and `reasons` lists every rule that fired, in order. Each decision increments `risk_decisions_total{decision}` and is stored in `risk_decisions`.

| Decision | Effect |
|---|---|
| `allow` | hold, then `funds_held`, then capture |
| `review` | hold **all the same**, then wait in `in_review` (so the money can't be spent twice while a person looks) and publish `transfer.review_required.v1` |
| `deny` | `failed` with `risk_declined`, nothing held |

## Velocity counters in Redis

[`velocity.lua`](../../internal/transfer/risk/velocity.lua), run atomically per call:

| Step | Redis call |
|---|---|
| clock | `TIME` (Redis's, so every replica agrees) |
| forget old | `ZREMRANGEBYSCORE key -inf now-amount_window` |
| add this transfer once | `ZADD key NX now "<transfer id>:<amount>"`: a retry keeps its first time and counts once |
| expire | `PEXPIRE key amount_window` |
| count | `ZCOUNT key now-count_window +inf` |
| sum | parse `:<amount>` from every remaining member |

Key: `risk:velocity:<user UUID>`. Every transfer-service replica sees the same numbers. `TestVelocityIsAtomic` proves concurrent calls never miscount.

## Manual review

A reviewer (a user with the `reviewer` role, see [auth.md](auth.md#roles)) approves or rejects through the ops tool on port `9083`:

```bash
curl --cacert secrets/tls/ops/ca.pem --cert secrets/tls/ops/cert.pem --key secrets/tls/ops/key.pem \
  --connect-to ::localhost: \
  -H "Authorization: Bearer $REVIEWER_TOKEN" -H 'Content-Type: application/json' \
  -d '{"note": "Called Alice: she is buying the car."}' \
  https://transfer:9083/internal/transfers/$TRANSFER_ID/approve
```

```mermaid
sequenceDiagram
    autonumber
    participant Ops as Ops tool with reviewer
    participant T as transfer :9083
    participant DB as transfer DB
    participant O as Orchestrator
    participant W as wallet
    Ops->>T: POST /internal/transfers/{id}/approve, note
    T->>T: mTLS peer ops, JWT valid, role reviewer
    T->>DB: Get transfer
    T->>DB: one transaction: state in_review to funds_held if version matches, step review succeeded, risk_decisions approve, audit_log, no event
    T->>O: wake
    T-->>Ops: 200 state funds_held
    O->>W: Capture
    O->>DB: completed, transfer.completed.v1 to outbox
```

| Verdict | Next state | Decision row | Step outcome | `failure_reason` |
|---|---|---|---|---|
| approve | `funds_held` → capture → `completed` | `approve` | `succeeded` | — |
| reject | `compensating` → release → `reversed` | `reject` | `rejected` | `review_rejected` |
| nobody, for `TRANSFER_REVIEW_TIMEOUT` | `compensating` → `reversed` | — | `rejected` | `review_timed_out` |

The note is required (`422` "is required: say why"). The reviewer's identity is the token's subject, "never a name in the body, which anyone could type". A transfer that isn't in review (never was, or someone or the timeout decided first) is `409 conflict` "transfer is not in review". The review API is unreachable through the gateway (`/internal/` is never routed).

## Audit log

Every verdict writes one row to `audit_log` via [`audit.Record`](../../internal/platform/audit/audit.go), in the same transaction as the state change:

| Column | Value |
|---|---|
| `actor` | the reviewer's user ID |
| `action` | `transfer.approve` or `transfer.reject` |
| `target` | the transfer ID |
| `details` | `{"note", "amount", "currency", "user_id"}` |
| `client` | the calling service, from its certificate (`ops`) |
| `request_id`, `trace_id` | from the context |

`transfer_app` can only `INSERT` into `audit_log` (not even `SELECT`), and cannot `UPDATE` or `DELETE` `transfer_steps` or `risk_decisions` (migration 5). `TestReviewAudited` checks the row.

## Events

Published to the `TRANSFER` stream ([`transferevents`](../../internal/transfer/transferevents/events.go)); schemas in [api/events.md](../api/events.md).

| Event type | Subject | Emitted when the transfer enters |
|---|---|---|
| `transfer.completed.v1` | `transfer.events.completed.v1` | `completed` |
| `transfer.failed.v1` | `transfer.events.failed.v1` | `failed` or `reversed` ("refused or reversed: nothing moved") |
| `transfer.review_required.v1` | `transfer.events.review_required.v1` | `in_review` |

Data: `{"id","user_id","from_wallet_id","to_wallet_id","amount","currency","state","failure_reason"}`. `pending`, `funds_held` and `compensating` emit nothing. Stream: subjects `transfer.events.>`, file storage, `TRANSFER_NATS_REPLICAS` replicas, 30-day `MaxAge`, 10-minute duplicate window. The outbox relay is the same as the wallet's (batch 100, `LISTEN outbox`, `Nats-Msg-Id`); see [wallet.md](wallet.md#events-and-the-outbox-relay). Consumers: notification (emails) and webhook (merchant deliveries).

## Worked examples

**A small payment** (Alice pays Bob $15, both wallets established, she has paid him before): `pending` → screen `allow` → `Hold` → `funds_held` → `Capture` → `completed`. Steps: `hold succeeded`, `capture succeeded`. Events: `wallet.transfer.completed.v1` (from the capture) and `transfer.completed.v1`. Typical saga time is milliseconds; [`loadtest/sagas.sql`](../../loadtest/sagas.sql) reports p50/p95/p99.

**A burst** (Bob sends six $1 transfers within 10 minutes with defaults): the sixth has `Recent.Count = 6 > 5` → `velocity_count` deny → `failed`, `risk_declined`.

**A large first payment** (Alice pays Bob $1,500 for the first time): `large_amount` (≥ $1,000) and `new_recipient` (> $250, never paid) both say review → hold placed → `in_review` → `transfer.review_required.v1` → email "Your transfer of 1500.00 USD is being reviewed".

**Insufficient funds**: screen allows → `Hold` returns `FailedPrecondition/insufficient_funds` → `failed`, nothing moved.

**Wallet down mid-saga**: `Capture` returns `Unavailable` → step `failed` recorded, retry in ~1 s, 2 s, 4 s… → when the wallet is back, `Capture` succeeds (or finds it already captured) → `completed`.

**Receiver in another currency**: hold succeeds (USD) → `Capture` into a EUR wallet is `currency_mismatch` → `compensating` → `Release` → `reversed`. The chaos harness sends 1 in 50 transfers this way on purpose.

## Database

Database `transfer` (owner `transfer_owner`, runtime role `transfer_app`); details in [data/data-model.md](../data/data-model.md).

| Table | Purpose |
|---|---|
| `transfers` | the saga row: users, wallets, amount, currency, `state`, `failure_reason`, `attempts`, `next_attempt_at`, `version`, `trace_context`; `UNIQUE (user_id, idempotency_key)` |
| `transfer_steps` | every try of every step: `step`, `outcome` (`succeeded`/`rejected`/`failed`), `detail` |
| `risk_decisions` | `allow`/`review`/`deny` from the engine, `approve`/`reject` from reviewers, with `reasons[]`, `decided_by`, `note` |
| `audit_log` | sensitive actions, insert-only |
| `outbox` | events waiting to be published |

## Startup and shutdown

```mermaid
sequenceDiagram
    autonumber
    participant M as main
    participant H as HTTP :8083 and :9083
    participant O as orchestrator
    participant R as outbox relay
    M->>M: config, logger, -migrate or telemetry
    M->>M: pool, outbox and db_pool metrics
    M->>M: NATS connect, EnsureStream TRANSFER
    M->>M: public key, mTLS, wallet client 3s
    M->>M: Redis client, FX dev rates, store, risk engine, velocity, screener
    M->>O: Run on its own context
    M->>R: Run on its own context
    M->>H: listen 8083 and 9083
    Note over M: SIGTERM
    M->>H: probes.Drain, then Shutdown
    M->>O: stop, wait: steps in flight finish and are recorded
    M->>R: stop, wait: their events are published
    M->>M: close wallet client, Redis, NATS, pool
    M->>M: flush traces
```

Startup ([`cmd/transfer/main.go`](../../cmd/transfer/main.go)):

1. Flags `-healthcheck`, `-migrate`; config (exit 2).
2. Logger; `-migrate` applies [`db/transfer/migrations`](../../db/transfer/migrations) and exits.
3. Telemetry; pool; outbox and `db_pool{pool="main"}` metrics.
4. NATS connect and `EnsureStream(TRANSFER)`.
5. Auth public key → verifier; mTLS certificates.
6. Wallet gRPC client over mTLS, 3 s per call including retries.
7. Redis client ("never a reason to be unready"); FX dev rates.
8. `Store` (with `ReviewTimeout`), `risk.Engine` with `Rules(cfg.Risk)`, `Velocity`, `RiskScreener`, `Orchestrator`.
9. Probes (`postgres`), `/metrics`, `/v1/` behind `Require`, `/internal/` behind ops + `Require` + `reviewer`, debug behind ops.
10. Start the orchestrator and the relay, each on its **own** context.
11. Listen on `8083` and, over mTLS, `9083`.

Shutdown, in order:

1. `probes.Drain(TRANSFER_DRAIN_DELAY)`.
2. `srv.Shutdown` within `TRANSFER_SHUTDOWN_TIMEOUT`.
3. Stop the orchestrator and wait: "steps in flight finish, and are written down".
4. Stop the relay and wait: "the relay publishes the events they wrote. Anything left over goes out on the next start."
5. Close the wallet client, Redis, NATS, the pool.
6. Flush traces.

## Readiness

`/readyz` checks only `postgres`. The wallet, NATS and Redis are not checked: transfers are accepted and wait in the database while the wallet is down, events wait in the outbox, and without Redis transfers go to review.

## Configuration

From [`cmd/transfer/config.go`](../../cmd/transfer/config.go):

| Variable | Default | Meaning | Validation |
|---|---|---|---|
| `APP_ENV` | `development` | production refuses dev FX rates | |
| `TRANSFER_HTTP_ADDR` | `:8083` | | |
| `TRANSFER_INTERNAL_ADDR` | `:9083` | review API over mTLS | |
| `TRANSFER_SHUTDOWN_TIMEOUT` | `10s` | | |
| `TRANSFER_DRAIN_DELAY` | `0` | | |
| `LOG_LEVEL` / `LOG_FORMAT` | `info` / `text` | | |
| `TRANSFER_DATABASE_URL` | **required** | | set |
| `TRANSFER_DB_MAX_CONNS` | `10` | | 1–100 |
| `TRANSFER_WALLET_ADDR` | `dns:///localhost:9081` | wallet gRPC (Toxiproxy `dns:///toxiproxy:19081` under `make chaos-up`) | |
| `TRANSFER_AUTH_PUBLIC_KEY_FILE` | **required** | | set |
| `TRANSFER_NATS_URL` | `nats://localhost:4222` | | |
| `TRANSFER_NATS_REPLICAS` | `1` | copies of `TRANSFER` | 1–5 |
| `TRANSFER_REDIS_URL` | `redis://localhost:6379/0` | velocity counters | |
| `TRANSFER_REVIEW_TIMEOUT` | `24h` | then a transfer in review is rejected | |
| `TRANSFER_RISK_MAX_COUNT` | `5` | transfers per count window before deny (Compose load tests: 1000) | |
| `TRANSFER_RISK_COUNT_WINDOW` | `10m` | | ≤ amount window |
| `TRANSFER_RISK_MAX_AMOUNT` | `200000` | US cents per amount window before review | |
| `TRANSFER_RISK_AMOUNT_WINDOW` | `24h` | | |
| `TRANSFER_RISK_REVIEW_ABOVE` | `100000` | single transfer needing review | |
| `TRANSFER_RISK_FIRST_TIME_ABOVE` | `25000` | most a new wallet or new recipient gets without review | |
| `TRANSFER_RISK_NEW_WALLET_AGE` | `24h` | younger receiving wallets are new | |
| `TRANSFER_TLS_DIR` | `secrets/tls/transfer` | | |

## Metrics

| Metric | Type | Labels | Meaning |
|---|---|---|---|
| `transfers_finished_total` | counter | `state` = `completed`/`failed`/`reversed` | sagas reaching a final state |
| `transfer_step_retries_total` | counter | `step` = `hold`/`review`/`capture`/`release` | transient step failures that will be retried |
| `risk_decisions_total` | counter | `decision` = `allow`/`review`/`deny` | screening outcomes |
| `outbox_pending_events`, `outbox_lag_seconds` | gauge | | outbox backlog |
| `db_pool_*` | gauge/counter | `pool="main"` | connection pool |
| `http_request_duration_seconds` | histogram | `method`, `route`, `code` | API RED metrics |

All label combinations are pre-created at zero so `increase()` sees the first event. Each saga step is a span (`saga hold`, `saga capture`, …) with `transfer.id`, a child of the trace of the request that created the transfer.

## Failure behaviour

| Failure | Effect |
|---|---|
| Wallet unavailable or slow | Steps fail transiently and retry with backoff (up to 1 min apart); transfers wait in `pending`, `funds_held` or `compensating`; `transfer_step_retries_total` rises; nothing is lost |
| Network to the wallet cut mid-call | The step may have happened; the retry is the same idempotent call |
| Transfer replica crashes | Leased transfers become due 10 s later; another replica (or the restarted one) resumes them |
| Redis down | `velocity_unknown` → every transfer goes to review (never fails open with money) |
| NATS down | Transfers proceed; events wait in the outbox |
| Postgres down | Not ready; `POST /v1/transfers` fails; the orchestrator logs `claim transfers` warnings |
| Reviewer and timeout race | Optimistic versioning: exactly one wins; the loser gets `409` or `ErrStale` |

## Limitations and known gaps

- **Screening repeats on retry.** If the hold fails transiently, the next attempt screens again and records another `risk_decisions` row (velocity is deduplicated by transfer ID, so counts stay right).
- No API to list a user's transfers, cancel a pending transfer, or list transfers awaiting review: reviewers need the ID (from the event or the email).
- Risk limits are in US cents using the **development** FX rates; production needs a real rate provider (the service exits under `APP_ENV=production` for the same reason as the wallet).
- The `in_review` timeout always rejects; there is no escalation.
- The `audit_log` is write-only for the service; reading it needs a database administrator.
