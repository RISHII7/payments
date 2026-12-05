# Feature catalog

This is the complete list of what Payments does, grouped by domain. Each feature says what it does, how it behaves at the edges, its limits and defaults (with the environment variable that changes them, where there is one), and where it lives in the code. If a behavior is not listed here, it is not in the code. Gaps and limitations are called out at the end of each domain and collected in [Known gaps](#known-gaps).

## Contents

1. [Feature map](#feature-map)
2. [Accounts and identity](#1-accounts-and-identity)
3. [Wallets and the ledger](#2-wallets-and-the-ledger)
4. [Deposits](#3-deposits)
5. [Transfers and sagas](#4-transfers-and-sagas)
6. [Risk, fraud and manual review](#5-risk-fraud-and-manual-review)
7. [FX quotes and conversions](#6-fx-quotes-and-conversions)
8. [Statements and reports](#7-statements-and-reports)
9. [Reconciliation](#8-reconciliation)
10. [Notifications](#9-notifications)
11. [Webhooks](#10-webhooks)
12. [API gateway](#11-api-gateway)
13. [Idempotency](#12-idempotency)
14. [Security](#13-security)
15. [Observability](#14-observability)
16. [Reliability](#15-reliability)
17. [Operations and tooling](#16-operations-and-tooling)
18. [Testing and chaos](#17-testing-and-chaos)
19. [Limits and defaults at a glance](#limits-and-defaults-at-a-glance)
20. [Known gaps](#known-gaps)

## Feature map

```mermaid
mindmap
  root((Payments))
    Identity
      Register
      Login
      Refresh rotation
      Reuse detection
      Logout
      Roles
    Ledger
      Wallets per currency
      Double entry
      Append only
      Derived balances
      Entries pagination
    Money movement
      Deposits
      Transfer sagas
      Holds
      FX conversions
    Risk
      Rule engine
      Velocity counters
      Manual review
      Audit log
    Reporting
      CSV statements
      Trial balance
      Reconciliation job
    Events
      Outbox
      NATS JetStream
      Emails
      Webhooks
    Edge
      Rate limits
      CORS
      Security headers
      Timeouts
    Platform
      mTLS
      Tracing
      Metrics
      Health probes
      Graceful shutdown
```

## 1. Accounts and identity

Owned by the [auth service](../services/auth.md). Code: [`internal/auth`](../../internal/auth/).

### 1.1 Registration

| | |
|---|---|
| Route | `POST /v1/auth/register` (public, rate-limited per IP) |
| Input | `{"email", "password"}` |
| Email rules | Trimmed; must parse as a bare address (`net/mail`, and the parsed address must equal the input), at most 254 characters. Stored as `citext`, so `Alice@Example.com` and `alice@example.com` are the same user. |
| Password rules | 12 to 128 characters, counted in Unicode runes. No composition rules: "Length is what makes a password strong." |
| Storage | argon2id, PHC string `$argon2id$v=19$m=65536,t=3,p=4$salt$hash`: 64 MiB, 3 passes, 4 lanes (RFC 9106's second recommendation), 16-byte salt, 32-byte key. |
| Result | `201` with `{id, email, created_at}`. Duplicate email: `409 conflict`. Invalid input: `422 invalid_input` with per-field messages. |
| Code | [`service.go` Register](../../internal/auth/service.go), [`password.go`](../../internal/auth/password.go) |

Hashing is bounded: at most `GOMAXPROCS` hashes run at once (`hashSlots`), each needing 64 MiB, so a burst of logins queues instead of exhausting memory, and gives up when the request's context ends.

### 1.2 Login

| | |
|---|---|
| Route | `POST /v1/auth/login` (public) |
| Result | `200` with an OAuth 2.0-shaped body: `access_token`, `token_type: "Bearer"`, `expires_in` (seconds), `refresh_token`. `Cache-Control: no-store`. |
| Failure | `401 unauthenticated`, "invalid email or password": the same message for an unknown email and a wrong password. |
| Timing safety | An unknown email still runs argon2id against a throwaway `dummyHash`, so both failures take the same time and nobody can probe who has an account. Hash comparison is constant-time. |
| Session | Each login starts a new refresh-token **family**. |

### 1.3 Access tokens

| Property | Value |
|---|---|
| Format | JWT, `EdDSA` (Ed25519) only; any other `alg` is refused. |
| Claims | `iss=payments-auth`, `aud=payments-api`, `sub=<user UUID>`, `iat`, `exp`, `jti` (random UUID), `roles` (omitted when empty). |
| Header | `kid` = first 8 bytes of SHA-256 of the public key, base64url. A token with another `kid` is refused. |
| Lifetime | `AUTH_ACCESS_TOKEN_TTL`, default 15 minutes, must be between 1m and 1h ("Nothing can take an access token back before it expires"). |
| Verification | Every service verifies locally with the public key (no call to auth). 30 seconds of clock leeway. Expiry is required. |
| Code | [`tokens.go`](../../internal/auth/tokens.go), [`authn.go`](../../internal/platform/authn/authn.go) |

### 1.4 Refresh with rotation and reuse detection

```mermaid
stateDiagram-v2
    [*] --> Active: login or refresh issues token
    Active --> Rotated: used once to refresh
    Active --> Revoked: logout, or family revoked
    Active --> Expired: after AUTH_REFRESH_TOKEN_TTL
    Rotated --> FamilyRevoked: presented again = reuse
    FamilyRevoked --> [*]
    Revoked --> [*]
    Expired --> [*]
```

| | |
|---|---|
| Route | `POST /v1/auth/refresh` with `{"refresh_token"}` (public) |
| Token | 32 random bytes, 43 base64url characters. Only its SHA-256 is stored (`refresh_tokens.token_hash`). |
| Lifetime | `AUTH_REFRESH_TOKEN_TTL`, default 30 days, must be longer than the access TTL. |
| Rotation | Each refresh locks the token row (`FOR UPDATE`), marks it `rotated_at`, and issues a successor in the same family with `parent_id` pointing back. Two concurrent refreshes with one token take turns; the second sees it rotated. |
| Reuse | A rotated token presented again means two parties hold it. The whole family is revoked and that revocation is committed even though the request fails; a warning is logged with `user_id`, `family_id` and the count revoked. The user must log in again. |
| Roles | Re-read on every refresh, so a removed role is gone from the next access token, at most 15 minutes later. |

### 1.5 Logout, me, and user lookup

| Route | Behavior |
|---|---|
| `POST /v1/auth/logout` | Revokes the refresh token's whole family. Unknown token is not an error. Always `204`. Access tokens already issued keep working until they expire. Through the gateway this route needs a valid access token. |
| `GET /v1/auth/me` | Returns the caller's `{id, email, created_at}`. Needs an access token. |
| `GET /internal/users/{id}` | For the notification service only, over mTLS on port 9082 (`mtls.Allow("notification")`). Returns any user's email. |

### 1.6 Roles

The `users.roles` column is a `text[]` constrained to `['reviewer']`. The `auth_app` database role has **no** `UPDATE` on `users`, so the running service cannot grant roles; an administrator does it by hand in SQL. The only role today is `reviewer`, which the transfer service's review API requires ([`000003_roles.up.sql`](../../db/auth/migrations/000003_roles.up.sql)).

## 2. Wallets and the ledger

Owned by the [wallet service](../services/wallet.md). Code: [`internal/wallet`](../../internal/wallet/). Full accounting model: [ledger](../data/ledger.md).

### 2.1 Wallets

| | |
|---|---|
| Open | `POST /v1/wallets` with `{"currency"}`. `201` with `Location: /v1/wallets/{id}`. |
| Rules | Currency must look like ISO 4217 (`^[A-Z]{3}$`) **and** have a `settlement` system account; today that is EUR, GBP, JPY, USD. Otherwise `422` "unsupported currency". |
| Uniqueness | One wallet per owner per currency (partial unique index). A second is `409 conflict`. |
| Read | `GET /v1/wallets/{id}`; a non-UUID or someone else's wallet is `404`. System accounts are never visible. |
| Balance | `GET /v1/wallets/{id}/balance` returns `{wallet_id, balance: {amount, currency}}`, derived from entries by the `account_balances` view. |
| Event | `wallet.wallet.created.v1`, written in the same transaction. |
| Frozen | `accounts.frozen` blocks holds into or out of a wallet and conversions; release always works, even into a frozen wallet. There is no API to freeze a wallet. |

### 2.2 The double-entry ledger

```mermaid
erDiagram
    accounts ||--o{ entries : "has"
    transactions ||--|{ entries : "made of"
    accounts {
        uuid id
        account_kind kind
        uuid owner_id
        text currency
        entry_direction normal_balance
        bool frozen
    }
    transactions {
        uuid id
        text description
    }
    entries {
        bigint id
        uuid transaction_id
        uuid account_id
        entry_direction direction
        bigint amount
        text currency
    }
```

| Guarantee | Enforced by |
|---|---|
| Every transaction has entries, and debits equal credits **in each currency** | `DEFERRABLE INITIALLY DEFERRED` constraint triggers on `transactions` and `entries`, checked at `COMMIT` |
| An entry's currency matches its account's | Composite foreign key `(account_id, currency)` → `accounts (id, currency)` |
| Amounts are positive | `CHECK (amount > 0)`; direction says which way |
| History never changes | `BEFORE UPDATE OR DELETE` triggers raise `restrict_violation`, **and** `wallet_app` has `UPDATE, DELETE` revoked on `transactions` and `entries` |
| Balances are never stored | `account_balances` view sums entries with the account's normal balance |
| No overdraft | Balance checked after locking the account row, inside the transaction |

### 2.3 Entries pagination

| | |
|---|---|
| Route | `GET /v1/wallets/{id}/entries?limit=&cursor=` |
| Order | Newest first, by entry ID. |
| Limit | Default 20, max 100 (`DefaultPageSize`, `MaxPageSize`). |
| Cursor | Opaque: base64url of the last entry's ID. Only the exact cursor the server would write is accepted (no `+`, leading zeros, or alternative base64 spellings). Fuzz-tested. |
| Next page | Fetches `limit+1` rows; `next_cursor` is present only if there is another page. |

### 2.4 Direct wallet transfer (internal)

The wallet service itself offers an atomic, single-transaction transfer: REST `POST /v1/transfers` on port 8081 and gRPC `WalletService.Transfer`, both idempotent. It locks both accounts in UUID byte order, checks the balance, posts debit/credit, and emits `wallet.transfer.completed.v1`. The public API does **not** route to it: the gateway sends `/v1/transfers` to the transfer service's saga instead.

## 3. Deposits

| | |
|---|---|
| Route | `POST /v1/wallets/{id}/deposits` with `{"amount", "currency"}` and an `Idempotency-Key` header. Through the gateway this becomes a gRPC `Deposit`. |
| Amount | 1 to 100,000,000 minor units (`MaxAmount`: a million dollars or euros). |
| Currency | Must equal the wallet's currency, so `500` can never silently mean yen in a dollar wallet. |
| Postings | Debit `settlement/<currency>` (money we now hold at the bank), credit the wallet. |
| Event | `wallet.deposit.completed.v1`. |
| Result | `201` with `{transaction_id, wallet_id, amount, created_at}`; a replay sets `Idempotent-Replayed: true`. |

A deposit is a ledger simulation of money arriving: there is no bank integration.

## 4. Transfers and sagas

Owned by the [transfer service](../services/transfer.md). Code: [`internal/transfer`](../../internal/transfer/).

### 4.1 The API

| Route | Behavior |
|---|---|
| `POST /v1/transfers` | Body `{from, to, amount, currency}`, `Idempotency-Key` required (1 to 255 chars). Validates UUIDs, `from != to`, amount 1..100,000,000, currency shape. Answers **`202 Accepted`** at once with the transfer and `Location: /v1/transfers/{id}`, then wakes the orchestrator. |
| Retry with same key | Same body: same transfer, `202`, `Idempotent-Replayed: true`. Different body: `422 idempotency_key_reused`. Enforced by `UNIQUE (user_id, idempotency_key)`. |
| `GET /v1/transfers/{id}` | The transfer and its `state`, `failure_reason`. Someone else's: `404`. |

### 4.2 The state machine

```mermaid
stateDiagram-v2
    [*] --> pending: POST /v1/transfers
    pending --> funds_held: screened allow, hold succeeded
    pending --> in_review: screened review, hold succeeded
    pending --> failed: deny, or hold rejected
    in_review --> funds_held: reviewer approves
    in_review --> compensating: reviewer rejects, or 24h timeout
    funds_held --> completed: capture succeeded
    funds_held --> compensating: capture rejected
    compensating --> reversed: release succeeded
    completed --> [*]
    failed --> [*]
    reversed --> [*]
```

| State | Meaning | Event emitted on entry |
|---|---|---|
| `pending` | Accepted; nothing has moved. | none |
| `in_review` | Money held; waiting for a person or the timeout. | `transfer.review_required.v1` |
| `funds_held` | Money left the sender into a hold. | none |
| `completed` | The receiver has it. | `transfer.completed.v1` |
| `compensating` | A later step failed; giving the hold back. | none |
| `failed` | Refused before anything moved. | `transfer.failed.v1` |
| `reversed` | The hold went back to the sender. | `transfer.failed.v1` |

### 4.3 How the saga runs

| Mechanism | Detail |
|---|---|
| Steps | `pending` → **hold**; `in_review` → **review** (only claimed once timed out, then rejects); `funds_held` → **capture**; `compensating` → **release**. Defined as data in `saga` map ([saga.go](../../internal/transfer/saga.go)). |
| Claiming | `ClaimTransfers` leases up to 10 due transfers for 10 seconds using `FOR UPDATE SKIP LOCKED`, so any number of replicas share work. |
| Optimistic versions | Every write bumps `version`; `AdvanceTransfer` only applies if `state` and `version` still match, else `ErrStale` ("transfer moved on without us"). |
| Wake-up | A new transfer or a review verdict wakes the orchestrator immediately; otherwise it polls every second. |
| Retries | A failed (not rejected) step is retried with exponential backoff from 1s, doubling to a 1-minute cap, with jitter; each try is a `transfer_steps` row. |
| Rejections | Final answers from the wallet (gRPC `FailedPrecondition` with an `ErrorInfo` reason, `NotFound`, `InvalidArgument`) become a `Rejection` and move the saga to its rejected state with a `failure_reason` such as `insufficient_funds`, `wallet_frozen`, `wallet_not_found`, `invalid_request`, `currency_mismatch`. |
| Idempotent steps | The hold ID **is** the transfer ID, so a retried hold, capture or release is harmless. |
| Shutdown | A step that has started finishes (`context.WithoutCancel`). |
| History | `transfer_steps` (insert-only for `transfer_app`) records every try; `risk_decisions` every decision. |

### 4.4 Failure reasons

| `failure_reason` | Cause |
|---|---|
| `risk_declined` | The risk engine denied it. |
| `insufficient_funds` | Hold refused: the wallet can't cover it. |
| `wallet_frozen` | Sender or receiver frozen. |
| `currency_mismatch` | Receiver's wallet is in another currency (found at capture). |
| `wallet_not_found` | Sender's wallet isn't the user's, or the receiver doesn't exist. |
| `invalid_request` | The wallet rejected the request's arguments. |
| `review_rejected` | A reviewer rejected it. |
| `review_timed_out` | Nobody decided within `TRANSFER_REVIEW_TIMEOUT` (24h). |
| `failed_precondition` | Any other final refusal without a reason. |

## 5. Risk, fraud and manual review

Code: [`internal/transfer/risk`](../../internal/transfer/risk/), [`screen.go`](../../internal/transfer/screen.go).

### 5.1 Signals

Gathered before any rule runs, so rules are pure and do no I/O:

| Signal | Source |
|---|---|
| `Amount` | Transfer amount converted to US cents, rounded **up**, using the FX provider. |
| `Recent.Count`, `Recent.Amount` | Redis sliding window per user (`risk:velocity:<user>`), atomic Lua script; a retried transfer counts once (`ZADD NX`). |
| `RecentUnknown` | True if Redis didn't answer. |
| `ReceiverFrozen`, `ReceiverAge` | `HoldService.DescribeWallet` on the receiving wallet. |
| `PaidBefore` | Has this user completed a transfer to this wallet before (`transfers_paid_idx`). |

### 5.2 Rules

Run in order; **every** rule runs even after a deny, so the record shows everything that was wrong. The strongest decision wins (`allow < review < deny`).

| Rule (reason) | Decision | Condition | Default threshold (env) |
|---|---|---|---|
| `receiver_frozen` | deny | receiving wallet frozen | |
| `velocity_count` | deny | more than N transfers in the count window | 5 in 10 min (`TRANSFER_RISK_MAX_COUNT`, `TRANSFER_RISK_COUNT_WINDOW`) |
| `velocity_amount` | review | more than X sent in the amount window | $2,000 = 200,000 cents in 24h (`TRANSFER_RISK_MAX_AMOUNT`, `TRANSFER_RISK_AMOUNT_WINDOW`) |
| `velocity_unknown` | review | Redis unavailable | |
| `large_amount` | review | single transfer at or above | $1,000 = 100,000 cents (`TRANSFER_RISK_REVIEW_ABOVE`) |
| `new_wallet` | review | receiver younger than age **and** amount above | 24h and $250 = 25,000 cents (`TRANSFER_RISK_NEW_WALLET_AGE`, `TRANSFER_RISK_FIRST_TIME_ABOVE`) |
| `new_recipient` | review | never paid this wallet **and** amount above | $250 (`TRANSFER_RISK_FIRST_TIME_ABOVE`) |

### 5.3 What each decision does

```mermaid
flowchart TD
    P["pending transfer"] --> S["screen: gather signals, run rules"]
    S --> D{"decision"}
    D -->|"deny"| F["failed, risk_declined, nothing held"]
    D -->|"allow"| H1["hold money"] --> FH["funds_held"] --> C["capture"] --> OK["completed"]
    D -->|"review"| H2["hold money"] --> IR["in_review, event: review_required"]
    IR -->|"approve"| FH
    IR -->|"reject or 24h"| CP["compensating"] --> R["release"] --> RV["reversed"]
```

### 5.4 Manual review

| | |
|---|---|
| Routes | `POST /internal/transfers/{id}/approve` and `/reject`, body `{"note"}` (required). |
| Where | Transfer service's internal port **9083**, over mTLS. Never routed by the gateway. |
| Who | Caller's certificate must be `ops` (`mtls.Allow("ops")`), **and** the request must carry a valid access token **with the `reviewer` role**. The reviewer is whoever signed in, never a name from the body. |
| Effect | Approve → `funds_held` (then capture). Reject → `compensating` (then release), `failure_reason=review_rejected`. The orchestrator is woken at once. |
| Recorded | A `risk_decisions` row (`approve`/`reject`, `decided_by` = reviewer ID, note), a `transfer_steps` row, and an `audit_log` row (`transfer.approve`/`transfer.reject`, with amount, currency, user, note, calling service, request ID, trace ID), all in one transaction. |
| Conflicts | Not in review, or someone (or the timeout) decided first: `409 conflict`. |
| Timeout | `TRANSFER_REVIEW_TIMEOUT`, default 24h; then `review_timed_out`, and the money goes back. |

## 6. FX quotes and conversions

Code: [`internal/wallet/fx.go`](../../internal/wallet/fx.go), [`internal/fx`](../../internal/fx/).

### 6.1 Quotes

| | |
|---|---|
| Route | `POST /v1/fx/quotes` with `{from, to, sell_amount}` **or** `{from, to, buy_amount}` (exactly one). |
| Currencies | Both must have an `fx` system account (EUR, GBP, JPY, USD), and differ. |
| Pricing | Mid-market rate from the `fx.Provider`. Selling: `buy = Convert(sell)` rounded **down**. Buying: `sell = Cost(buy)` rounded **up**, the smallest sell that buys at least `buy`. |
| Fee | `WALLET_FX_FEE_BPS`, default 50 bps (0.5%), 0..1000, of the sell amount, rounded **up** (never free: 1 cent minimum on any nonzero sale). Charged on top of the sell amount. |
| Validity | `WALLET_FX_QUOTE_TTL`, default 30s, by the **database** clock. |
| Limits | Amounts 1..`MaxAmount`; a sale too small to buy anything, or a purchase that would cost more than `MaxAmount`, is `422`. |
| Result | `201` with `{id, sell, buy, fee, rate, expires_at}`. `rate` is a JSON **string**, like `"0.9215"`. Quote IDs are UUIDv7. |

### 6.2 Conversions

| | |
|---|---|
| Route | `POST /v1/fx/conversions` with `{"quote_id"}` and an `Idempotency-Key`. |
| Requires | The owner has unfrozen wallets in **both** currencies (`wallet_required` otherwise) and enough money for sell + fee (`insufficient_funds`). |
| Postings | Up to six entries in one transaction; each currency balances on its own (see diagram). |
| Once only | The quote row is locked `FOR UPDATE` and marked with the transaction that used it (`fx_quotes.transaction_id UNIQUE`). A different request for a used quote gets `422 quote_used`; an expired one `422 quote_expired`; someone else's `404`. A retry with the same key replays. |
| Event | `wallet.conversion.completed.v1` with sold, fee, bought, rate. |

```mermaid
flowchart LR
    subgraph USD["USD side balances"]
        AU["Alice USD wallet"] -->|"debit 100.00"| FXU["fx USD"]
        AU -->|"debit 0.50 fee"| FEE["fx_fees USD"]
    end
    subgraph EUR["EUR side balances"]
        FXE["fx EUR"] -->|"credit 92.15"| AE["Alice EUR wallet"]
    end
```

Worked example at the development rate USD/EUR `0.9215` with the default fee: selling 10,000 cents ($100.00) buys `10000 × 0.9215 = 9215` euro cents (€92.15); the fee is `ceil(10000 × 50 / 10000) = 50` cents. Alice's dollar wallet goes down by $100.50.

### 6.3 Exact arithmetic

| | |
|---|---|
| Rates | `fx.Rate`, an `int64` of ten-billionths: `0.9215` is `9_215_000_000`. Parsed from decimal strings exactly; never a float. |
| Exponents | EUR 2, GBP 2, JPY 0, KWD 3, USD 2 (ISO 4217). |
| Overflow | Multiplication in `math/big`; results that don't fit in `int64` are `fx: amount too large`. |
| Development rates | 12 pairs among USD, EUR, GBP, JPY in [`devrates.json`](../../internal/fx/devrates.json), embedded in the binary. Refused in production. |

## 7. Statements and reports

### 7.1 Customer statements

| | |
|---|---|
| Route | `GET /v1/wallets/{id}/statement.csv?from=YYYY-MM-DD&to=YYYY-MM-DD` (both days included, UTC). Gateway timeout 1 minute. |
| Range | `to >= from`, at most one year. |
| Columns | `date, description, amount, balance, currency, transaction_id`; amounts as decimals in the currency's own minor units (`15.00`, `1500` yen), money out negative, running balance after each line. |
| Opening balance | Sum of entries before `from` (`BalanceBefore`). |
| Streaming | Pages of 500 entries, keyset-paginated on `(created_at, id)`, in one `REPEATABLE READ` read-only snapshot, on the reports pool. Memory stays flat; the first line leaves before the last is read. |
| Safety | Descriptions starting with `= + - @`, tab or CR get a leading `'` (CSV formula injection). `Cache-Control: no-store`. A failure mid-stream aborts the connection, so a truncated file never looks complete. |
| Index | `entries_account_id_created_at_idx (account_id, created_at, id) INCLUDE (direction, amount)`, built `CONCURRENTLY`; sums are index-only. |

### 7.2 Trial balance

| | |
|---|---|
| Route | `GET /internal/trial-balance.csv?date=YYYY-MM-DD` on the wallet's internal port **9091**, mTLS, `ops` only. |
| Content | Every ledger account's debits, credits and balance at the end of that day, per currency, with customer wallets aggregated as `customer wallets`, and a `total` row per currency whose balance must be zero. |

## 8. Reconciliation

Code: [`reconcile.go`](../../internal/wallet/reconcile.go), [`internal/platform/jobs`](../../internal/platform/jobs/).

| Check | Finds |
|---|---|
| `trial_balance` | Debits ≠ credits across all entries in a currency. |
| `unbalanced_transaction` | Any transaction unbalanced in a currency. |
| `overdrawn_wallet` | Any customer wallet below zero. |
| `holds_account` | The `holds` account's balance ≠ the sum of open holds. |
| `outbox_lag` | An event unpublished for more than five minutes. |

| | |
|---|---|
| Schedule | `WALLET_RECONCILE_EVERY` (default 24h) at offset `WALLET_RECONCILE_AT` (default 2h): 02:00 UTC daily. Docker Compose sets 15s for demos. |
| One runner | Only the leader replica runs it (Postgres advisory lock `wallet-jobs`), and each slot is claimed once in `job_runs (job, slot) UNIQUE`. |
| Consistency | All checks run in one `REPEATABLE READ` snapshot on the reports pool, so an in-flight transfer can't look like a discrepancy. |
| Output | `job_runs.summary` JSON `{checks, discrepancies[]}`; every discrepancy is also logged at error level; gauge `reconciliation_discrepancies` (NaN if unknown). `make reconciliation` prints the last run. |

## 9. Notifications

Owned by the [notification service](../services/notification.md). Code: [`internal/notification`](../../internal/notification/).

| Event | Recipient | Subject |
|---|---|---|
| `transfer.completed.v1` | Sender | "You sent 15.00 USD" |
| `transfer.failed.v1` | Sender | "Your transfer of 15.00 USD didn't go through" (with reason) |
| `transfer.review_required.v1` | Sender | "Your transfer of 15.00 USD is being reviewed" |
| `wallet.transfer.completed.v1` | Receiver (`to.owner_id`) | "You received 15.00 USD" |

| | |
|---|---|
| Consumption | Durable pull consumer `notification` on `TRANSFER` (`transfer.events.>`) and `WALLET` (`wallet.events.transfer.completed.v1`), deliver-new, explicit ack, `AckWait` 30s, `MaxAckPending` 100. |
| Exactly-once email | `notifications.event_id` primary key: the row is inserted and the email sent in one transaction; a duplicate delivery finds the row and sends nothing. The email's `Message-ID` is the event ID. |
| Addresses | Looked up from auth over mTLS (`GET /internal/users/{id}`), cached in memory for 1 minute, up to 10,000 entries. Events carry IDs, never addresses. |
| Retries | Up to 5 deliveries; backoff 1s doubling to 1 min with jitter (`NakWithDelay`). |
| Permanent errors | Undecodable events, unknown users and SMTP 5xx skip retries. |
| Dead letters | Given-up messages go to `dead_letters` (stream, seq, payload, error, deliveries) and are terminated; `notification_dead_letters_total` counts them. `make dead-letters` lists them; `make replay-dead-letters` re-sends them through the same idempotent path. |
| Delivery | SMTP (`NOTIFICATION_SMTP_ADDR`, default `localhost:1025`, Mailpit in development) from `no-reply@payments.example`. |

## 10. Webhooks

Owned by the [webhook service](../services/webhook.md). Code: [`internal/webhook`](../../internal/webhook/). Receiver guide: [webhooks API](../api/webhooks.md).

| Feature | Behavior |
|---|---|
| Endpoints | `POST /v1/webhooks/endpoints` `{url, event_types}`; `GET` lists (never secrets); `DELETE .../{id}`. Event types: `transfer.completed.v1`, `transfer.failed.v1`, `transfer.review_required.v1`. |
| Secret | `whsec_` + 32 random bytes in base64, returned **once** on creation. |
| URL checks | Absolute http/https, no userinfo; in production https only, and no loopback, private, link-local, multicast or unspecified addresses; link-local (cloud metadata `169.254.169.254`) refused always. |
| SSRF at connect time | The dialer re-checks the **resolved** IP on every connection; no proxy from the environment; redirects are failures. |
| Fan-out | Durable consumer `webhook` on `TRANSFER`; one `webhook_deliveries` row per event per subscribed endpoint; `UNIQUE (endpoint_id, event_id)` makes redelivery harmless. |
| Payload | Envelope `{id, type, created_at, data}`; exact bytes stored and re-sent on every retry. |
| Signing | Standard Webhooks: headers `Webhook-Id` (event ID), `Webhook-Timestamp`, `Webhook-Signature: v1,<base64 HMAC-SHA256 of id.timestamp.body>`. Receivers allow 5 minutes of skew and accept any of several space-separated signatures (rotation). |
| Delivery | Worker claims 20 due deliveries at a time, leased 1 minute, `SKIP LOCKED`; 10s timeout per attempt; any 2xx succeeds; reads at most 64 KiB of the response. |
| Retries | Waits of 5s, 5m, 30m, 2h, 5h, 10h, 10h (about 27.6 hours in all) plus up to 10% jitter; then `failed`. Override with `WEBHOOK_RETRY_SCHEDULE`. |
| Log and replay | `GET /v1/webhooks/deliveries?endpoint=` shows the last 50 with status, error and latency; `POST .../deliveries/{id}/replay` resets one to pending with the full schedule (`202`). |
| Example receiver | [`cmd/webhook-receiver`](../../cmd/webhook-receiver/main.go) verifies before parsing and deduplicates by `Webhook-Id`. |

## 11. API gateway

Owned by the [gateway](../services/gateway.md). Code: [`internal/gateway`](../../internal/gateway/).

### 11.1 Routing

| Public route | Upstream | Protocol | Timeout | Limiter |
|---|---|---|---|---|
| `POST /v1/auth/register`, `/login`, `/refresh` | auth `:8082` | HTTP proxy | 5s | per IP |
| `/v1/auth/*` (others) | auth `:8082` | HTTP proxy | 5s | JWT + per user |
| `POST /v1/wallets`, `GET /v1/wallets/{id}`, `GET .../balance`, `POST .../deposits` | wallet `:9081` | gRPC (translated) | 3s | JWT + per user |
| `GET /v1/wallets/{id}/statement.csv` | wallet `:8081` | HTTP proxy | 1 min | JWT + per user |
| `/v1/fx/*` | wallet `:8081` | HTTP proxy | 3s | JWT + per user |
| `POST /v1/transfers`, `GET /v1/transfers/{id}` | transfer `:8083` | HTTP proxy | 3s | JWT + per user |
| `/v1/webhooks/*` | webhook `:8085` | HTTP proxy | 3s | JWT + per user |
| anything else | | | | JSON `404` |

`/internal/*` is never routed.

### 11.2 Edge protections

| Protection | Detail |
|---|---|
| Rate limiting | Token bucket in Redis (atomic Lua, Redis's clock): `GATEWAY_IP_LIMIT` 20/min per IP on public routes, `GATEWAY_USER_LIMIT` 120/min per user on private ones. Headers `X-RateLimit-Limit`, `X-RateLimit-Remaining`; on refusal `429 rate_limited` with `Retry-After` in whole seconds. **Fails open** if Redis is down. |
| CORS | Origins from `GATEWAY_CORS_ORIGINS` (default `http://localhost:5173`). Methods `GET, POST`; headers `Authorization, Content-Type, Idempotency-Key, X-Request-ID`; exposes `X-Request-ID, Retry-After, X-RateLimit-*, Idempotent-Replayed`; preflight cached 600s. Preflights answer `204` before auth. |
| Security headers | `X-Content-Type-Options: nosniff`, `X-Frame-Options: DENY`, `Content-Security-Policy: default-src 'none'; frame-ancestors 'none'`, `Referrer-Policy: no-referrer`, `Strict-Transport-Security: max-age=63072000; includeSubDomains`. |
| Body limit | 64 KiB at the gateway (services cap at 1 MiB). |
| Server timeouts | Read header 5s, read 10s, write 15s, idle 60s, max header 16 KiB. |
| Upstream errors | `502 upstream_unavailable`, `504 upstream_timeout`; internal details only in logs. |
| Proxy hygiene | Client-supplied `X-Forwarded-*` dropped; request ID forwarded; shared 32 KiB buffer pool; 100 idle connections per host. |
| Tracing | The client's trace context is **linked**, never continued: nobody outside decides what we sample. |

## 12. Idempotency

Code: [`internal/platform/idempotency`](../../internal/platform/idempotency/).

| | |
|---|---|
| Applies to | Wallet deposits, wallet direct transfers, FX conversions (REST and gRPC). Transfer-service transfers use their own `(user_id, idempotency_key)` uniqueness. |
| Key | `Idempotency-Key` header (gRPC: `idempotency_key` field), 1–255 chars, scoped to the calling user. |
| Fingerprint | SHA-256 of method, path and the re-encoded body (gRPC: method and deterministic protobuf), so whitespace and field order don't matter but any value does. |
| Outcomes | First: runs. Retry, same request, completed: stored response, byte for byte, `Idempotent-Replayed: true`. Same key, different request: `422 idempotency_key_reused`. Still running: `409 request_in_progress` (gRPC `ABORTED`). Failed: key released, so a fixed request can reuse it. |
| Atomicity | The work and the stored response commit in one transaction. |
| Abandoned claims | A claim older than 1 minute is taken over. |
| Storage | Postgres `idempotency_keys`, 24h TTL, hourly cleanup; Redis fast path for completed responses, 1h TTL, best-effort. |

## 13. Security

Detail: [security model](../security/security-model.md).

| Feature | Detail |
|---|---|
| mTLS between services | TLS 1.3, certificates from a private CA naming exactly one service; `mtls.Allow` (HTTP) and `mtls.Authorize` (gRPC) check the caller's name per route or per gRPC service. |
| gRPC authorization map | `WalletService`: gateway. `HoldService`: transfer. Health: gateway, transfer. |
| Internal ports | wallet 9091 (ops), auth 9082 (notification), transfer 9083 (ops + reviewer), gateway 9088 (ops pprof). |
| Least-privilege DB | Per service an `_owner` role (migrations) and an `_app` role (data only); `REVOKE CONNECT ... FROM PUBLIC`; ledger and audit tables insert-only. |
| Audit log | `audit_log` in the transfer database; `transfer_app` may only `INSERT`. |
| Supply chain | CI: `go mod verify`, `govulncheck` daily, `staticcheck`, `buf` breaking-change checks, actions pinned to commit SHAs, least-privilege workflow permissions. |
| Containers | Distroless, non-root (65532), read-only root FS, all capabilities dropped, `no-new-privileges`. |
| Ownership hiding | Other users' resources are `404`. |

## 14. Observability

Detail: [observability](../operations/observability.md).

| Signal | What |
|---|---|
| Traces | OpenTelemetry over OTLP/HTTP (`OTEL_EXPORTER_OTLP_ENDPOINT`); 100% sampled in development, 10% in production, parent-based. Spans for HTTP, gRPC, every SQL query (no arguments), outbox publish, NATS consume, saga steps, SMTP. Trace context persisted in `trace_context` columns and NATS headers. |
| Metrics | Prometheus `/metrics` on each service (gateway on 9080). `http_request_duration_seconds`, `transfers_finished_total`, `transfer_step_retries_total`, `risk_decisions_total`, `outbox_pending_events`, `outbox_lag_seconds`, `db_pool_*`, `job_runs_total`, `jobs_leader`, `reconciliation_discrepancies`, `notification_dead_letters_total`, `webhook_attempts_total`. |
| Logs | `log/slog`, text in development, JSON in production; every line has `service`, `version`, and from context `request_id`, `user_id`, `peer`, `trace_id`, `span_id`. Health checks and scrapes are not logged or traced. |
| Dashboards | Grafana "Payments" dashboard provisioned from files. |
| Profiling | `net/http/pprof` under `/internal/debug/pprof/` on internal mTLS ports, `ops` only. |
| Request IDs | `X-Request-ID` (kept if valid: ≤64 of `[A-Za-z0-9_-]`) propagated over HTTP and gRPC metadata. |

## 15. Reliability

Detail: [reliability patterns](../architecture/reliability.md).

| Feature | Detail |
|---|---|
| Transactional outbox | Events committed with the change; relay publishes in order with `Nats-Msg-Id`; woken by `LISTEN/NOTIFY`, else polls 50ms→5s. |
| Stream dedup | `WALLET` and `TRANSFER` streams drop duplicates within 10 minutes; retain 30 days. |
| Serialization retry | Postgres `40001`/`40P01` retried up to 5 times with full jitter. |
| Deadlock avoidance | Accounts locked in byte order of their UUIDs. |
| Graceful shutdown | Readiness fails first (`*_DRAIN_DELAY`), servers drain within `*_SHUTDOWN_TIMEOUT` (10s), then background workers, then connections, then traces. |
| Health probes | `/healthz` (liveness, checks nothing) and `/readyz` (readiness: Postgres; plus NATS for notification and webhook). `-healthcheck` flag for Docker. |
| Bulkhead | The wallet's reports use a separate pool (`WALLET_DB_REPORT_CONNS`, default 2). |
| gRPC client | Round-robin over headless DNS, retries on `UNAVAILABLE` (and `ABORTED` for idempotent writes), retry throttling, per-call deadline. Server closes connections after ~30s so new replicas get traffic. |
| Degraded modes | Redis down: no rate limits, idempotency via Postgres only, transfers go to review. NATS down: events wait in outboxes, payments continue. |

## 16. Operations and tooling

| Tool | Purpose |
|---|---|
| `make keys`, `make certs` | Ed25519 signing keys; development CA and certificates (7 days). |
| `make run-<service>` | Build with a git version stamp and run locally. |
| `-migrate` flag | Apply embedded migrations and exit. |
| `make migrate-up/down/version/new` | golang-migrate CLI per `SERVICE`. |
| `make dead-letters`, `replay-dead-letters` | Notification dead-letter queue. |
| `make reconciliation` | Last reconciliation's discrepancies. |
| `make slow-queries` | Top 8 by mean time from `pg_stat_statements`. |
| `make images`, `make deploy`, `make k8s-secrets` | kind + Helm. |
| `cmd/eventlog` | Prints wallet events as a durable consumer. |
| `cmd/devca` | Development certificate authority. |
| `scripts/traffic.sh` | Steady traffic for dashboards. |

See [tools](../services/tools.md) and the [runbook](../operations/runbook.md).

## 17. Testing and chaos

Detail: [testing](../development/testing.md).

| Layer | What |
|---|---|
| Unit | `make test` (`-short`): no Docker. |
| Integration | Testcontainers: real Postgres (with the real roles and migrations), NATS, Redis. |
| Race | `make test-race` in CI. |
| Fuzz | `FuzzDecodeCursor`. |
| Property under concurrency | Books balance under load; concurrent transfers conserve money; retry storms move money once. |
| Load | k6, 40 transfers/s; thresholds p95 < 200ms, p99 < 500ms, errors < 1%, checks > 99%. Runs in CI. |
| Chaos | `make chaos-up` + `go run ./cmd/chaos -faults chaos/gameday.sh`: kills the wallet, transfer service and NATS, adds 2.5s latency and cuts the wallet's network with Toxiproxy, restarts Postgres, then verifies six invariants against the databases. |

## Limits and defaults at a glance

| Setting | Default | Variable |
|---|---|---|
| Max single amount | 100,000,000 minor units | (constant `MaxAmount`) |
| Password length | 12–128 runes | |
| Access token TTL | 15m (1m–1h) | `AUTH_ACCESS_TOKEN_TTL` |
| Refresh token TTL | 30 days | `AUTH_REFRESH_TOKEN_TTL` |
| Idempotency key TTL | 24h | (constant) |
| Idempotency cache TTL | 1h | (constant) |
| FX quote TTL | 30s | `WALLET_FX_QUOTE_TTL` |
| FX fee | 50 bps | `WALLET_FX_FEE_BPS` |
| Reconciliation | daily 02:00 UTC | `WALLET_RECONCILE_EVERY`, `WALLET_RECONCILE_AT` |
| Review timeout | 24h | `TRANSFER_REVIEW_TIMEOUT` |
| Velocity count | 5 per 10 min | `TRANSFER_RISK_MAX_COUNT`, `TRANSFER_RISK_COUNT_WINDOW` |
| Velocity amount | $2,000 per 24h | `TRANSFER_RISK_MAX_AMOUNT`, `TRANSFER_RISK_AMOUNT_WINDOW` |
| Review above | $1,000 | `TRANSFER_RISK_REVIEW_ABOVE` |
| First-time above | $250 | `TRANSFER_RISK_FIRST_TIME_ABOVE` |
| New wallet age | 24h | `TRANSFER_RISK_NEW_WALLET_AGE` |
| IP rate limit | 20/min | `GATEWAY_IP_LIMIT` |
| User rate limit | 120/min | `GATEWAY_USER_LIMIT` |
| Gateway body | 64 KiB | |
| Service body | 1 MiB | |
| Entries page | 20 (max 100) | `limit` |
| Statement range | 1 year | |
| Webhook retries | 7 (5s…10h) | `WEBHOOK_RETRY_SCHEDULE` |
| Notification attempts | 5 | |
| Event retention | 30 days | |

All variables: [configuration](../operations/configuration.md).

## Known gaps

These are true of the current code; plan around them.

1. **No real money in or out.** Deposits are internal postings; no withdrawals or payouts.
2. **Development FX rates only.** Production refuses to start without a real provider, which does not exist yet.
3. **Only four currencies.** EUR, GBP, JPY, USD have settlement, holds and fx accounts; KWD has an exponent but no accounts. A new currency needs a migration.
4. **No API to freeze wallets or grant roles.** Both are done in SQL by an administrator.
5. **Access tokens can't be revoked** before they expire (15 minutes by default).
6. **One signing key at a time.** Verifiers accept a single `kid`; key rotation needs a coordinated redeploy.
7. **Plain HTTP behind the gateway.** Gateway → auth, transfer, webhook and wallet REST traffic is HTTP; services re-verify the JWT. mTLS covers gRPC and the internal ports. The webhook service has no mTLS at all.
8. **CORS allows only `GET` and `POST`**, so a browser app can't `DELETE` webhook endpoints.
9. **Re-screening on retry.** If the hold step fails and retries while `pending`, screening runs again and records another `risk_decisions` row (velocity still counts the transfer once).
10. **Webhook deliveries that fail for good have no alert**; they wait in the log for a manual replay. No webhook secret rotation API, though receivers accept multiple signatures.
11. **The notification address cache is per instance** and simply clears when it reaches 10,000 entries.
12. **Single-instance infrastructure** in the provided Compose and kind manifests.
