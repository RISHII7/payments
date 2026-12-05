# Wallet service

The wallet service is the source of truth for money. It keeps a double-entry ledger in Postgres where every movement is a balanced transaction of debit and credit entries, balances are derived from entries and never stored, and the ledger is append-only by trigger and by database role. On top of the ledger it offers customer wallets (one per currency per user), deposits, single-step transfers, **holds** that transfer sagas use to move money in steps, currency conversion with priced **FX quotes**, CSV statements, a finance trial balance, and a leader-elected reconciliation job that proves the books add up. Every request that moves money runs once per idempotency key, and every change that other services care about is published as an event through a transactional outbox.

Source: [`cmd/wallet`](../../cmd/wallet), [`internal/wallet`](../../internal/wallet), [`proto/wallet/v1/wallet.proto`](../../proto/wallet/v1/wallet.proto), [`db/wallet`](../../db/wallet).

## Contents

- [Responsibilities and boundaries](#responsibilities-and-boundaries)
- [Component diagram](#component-diagram)
- [Listeners and ports](#listeners-and-ports)
- [Code structure: Handler, Service, Store](#code-structure-handler-service-store)
- [REST routes](#rest-routes)
- [gRPC services](#grpc-services)
- [The ledger](#the-ledger)
- [Wallets](#wallets)
- [Deposits](#deposits)
- [Single-step transfers and locking](#single-step-transfers-and-locking)
- [Holds](#holds)
- [Currency conversion (FX)](#currency-conversion-fx)
- [Idempotency](#idempotency)
- [Entries pagination](#entries-pagination)
- [Statements and the trial balance](#statements-and-the-trial-balance)
- [Reconciliation](#reconciliation)
- [Events and the outbox relay](#events-and-the-outbox-relay)
- [Background loops](#background-loops)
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
| Accounts: customer wallets and system accounts (`settlement`, `holds`, `fx`, `fx_fees`, one per currency) | Decide whether a transfer is risky (the transfer service does) |
| The journal: `transactions` and `entries`, append-only | Update or delete a posted entry: corrections are new, reversing transactions |
| Balances, derived by the `account_balances` view | Store a balance column |
| Holds, FX quotes and conversions | Use floating point for money or rates |
| Idempotency keys for money-moving requests | Talk to other services synchronously: it only publishes events |
| Reconciliation and finance reports | Serve `/internal/*` to anyone but the `ops` certificate |

## Component diagram

```mermaid
flowchart TB
    subgraph process["wallet process"]
        main["cmd/wallet/main.go"]
        subgraph http["http.Server on :8081 and :9091 TLS"]
            mw["Observe, RequestID, AccessLog, Recover"]
            v1["/v1/* verifier.Require, Handler"]
            int["/internal/* mtls.Allow ops, trial balance"]
            dbg["/internal/debug/* mtls.Allow ops, pprof"]
            pr["/healthz /readyz /metrics"]
        end
        subgraph grpc["gRPC server :9081 mTLS"]
            ic["RequestID, Log, Recover, Errors, mtls.Authorize, JWT interceptor"]
            ws["WalletService, GRPCServer"]
            hs["HoldService, HoldServer"]
            hh["grpc.health.v1"]
        end
        svc["Service, rules, validation, As user"]
        store["Store, sqlc queries, transactions"]
        idem["idempotency.Store, Postgres + Redis cache"]
        relay["outbox.Relay"]
        elector["jobs.Elector, advisory lock wallet-jobs"]
        runner["jobs.Runner, reconcile"]
        cleanup["keys.Cleanup hourly"]
        rates["fx.Provider, DevRates"]
    end
    main --> mw
    main --> ic
    mw --> v1
    v1 --> svc
    int --> svc
    ic --> ws
    ic --> hs
    ws --> svc
    hs --> svc
    v1 --> idem
    ws --> idem
    svc --> store
    svc --> rates
    store --> mainpool[("main pool, WALLET_DB_MAX_CONNS")]
    store --> reportpool[("reports pool, WALLET_DB_REPORT_CONNS")]
    idem --> mainpool
    idem --> redis[("Redis")]
    relay --> mainpool
    relay --> nats[("NATS WALLET stream")]
    elector --> runner
    runner --> store
    cleanup --> mainpool
```

## Listeners and ports

| Port | Env | Protocol | Routes | Who | Auth |
|---|---|---|---|---|---|
| `8081` | `WALLET_HTTP_ADDR` | HTTP | `/v1/*`, `/healthz`, `/readyz`, `/metrics` | gateway (statements, FX), Prometheus, probes | Bearer JWT on `/v1/*` |
| `9091` | `WALLET_INTERNAL_ADDR` | HTTPS mTLS, TLS 1.3 | the same handler; `/internal/*` only works here | ops tools | client cert `ops` |
| `9081` | `WALLET_GRPC_ADDR` | gRPC over mTLS | `WalletService`, `HoldService`, `grpc.health.v1.Health`, reflection in development | gateway, transfer | per-service caller allow-list + JWT (except Health and HoldService) |

gRPC caller allow-list (`mtls.Authorize` in [`main.go`](../../cmd/wallet/main.go)):

| gRPC service | Allowed callers (certificate name) | Needs a user's JWT? |
|---|---|---|
| `wallet.v1.WalletService` | `gateway` | yes |
| `wallet.v1.HoldService` | `transfer` | no: sagas act for users who may be long gone; the request names the owner |
| `grpc.health.v1.Health` | `gateway`, `transfer` | no |

A service not listed cannot be called at all. The gRPC server also sets keepalive `MaxConnectionAge 30s`, `MaxConnectionAgeGrace 10s`, so clients periodically reconnect and new replicas get their share of calls.

## Code structure: Handler, Service, Store

```mermaid
flowchart LR
    h["HTTP Handler, JSON in and out"] --> s["Service, validation and rules"]
    g["GRPCServer and HoldServer, protobuf in and out"] --> s
    s --> st["Store, SQL, transactions, locks, outbox"]
    st --> q["walletdb.Queries, sqlc generated"]
```

- **Handler and GRPCServer only translate.** Both call the same `Service`, so REST and gRPC share one set of rules ([`http.go`](../../internal/wallet/http.go), [`grpc.go`](../../internal/wallet/grpc.go)).
- **`Service`** validates input, enforces visibility and business rules, and knows nothing about HTTP ([`service.go`](../../internal/wallet/service.go)).
  - `Service.As(user)` returns a copy that acts for one user and **only sees that user's wallets**. Other users' wallets and every system account "don't exist" to it: they return `404 not found`, never `403`, so IDs can't be probed. A `Service` without a user sees everything (used for receivers of money, `DescribeWallet`, and tests).
  - `Service.WithTx(tx)` returns a copy whose `Store` runs everything in the caller's transaction. That is how the idempotency store makes "the money moves" and "the key completes" one atomic commit.
  - `Service.WithFX(cfg)` attaches the rate provider, quote TTL and fee.
- **`Store`** owns SQL and transactions ([`store.go`](../../internal/wallet/store.go), [`ledger.go`](../../internal/wallet/ledger.go)). `inTx` opens a `READ COMMITTED` transaction, explicitly (the row locks rely on it), and wraps it in `postgres.Retry`; a `Store` from `WithTx` simply joins its caller's transaction instead. `ReportsOn(pool)` gives long reads their own pool.

## REST routes

Registered by `Handler.Register` behind `verifier.Require`. Full shapes: [api/rest.md](../api/rest.md).

| Method and path | What it does | Idempotent | Status |
|---|---|---|---|
| `POST /v1/wallets` `{"currency"}` | Open a wallet for the caller | no (unique per owner+currency) | 201 + `Location` |
| `GET /v1/wallets/{id}` | One of the caller's wallets | read | 200 |
| `GET /v1/wallets/{id}/balance` | Balance derived from entries | read | 200 |
| `POST /v1/wallets/{id}/deposits` `{"amount","currency"}` | Money in from the settlement account | **yes**, `Idempotency-Key` required | 201 |
| `GET /v1/wallets/{id}/entries?limit=&cursor=` | Entries, newest first, keyset paged | read | 200 |
| `GET /v1/wallets/{id}/statement.csv?from=&to=` | Streaming CSV statement, ≤ 1 year | read | 200 `text/csv` |
| `POST /v1/transfers` `{"from","to","amount","currency"}` | Single-step transfer in one DB transaction | **yes** | 201 |
| `POST /v1/fx/quotes` `{"from","to","sell_amount" or "buy_amount"}` | Price a conversion | no | 201 |
| `POST /v1/fx/conversions` `{"quote_id"}` | Take a quote, once | **yes** | 201 |
| `GET /internal/trial-balance.csv?date=YYYY-MM-DD` | Trial balance at end of day (mTLS `ops`) | read | 200 `text/csv` |

The gateway routes wallet CRUD and deposits through gRPC, and statements and FX through this REST API; `entries` and the single-step `POST /v1/transfers` are not routed publicly (the public transfer route goes to the saga service).

## gRPC services

From [`wallet.proto`](../../proto/wallet/v1/wallet.proto), detail in [api/grpc.md](../api/grpc.md):

| RPC | Purpose |
|---|---|
| `WalletService.CreateWallet` | Open a wallet for the caller (one per currency) |
| `WalletService.GetWallet` | One of the caller's wallets |
| `WalletService.GetBalance` | Balance from ledger entries |
| `WalletService.Deposit` | Money in, once per `idempotency_key` (1–255 chars) |
| `WalletService.Transfer` | Same-currency transfer, once per `idempotency_key` |
| `HoldService.Hold` | Set money aside, `hold_id` is the key, `owner_id` names the user |
| `HoldService.Capture` | Pay a hold into any wallet |
| `HoldService.Release` | Give a hold back |
| `HoldService.DescribeWallet` | Anyone's wallet, with `frozen` and `create_time` (used by risk screening) |

Errors map through [`grpcx.ToStatus`](../../internal/platform/grpcx/errors.go): validation → `InvalidArgument` with `BadRequest` field violations; business rules → `FailedPrecondition` with `ErrorInfo{reason, domain:"payments"}`; not found → `NotFound`; conflict → `AlreadyExists`; idempotency in progress → `Aborted`; key reused → `FailedPrecondition`.

## The ledger

Full accounting explanation: [data/ledger.md](../data/ledger.md). In short:

| Rule | How it is enforced |
|---|---|
| Every transaction balances per currency | `DEFERRABLE INITIALLY DEFERRED` constraint triggers `transactions_balanced`, `entries_balanced` run `check_transaction_balanced()` at `COMMIT` |
| Every transaction has entries | same trigger |
| An entry's currency equals its account's | composite foreign key `(account_id, currency) → accounts (id, currency)` |
| Amounts are positive integers in minor units | `CHECK (amount > 0)`, `bigint` |
| Append-only | `BEFORE UPDATE OR DELETE` triggers raise `restrict_violation`, **and** `REVOKE UPDATE, DELETE ON transactions, entries FROM wallet_app` (migration 9) |
| Balances are derived | `account_balances` view sums entries by the account's `normal_balance` |

Customer wallets are **credit-normal** (the wallet owes the money to the customer); `settlement` is **debit-normal** (money we hold at the bank); `holds`, `fx` and `fx_fees` are credit-normal.

Postings for each operation:

| Operation | Debit | Credit |
|---|---|---|
| Deposit | `settlement` (currency) | customer wallet |
| Single-step transfer | sender wallet | receiver wallet |
| Hold | sender wallet | `holds` (currency) |
| Capture | `holds` | receiver wallet |
| Release | `holds` | the hold's own wallet |
| FX conversion | customer wallet (sell) + `fx` (buy) | `fx` (sell) + customer wallet (buy) |
| FX fee (if > 0) | customer wallet (sell) | `fx_fees` (sell) |

`MaxAmount = 100_000_000` minor units (one million dollars or euros) caps any single deposit, transfer, hold or conversion leg: it catches typos and keeps sums far from overflowing.

## Wallets

`CreateWallet(owner, currency)`:

1. Validate: owner is a non-nil UUID; currency matches `^[A-Z]{3}$`.
2. A currency is supported iff a `settlement` system account exists for it. Seeded: **EUR, GBP, JPY, USD**. Anything else is `422 invalid_input` "unsupported currency".
3. Insert the account (`kind = 'wallet'`, name `"<CUR> wallet"`, `normal_balance = credit`) and, in the same transaction, the `wallet.wallet.created.v1` event.
4. A second wallet in the same currency violates `accounts_wallet_owner_currency_idx` → `409 conflict` "owner already has a wallet in USD".

Accounts have a `frozen` flag (migration 5): a frozen wallet can't send (`Hold` refuses) or receive (`Capture` refuses); a release back into a frozen wallet still works.

## Deposits

`Deposit(walletID, amount)`: validates the amount, loads the wallet **as the caller** (someone else's wallet is a 404), requires `amount.currency == wallet.currency` ("so 500 can never quietly become 500 yen in a dollar wallet"), then posts settlement → wallet and enqueues `wallet.deposit.completed.v1` in one transaction. A missing settlement account is treated as a server bug (`500`), not a 404.

## Single-step transfers and locking

[`Store.Transfer`](../../internal/wallet/transfer.go) runs inside one transaction:

```mermaid
sequenceDiagram
    autonumber
    participant S as Store.Transfer
    participant DB as Postgres
    S->>DB: BEGIN READ COMMITTED
    S->>DB: SELECT id FROM accounts WHERE id = lower UUID FOR UPDATE
    S->>DB: SELECT id FROM accounts WHERE id = higher UUID FOR UPDATE
    S->>DB: SELECT balance FROM account_balances WHERE id = from
    alt balance < amount
        S->>DB: ROLLBACK
        Note over S: 422 insufficient_funds
    else enough
        S->>DB: INSERT transactions, 2 entries
        S->>DB: INSERT outbox wallet.transfer.completed.v1
        S->>DB: COMMIT, deferred balance trigger runs
    end
```

- **Deadlock-free locking.** `lockInOrder` always locks the two accounts in byte order of their UUIDs, so two opposite transfers can never each hold the lock the other waits for.
- **Retry on collisions.** `postgres.Retry` reruns the whole transaction on `40001` (serialization failure) or `40P01` (deadlock detected), up to 5 attempts, with full-jitter backoff starting at 10 ms and doubling ([`retry.go`](../../internal/platform/postgres/retry.go)).
- Validation (in `Service.Transfer`): both IDs parse, the sender is the caller's wallet, the receiver is anyone's wallet (looked up without a user), they differ, share a currency, and the request's currency matches.

Tested by `TestConcurrentTransfersConserveMoney`, `TestTransferCannotOverdraw` and `TestBooksBalanceUnderLoad` (see [development/testing.md](../development/testing.md)).

## Holds

Holds let the transfer service move money in steps ([`holds.go`](../../internal/wallet/holds.go)). The hold ID is chosen by the caller (the transfer's ID) and is the idempotency key: every call is safe to repeat.

```mermaid
stateDiagram-v2
    [*] --> held: Hold, wallet debited, holds credited
    held --> captured: Capture into a wallet
    held --> released: Release back to source
    captured --> [*]
    released --> [*]
```

| Call | Steps | Idempotency | Refusals |
|---|---|---|---|
| `Hold(id, wallet, amount)` as owner | lock the wallet row; if hold `id` exists with the same wallet and amount, return it; check balance ≥ amount; post wallet → `holds`; insert `holds` row | same terms → same hold; different terms → `409 conflict` "hold has different terms" | `insufficient_funds`, `wallet_frozen`, currency mismatch (`invalid_input`), wallet not found (not the owner's) |
| `Capture(id, to)` | lock the hold; if already captured to the same wallet, return it; must be `held`; destination currency must match, destination not frozen; post `holds` → destination; mark `captured`; enqueue `wallet.transfer.completed.v1` | same destination → no-op | `hold_settled`, `currency_mismatch`, `wallet_frozen`, hold or wallet not found |
| `Release(id)` | lock the hold; if already released, return it; must be `held`; post `holds` → source wallet (even if frozen); mark `released` | yes | `hold_settled` (it was captured) |

The `holds` table records `hold_tx_id`, `settle_tx_id`, `settled_to` and `settled_at`; a `CHECK` enforces that only a `held` hold lacks a settlement transaction. Releases publish no event (the transfer service publishes `transfer.failed.v1` for reversals).

## Currency conversion (FX)

[`fx.go`](../../internal/wallet/fx.go) and the arithmetic package [`internal/fx`](../../internal/fx).

### Quote

`POST /v1/fx/quotes` with either `sell_amount` or `buy_amount` (exactly one):

1. Both currencies must have an `fx` system account (EUR, GBP, JPY, USD), and differ.
2. Amounts between 1 and `MaxAmount`.
3. Get the mid-market `Rate` (an `int64` count of ten-billionths, never a float) from the provider.
4. Selling: `buy = Convert(sell, rate, Down)`, the customer's proceeds round **down**. Buying: `sell = Cost(buy, rate)`, the smallest sell amount that buys at least `buy`, rounding **up**. "The fraction of a cent in between is never ours to give away" (and never theirs).
5. `buy == 0` → "too small to buy anything"; `sell > MaxAmount` → refused.
6. Fee = `ceil(sell × WALLET_FX_FEE_BPS / 10 000)`, in the sell currency, **on top** of `sell`.
7. Store `fx_quotes` with a UUIDv7 ID, expiring `WALLET_FX_QUOTE_TTL` (30 s) later **by the database clock**.

Worked example (development rates, fee 50 bps): sell 100.00 USD for EUR at `0.9215` → buy 92.15 EUR, fee 0.50 USD, the customer pays 100.50 USD. Buy exactly 50.00 EUR → `Cost(5000) = 5426` cents (54.259 rounded up), fee `ceil(5426 × 50 / 10000) = 28` cents.

Conversion arithmetic uses `math/big` because "a million dollars in cents, times a rate in ten-billionths, is already bigger than the largest int64". Currency exponents: USD/EUR/GBP 2, JPY 0, KWD 3 (KWD has no accounts, so it is unsupported for wallets).

### Conversion

`POST /v1/fx/conversions {"quote_id"}` (idempotent), in one transaction:

```mermaid
sequenceDiagram
    autonumber
    participant S as Store.Convert
    participant DB as Postgres
    S->>DB: SELECT quote, expires_at <= now() AS expired FOR UPDATE
    Note over S: not found 404, used quote_used, expired quote_expired
    S->>DB: owner's wallet in sell currency, and in buy currency
    Note over S: missing wallet_required, frozen wallet_frozen
    S->>DB: lock both wallets in UUID order
    S->>DB: balance of sell wallet >= sell + fee, else insufficient_funds
    S->>DB: INSERT transaction with 4 or 6 entries
    S->>DB: UPDATE fx_quotes SET transaction_id
    S->>DB: INSERT outbox wallet.conversion.completed.v1
    S->>DB: COMMIT
```

Entries, each currency balancing on its own:

| Account | Direction | Amount | Currency |
|---|---|---|---|
| customer sell wallet | debit | sell | sell |
| `fx` sell | credit | sell | sell |
| `fx` buy | debit | buy | buy |
| customer buy wallet | credit | buy | buy |
| customer sell wallet | debit | fee | sell (only if fee > 0) |
| `fx_fees` sell | credit | fee | sell (only if fee > 0) |

The `fx` accounts' balances are the house's position in each currency; `fx_fees` is revenue. The `fx_quotes.transaction_id UNIQUE` column and the `FOR UPDATE` lock make a quote convert at most once, however many requests race for it. `TestTwoEntryConversionIsUnbalanced` proves the database refuses a conversion that tries to balance across currencies.

### Rates

`fx.DevRates(env)` loads [`devrates.json`](../../internal/fx/devrates.json), 12 made-up pairs among USD, EUR, GBP, JPY, embedded in the binary. In `production` it returns an error ("the development rates can't price real money: configure a provider"), so the wallet **refuses to start** with `APP_ENV=production` until a real `fx.Provider` is implemented.

## Idempotency

Deposits, single-step transfers and conversions (REST and gRPC) run through [`idempotency.Store.Run`](../../internal/platform/idempotency/store.go):

```mermaid
flowchart TD
    a["Request with Idempotency-Key"] --> b{"Redis has a completed, response for scope:key?"}
    b -->|"yes, same fingerprint"| r1["Replay stored response, Idempotent-Replayed: true"]
    b -->|"yes, other fingerprint"| e1["422 idempotency_key_reused"]
    b -->|"no or Redis down"| c["Postgres: INSERT key in_progress, ON CONFLICT DO NOTHING"]
    c -->|inserted| w["Run work and complete key, in ONE transaction"]
    c -->|exists| d{"lock row, inspect"}
    d -->|"other fingerprint"| e1
    d -->|completed| r2["Replay, and cache in Redis"]
    d -->|"in progress, under 1 min"| e2["409 request_in_progress"]
    d -->|"in progress, abandoned"| w
    w -->|ok| ok["Commit, cache in Redis 1h, respond"]
    w -->|error| rel["Rollback, delete the claim, return the error"]
```

| Detail | Value |
|---|---|
| Scope | the caller's user ID: keys are unique per caller |
| Fingerprint | SHA-256 of `METHOD path\n` + the re-encoded request body (REST); `gRPC <method>` + deterministic protobuf bytes (gRPC) |
| Key length | 1–255 characters, else `400 idempotency_key_required` |
| Key lifetime | 24 h (`expires_at`), deleted by `keys.Cleanup` every hour |
| Claim lease | 1 minute: a claim older than that was abandoned and is taken over |
| Redis cache | completed responses only, 1 h TTL, includes the fingerprint |
| Replay | byte-for-byte the first response, plus `Idempotent-Replayed: true` (REST) or `idempotent-replayed: true` header metadata (gRPC) |

## Entries pagination

`GET /v1/wallets/{id}/entries` returns entries newest first. `limit` defaults to 20, max 100. The service fetches `limit + 1` rows: if the extra row comes back there is another page, without counting. The cursor is the last entry's ID, base64url-encoded and **opaque**; `decodeCursor` accepts only the one canonical spelling the server would produce (no `+`, leading zeros or alternate base64), which `FuzzDecodeCursor` fuzzes.

## Statements and the trial balance

### Statement

`GET /v1/wallets/{id}/statement.csv?from=2026-11-01&to=2026-11-30` ([`report.go`](../../internal/wallet/report.go)):

- Both days included, UTC, `to` ≥ `from`, at most one year apart; bad dates are `422`.
- Runs in **one read-only `REPEATABLE READ` snapshot** on the **reports pool**: the opening balance (`BalanceBefore`) and every page see the same moment, so running balances add up.
- **Keyset pagination** over `(created_at, id)` in pages of 500, served by the covering index `entries_account_id_created_at_idx ON entries (account_id, created_at, id) INCLUDE (direction, amount)` (migration 10, built `CONCURRENTLY`). The last page is as fast as the first.
- **Streams**: memory stays flat; the first lines leave before the last are read.
- Columns: `date, description, amount, balance, currency, transaction_id`. Money in is positive, out negative, formatted with the currency's own decimals (`fx.Format`: 1500 USD → `15.00`, 1500 JPY → `1500`).
- **CSV injection defense**: a description starting with `=`, `+`, `-`, `@`, tab or CR gets a leading `'`.
- `Content-Disposition: attachment; filename="statement-<from>-to-<to>.csv"`, `Cache-Control: no-store`.
- An error after the first byte panics with `http.ErrAbortHandler`, so the client sees a **broken download, never a short file that looks complete**.

### Trial balance

`GET /internal/trial-balance.csv?date=2026-11-30` (mTLS `ops`, port 9091) returns every ledger account's debits and credits before the end of that day, with all customer wallets aggregated as `customer wallets`, and a `total` row per currency via `GROUP BY currency, ROLLUP (account)`. Columns: `currency, account, debits, credits, balance`; each currency's `total` balance must be zero. [`loadtest/month-end.sh`](../../loadtest/month-end.sh) hammers it with 8 parallel clients for a minute to prove the bulkhead.

### The reports bulkhead

`wallet.NewStore(pool).ReportsOn(reports)`: statements, trial balances and reconciliation run on a separate pool of `WALLET_DB_REPORT_CONNS` (2) connections. "At the end of the month, finance can't take the connections that payments need." Both pools export `db_pool_*` metrics with `pool="main"` and `pool="reports"`.

## Reconciliation

[`reconcile.go`](../../internal/wallet/reconcile.go) runs five invariant checks inside **one** read-only repeatable-read snapshot on the reports pool, so a transfer committing halfway through can't look like a discrepancy:

| Check | Finds | Expected | Actual |
|---|---|---|---|
| `trial_balance` | a currency whose debits ≠ credits across all entries | 0 | the difference |
| `unbalanced_transaction` | any transaction unbalanced in a currency | 0 | the difference |
| `overdrawn_wallet` | a customer wallet with a negative balance | 0 | the balance |
| `holds_account` | a `holds` account whose balance ≠ the sum of open (`held`) holds | sum of open holds | account balance |
| `outbox_lag` | the oldest unpublished event waiting > 5 minutes | 300 s | its age in seconds |

The job's summary `{"checks": 5, "discrepancies": [...]}` is stored in `job_runs.summary`; every discrepancy is also logged at `ERROR` (`ledger discrepancy`). `make reconciliation` prints the last run's discrepancies; the gauge `reconciliation_discrepancies` reports them at every scrape (read from the database, so every replica agrees, and `NaN` when unknown). `TestReconcileFindsTampering` edits a deposit behind the ledger's back (as a superuser with triggers disabled) and checks that the job catches it.

### Scheduling and leader election

```mermaid
sequenceDiagram
    autonumber
    participant R1 as wallet replica 1
    participant R2 as wallet replica 2
    participant PG as Postgres
    R1->>PG: dedicated connection: SELECT pg_advisory_lock(hashtext('wallet-jobs'))
    PG-->>R1: granted, R1 leads, jobs_leader = 1
    R2->>PG: SELECT pg_advisory_lock(...) blocks
    loop every 5s
        R1->>PG: ping the session
    end
    Note over R1: slot = Next(now): At past a multiple of Every, from midnight UTC
    R1->>PG: INSERT job_runs (reconcile, slot) ON CONFLICT DO NOTHING
    R1->>R1: run with deadline = next slot
    R1->>PG: UPDATE job_runs SET status, summary, finished_at
    Note over R1: SIGTERM or lost session: stop jobs, wait, close connection
    PG-->>R2: lock granted, R2 leads
```

- [`jobs.Elector`](../../internal/platform/jobs/leader.go) campaigns on its own connection (never a pooled one, which could hand the session and the lock to someone else). Losing the session releases the lock; the next replica leads.
- [`jobs.Runner`](../../internal/platform/jobs/jobs.go): `Next(t) = t - At, truncated to Every, + Every + At`. Default `Every=24h`, `At=2h`: daily at 02:00 UTC. Compose sets `WALLET_RECONCILE_EVERY=15s` to watch it work.
- Each slot is claimed with `UNIQUE (job, slot)`: even a replica that wrongly believes it leads can't run the same slot twice. A run's deadline is the next slot, so runs never overlap. The history row is finished even during shutdown (`context.WithoutCancel`).

## Events and the outbox relay

Published to the `WALLET` stream ([`walletevents`](../../internal/wallet/walletevents/events.go)); full schemas in [api/events.md](../api/events.md):

| Event type | Subject | When | Aggregate |
|---|---|---|---|
| `wallet.wallet.created.v1` | `wallet.events.wallet.created.v1` | a customer wallet opens | wallet |
| `wallet.deposit.completed.v1` | `wallet.events.deposit.completed.v1` | a deposit posts | wallet |
| `wallet.transfer.completed.v1` | `wallet.events.transfer.completed.v1` | a single-step transfer posts, **or** a hold is captured | sender wallet |
| `wallet.conversion.completed.v1` | `wallet.events.conversion.completed.v1` | a conversion posts | sell wallet |

Stream config: subjects `wallet.events.>`, file storage, `WALLET_NATS_REPLICAS` replicas, limits retention, `MaxAge` 30 days, `MaxBytes` 1 GiB, discard old, duplicate window 10 minutes. Created or updated on every start with `natsx.EnsureStream`.

Each event is written with `enqueue` into the `outbox` table **in the transaction that made it happen**, together with the trace context. The [`outbox.Relay`](../../internal/platform/outbox/relay.go) publishes it:

```mermaid
flowchart TD
    start(["Run"]) --> pb["PublishBatch: BEGIN; SELECT up to 100 unpublished, ORDER BY seq FOR UPDATE SKIP LOCKED"]
    pb --> pub["publish each in order, Nats-Msg-Id = event_id, trace headers"]
    pub -->|"one fails"| stop["stop: nothing overtakes it"]
    pub --> mark["UPDATE published_at for those sent; COMMIT"]
    stop --> mark
    mark --> full{"batch was full?"}
    full -->|yes| pb
    full -->|no| wait["wait: LISTEN outbox notification, or a timer that doubles 50ms to 5s"]
    wait --> pb
```

Delivery is **at least once**: a crash between publishing and marking publishes again, and JetStream drops the copy because the `Nats-Msg-Id` was seen within the 10-minute duplicate window. A trigger on `outbox` runs `pg_notify('outbox', '')` once per committing transaction, so the relay usually wakes within milliseconds; if its `LISTEN` connection fails it polls and reconnects every 5 s. More in [architecture/reliability.md](../architecture/reliability.md).

## Background loops

| Loop | Interval and limits | Context |
|---|---|---|
| Outbox relay | batch 100; next batch immediately when full; otherwise wake on `NOTIFY` or wait 50 ms doubling to 5 s | own context, stops **after** the servers |
| Leader election | blocks on `pg_advisory_lock`; leader pings every 5 s; retry 5 s after errors | signal context |
| Reconcile job | `WALLET_RECONCILE_EVERY` at `WALLET_RECONCILE_AT` | leader's context, deadline = next slot |
| Idempotency cleanup | `DELETE ... WHERE expires_at < now()` every hour | signal context |
| Redis client | lazy, reconnects itself | |

## Database

Database `wallet` (owner `wallet_owner`, runtime role `wallet_app`); 10 migrations in [`db/wallet/migrations`](../../db/wallet/migrations), ERD in [data/data-model.md](../data/data-model.md).

| Table / view | Purpose |
|---|---|
| `accounts` | wallets and system accounts; `kind`, `owner_id`, `currency`, `normal_balance`, `frozen` |
| `transactions` | journal headers, append-only |
| `entries` | journal lines, append-only |
| `account_balances` (view) | derived balances |
| `holds` | money set aside for sagas |
| `fx_quotes` | priced, expiring, single-use quotes |
| `idempotency_keys` | proofs that requests ran, and their responses |
| `outbox` | events waiting to be published |
| `job_runs` | scheduled job history and summaries |

Seeded system accounts per currency (EUR, GBP, JPY, USD): `settlement` (debit-normal), `holds`, `fx`, `fx_fees` (credit-normal). `TestRuntimeRole` checks that `wallet_app` really can't `UPDATE` or `DELETE` entries.

## Startup and shutdown

```mermaid
sequenceDiagram
    autonumber
    participant M as main
    participant H as HTTP :8081 and :9091
    participant G as gRPC :9081
    participant J as elector and jobs
    participant O as outbox relay
    M->>M: config, logger, -migrate or telemetry
    M->>M: main pool, reports pool, metrics
    M->>M: Redis ping: warn only
    M->>M: NATS connect, EnsureStream WALLET
    M->>M: public key, mTLS certs, FX rates
    M->>M: keys.Cleanup goroutine
    M->>J: elector.Run with runner
    M->>O: relay.Run on its own context
    M->>H: listen 8081 and 9091
    M->>G: listen 9081
    Note over M: SIGTERM
    M->>G: health server Shutdown: NOT_SERVING
    M->>H: probes.Drain
    par within WALLET_SHUTDOWN_TIMEOUT
        M->>H: Shutdown
    and
        M->>G: GracefulStop, or Stop at the deadline
    end
    M->>O: stop relay, wait
    M->>J: wait for leader to step down
    M->>M: close NATS, main pool, reports pool, Redis
    M->>M: flush traces
```

Startup ([`cmd/wallet/main.go`](../../cmd/wallet/main.go)):

1. Flags `-healthcheck`, `-migrate`; config (exit 2 on any problem).
2. Logger; with `-migrate`, apply migrations as `wallet_owner` and exit.
3. Telemetry.
4. Main pool (`WALLET_DB_MAX_CONNS`); register outbox and `db_pool` metrics (`main`).
5. Reports pool (`WALLET_DB_REPORT_CONNS`); `db_pool` metrics (`reports`); reconciliation gauge.
6. Redis client and a ping: failure only logs "redis unreachable, idempotency keys use postgres only".
7. NATS connect (must succeed) and `EnsureStream(WALLET)`.
8. Auth public key → verifier; mTLS certificates.
9. Probes (check: `postgres`), `/metrics`.
10. FX dev rates (fails in production), `Store` with reports pool, `Service` with FX, idempotency store, REST handler, internal and debug routes.
11. gRPC server with interceptors and caller allow-list; register `WalletService`, `HoldService`, health; reflection in development.
12. Signal context; start `keys.Cleanup(ctx, 1h)`; start the elector with the `reconcile` job; start the relay on its own context.
13. Listen: HTTP `8081`, mTLS HTTP `9091`, gRPC `9081`.

Shutdown:

1. gRPC health server `Shutdown()` (all services report `NOT_SERVING`) and `probes.Drain(WALLET_DRAIN_DELAY)`.
2. HTTP `Shutdown` and gRPC `GracefulStop` **in parallel**, within one `WALLET_SHUTDOWN_TIMEOUT` deadline (gRPC falls back to `Stop`).
3. Stop the relay and wait: a batch it was in rolls back and goes out on the next start ("at least once").
4. Wait for the leader loop (its context was the signal context, so jobs stopped at the signal and another replica can take over while this one drains).
5. Close NATS, both pools, Redis.
6. Flush traces.

## Readiness

`/readyz` checks only `postgres` (`pool.Ping`). NATS is deliberately **not** checked: "while it's down, events wait in the outbox, and payments carry on". Redis is optional. gRPC clients see the standard health service.

## Configuration

From [`cmd/wallet/config.go`](../../cmd/wallet/config.go):

| Variable | Default | Meaning | Validation |
|---|---|---|---|
| `APP_ENV` | `development` | production refuses dev FX rates | `development` / `production` |
| `WALLET_HTTP_ADDR` | `:8081` | REST, probes, metrics | |
| `WALLET_GRPC_ADDR` | `:9081` | gRPC, mTLS | |
| `WALLET_INTERNAL_ADDR` | `:9091` | mTLS HTTP for `/internal/*` | |
| `WALLET_SHUTDOWN_TIMEOUT` | `10s` | | duration |
| `WALLET_DRAIN_DELAY` | `0` | | duration |
| `LOG_LEVEL` / `LOG_FORMAT` | `info` / `text` (`json` in production) | | |
| `WALLET_DATABASE_URL` | **required** | `wallet_app` URL (owner URL for `-migrate`) | set |
| `WALLET_DB_MAX_CONNS` | `10` | main pool | 1–100 |
| `WALLET_DB_REPORT_CONNS` | `2` | reports pool | 1 to `WALLET_DB_MAX_CONNS` |
| `WALLET_REDIS_URL` | `redis://localhost:6379/0` | idempotency cache | |
| `WALLET_AUTH_PUBLIC_KEY_FILE` | **required** | Ed25519 public key | set |
| `WALLET_NATS_URL` | `nats://localhost:4222` | | |
| `WALLET_NATS_REPLICAS` | `1` | copies of the `WALLET` stream (3 in production) | 1–5 |
| `WALLET_FX_QUOTE_TTL` | `30s` | how long a quote's price holds | duration |
| `WALLET_FX_FEE_BPS` | `50` | conversion fee, basis points | 0–1000 |
| `WALLET_RECONCILE_EVERY` | `24h` | reconciliation period (Compose: `15s`) | ≥ 1s |
| `WALLET_RECONCILE_AT` | `2h` | offset into each period (02:00 UTC) | duration |
| `WALLET_TLS_DIR` | `secrets/tls/wallet` | mTLS files | |

## Metrics

| Metric | Type | Labels | Meaning |
|---|---|---|---|
| `http_request_duration_seconds` | histogram | `method`, `route`, `code` | REST RED metrics |
| `outbox_pending_events` | gauge (query at scrape) | | unpublished events |
| `outbox_lag_seconds` | gauge (query at scrape) | | age of the oldest unpublished event |
| `db_pool_max_conns`, `db_pool_acquired_conns` | gauge | `pool` = `main` / `reports` | pool capacity and use |
| `db_pool_acquires_total`, `db_pool_waits_total`, `db_pool_wait_seconds_total` | counter | `pool` | waits climbing = requests queuing for a connection |
| `reconciliation_discrepancies` | gauge (query at scrape) | | discrepancies in the last successful run; anything but 0 needs a person; NaN if unknown |
| `job_runs_total` | counter | `job`, `status` | job runs |
| `jobs_leader` | gauge | | 1 on the leader; summed over replicas: 1 |

## Failure behaviour

| Failure | Effect |
|---|---|
| Redis down | Idempotency falls back to Postgres only (warnings logged); everything works |
| NATS down | Money keeps moving; events accumulate in `outbox`; `outbox_lag_seconds` grows; reconciliation flags lag over 5 minutes; relay catches up when NATS returns |
| Postgres down | Not ready; requests fail with `500`; relay and jobs log and retry |
| Serialization failure or deadlock | Transaction retried up to 5 times with jitter |
| Replica crash mid-request | The transaction rolls back; the idempotency claim is taken over after 1 minute by a retry |
| Leader crash | Postgres releases the advisory lock; another replica leads; a slot already in `job_runs` is not re-run |
| Long reports at month end | Confined to the reports pool; payments unaffected |

## Limitations and known gaps

- **No production FX provider**: `APP_ENV=production` makes the wallet exit at startup until a real `fx.Provider` is implemented ([`provider.go`](../../internal/fx/provider.go)).
- **No API to freeze or unfreeze** a wallet; the `frozen` flag can only be set in SQL.
- **No withdrawals / payouts**: money enters through deposits, which are trusted (no bank integration).
- Adding a currency requires a migration seeding its four system accounts.
- `holds` captured events use the sender's wallet as aggregate; releases publish no wallet event.
- Statement routes allow a year per request; very busy accounts stream large files through a gateway whose server `WriteTimeout` is 15 s.
- Expired, unused `fx_quotes` rows are never cleaned up.
