# End-to-End Flows

This document walks through every important path a request, an event or a scheduled job takes through Payments, from the first byte at the gateway to the last row in the ledger. Each flow has a sequence diagram, then a step-by-step explanation naming the exact routes, RPCs, tables, events, metrics and error codes involved, with links to the code that implements it. Read [architecture/overview.md](overview.md) first for the map of services; read [reliability.md](reliability.md) for *why* each flow is shaped the way it is.

## Contents

- [Conventions used in the diagrams](#conventions-used-in-the-diagrams)
- **Identity**
  - [a. Register](#a-register)
  - [b. Login](#b-login)
  - [c. Refresh token rotation](#c-refresh-token-rotation)
  - [d. Refresh token reuse detection](#d-refresh-token-reuse-detection)
  - [e. Logout](#e-logout)
- **Wallets and money in**
  - [f. Open a wallet](#f-open-a-wallet)
  - [g. Deposit, with idempotency](#g-deposit-with-idempotency)
- **Transfers (sagas)**
  - [h. Peer-to-peer transfer, happy path](#h-peer-to-peer-transfer-happy-path)
  - [i. Rejected at the hold: insufficient funds](#i-rejected-at-the-hold-insufficient-funds)
  - [j. Rejected at the capture: compensation and reversal](#j-rejected-at-the-capture-compensation-and-reversal)
  - [k. Denied by the risk engine](#k-denied-by-the-risk-engine)
  - [l. Sent to manual review](#l-sent-to-manual-review)
  - [m. Transient failure and retry](#m-transient-failure-and-retry)
  - [n. Orchestrator crash and resume](#n-orchestrator-crash-and-resume)
- **Currency conversion and reporting**
  - [o. FX quote and conversion](#o-fx-quote-and-conversion)
  - [p. Wallet statement (CSV streaming)](#p-wallet-statement-csv-streaming)
  - [q. Trial balance for finance](#q-trial-balance-for-finance)
  - [r. Scheduled reconciliation](#r-scheduled-reconciliation)
- **Events**
  - [s. Outbox relay](#s-outbox-relay)
  - [t. Notification consumer, retries and dead letters](#t-notification-consumer-retries-and-dead-letters)
  - [u. Webhook fan-out and delivery](#u-webhook-fan-out-and-delivery)
- **Runtime**
  - [v. Graceful shutdown](#v-graceful-shutdown)
  - [w. The journey of a distributed trace](#w-the-journey-of-a-distributed-trace)

---

## Conventions used in the diagrams

| Participant | What it is | Code |
|---|---|---|
| Client | A user's app, a merchant backend, k6, `cmd/chaos` | — |
| Gateway | Public edge, port 8080 | [internal/gateway](../../internal/gateway) |
| Auth | Users, passwords, tokens, port 8082 (internal mTLS 9082) | [internal/auth](../../internal/auth) |
| Wallet | Ledger, wallets, holds, FX, reports. REST 8081, gRPC 9081, internal mTLS 9091 | [internal/wallet](../../internal/wallet) |
| Transfer | Transfer sagas, risk, reviews. REST 8083, internal mTLS 9083 | [internal/transfer](../../internal/transfer) |
| Notification | Emails from events, port 8084 | [internal/notification](../../internal/notification) |
| Webhook | Merchant webhooks, port 8085 | [internal/webhook](../../internal/webhook) |
| Redis | Rate limit buckets, idempotency cache, velocity counters | — |
| NATS | JetStream streams `WALLET` and `TRANSFER` | — |
| PG | PostgreSQL; each service has its own database (`auth`, `wallet`, `transfer`, `notification`, `webhook`) | [db/](../../db) |

Every HTTP request passes the same middleware chain inside each service — `Observe` (trace + RED metrics) → `RequestID` → `AccessLog` → `Recover` — see [internal/platform/httpx](../../internal/platform/httpx). The gateway adds `secureHeaders`, `cors` and a 64 KiB body limit, and per route the token check (`Verifier.Require`), a Redis rate limiter and a timeout ([gateway.go](../../internal/gateway/gateway.go)). The diagrams leave this plumbing out unless it matters to the flow.

### The gateway request pipeline

```mermaid
flowchart TD
    IN["Request on :8080"] --> OBS["Observe: new root span, RED histogram"]
    OBS --> RID["RequestID: keep a valid X-Request-ID or make one"]
    RID --> LOG["AccessLog"]
    LOG --> REC["Recover: panic becomes 500 JSON"]
    REC --> SEC["secureHeaders: nosniff, DENY, CSP, no-referrer, HSTS"]
    SEC --> CORS{"CORS preflight?"}
    CORS -- yes --> PRE["204, allow headers only for allowlisted Origin"]
    CORS -- no --> BODY["limitBody 64 KiB"]
    BODY --> MUX{"Route match"}
    MUX -- none --> NF["404 not_found JSON"]
    MUX -- public auth route --> IPL["Rate limit per IP"]
    MUX -- private route --> JWT{"Verifier.Require: valid EdDSA JWT?"}
    JWT -- no --> U401["401 unauthenticated, WWW-Authenticate Bearer"]
    JWT -- yes --> USL["Rate limit per user"]
    IPL --> TO["timeout per route"]
    USL --> TO
    TO --> KIND{"Upstream kind"}
    KIND -- "wallet core routes" --> GRPC["gRPC over mTLS to wallet:9081"]
    KIND -- "auth, transfers, webhooks, fx, statements" --> PROXY["Reverse proxy over HTTP"]
    IPL -. "bucket empty" .-> R429["429 rate_limited, Retry-After"]
    USL -. "bucket empty" .-> R429
```

| Route group | Limiter key | Timeout | Upstream |
|---|---|---|---|
| `POST /v1/auth/register`, `/login`, `/refresh` | `ip:<RemoteAddr>` | 5 s | auth, HTTP proxy |
| `/v1/auth/` (logout, me) | `user:<id>` | 5 s | auth, HTTP proxy |
| `POST /v1/wallets`, `GET /v1/wallets/{id}`, `GET …/balance`, `POST …/deposits` | `user:<id>` | 3 s | wallet, gRPC |
| `GET /v1/wallets/{id}/statement.csv` | `user:<id>` | 1 min | wallet REST, proxy |
| `/v1/fx/` | `user:<id>` | 3 s | wallet REST, proxy |
| `POST /v1/transfers`, `GET /v1/transfers/{id}` | `user:<id>` | 3 s | transfer, proxy |
| `/v1/webhooks/` | `user:<id>` | 3 s | webhook, proxy |

---

## a. Register

```mermaid
sequenceDiagram
    autonumber
    participant C as Client
    participant GW as Gateway
    participant R as Redis
    participant A as Auth
    participant PG as "PG auth"
    C->>GW: POST /v1/auth/register email, password
    GW->>R: token bucket ratelimit:ip:ADDR
    R-->>GW: allowed, remaining
    GW->>A: proxy POST /v1/auth/register with X-Request-ID
    A->>A: validate email and password length 12 to 128
    A->>A: argon2id hash, waits for a hash slot
    A->>PG: INSERT INTO users RETURNING
    alt email already taken
        PG-->>A: 23505 unique_violation
        A-->>GW: 409 conflict
    else created
        PG-->>A: user row
        A-->>GW: 201 id, email, created_at
    end
    GW-->>C: response plus X-RateLimit headers
```

1. `POST /v1/auth/register` is a **public** route: no token, limited per client IP (`GATEWAY_IP_LIMIT`, default 20 per minute) by the Lua token bucket in [ratelimit.lua](../../internal/gateway/ratelimit.lua). The gateway gives the call 5 s (`authTimeout`).
2. The gateway reverse-proxies to the auth service ([proxy.go](../../internal/gateway/proxy.go)), rewriting `X-Forwarded-*` and forwarding `X-Request-ID`.
3. [`Service.Register`](../../internal/auth/service.go) trims the email, requires `mail.ParseAddress` to round-trip it exactly and caps it at 254 characters; the password must be 12–128 runes. All problems are returned at once as `422 invalid_input` with `fields`.
4. [`HashPassword`](../../internal/auth/password.go) runs argon2id (64 MiB, t=3, p=4) once a slot in `hashSlots` (sized to `GOMAXPROCS`) is free, producing a PHC string.
5. `CreateUser` ([users.sql](../../db/auth/queries/users.sql)) inserts into `users`. The `email` column is `citext UNIQUE`, so `Alice@Example.com` and `alice@example.com` collide; a `23505` becomes `409 conflict` (`ErrEmailTaken`).

**Tables touched:** `users`. **Events:** none.

---

## b. Login

```mermaid
sequenceDiagram
    autonumber
    participant C as Client
    participant GW as Gateway
    participant A as Auth
    participant PG as "PG auth"
    C->>GW: POST /v1/auth/login
    GW->>A: proxy, IP rate limited, 5s timeout
    A->>PG: GetUserByEmail
    alt unknown email
        PG-->>A: no rows
        A->>A: VerifyPassword against dummy hash
        A-->>GW: 401 unauthenticated
    else known email
        PG-->>A: user with password_hash
        A->>A: VerifyPassword, constant time compare
        alt wrong password
            A-->>GW: 401 unauthenticated
        else correct
            A->>PG: GetUser, read roles
            A->>A: sign EdDSA JWT, kid, 15 min
            A->>PG: INSERT refresh_tokens new family_id, parent NULL
            A-->>GW: 200 access_token, token_type Bearer, expires_in, refresh_token
        end
    end
    GW-->>C: Cache-Control no-store
```

1. [`Service.Login`](../../internal/auth/service.go) looks the user up by email.
2. **Unknown email:** it still runs `VerifyPassword` against `dummyHash` — a hash of a random password computed in `NewService` — so the response takes as long as a wrong password. Both cases return the same `401 unauthenticated` ("invalid email or password"), so login cannot be used to discover who has an account.
3. **Known email:** argon2id is recomputed with the stored salt and params, and compared with `subtle.ConstantTimeCompare`.
4. On success, `issue` re-reads the user (so roles are always fresh), signs an access token with [`Signer.Issue`](../../internal/auth/tokens.go) — claims `iss=payments-auth`, `aud=payments-api`, `sub=<user id>`, `jti`, `roles`, header `kid` — and stores a new refresh token: 32 random bytes, stored only as its SHA-256 in `refresh_tokens.token_hash`, with a **new `family_id`** and no parent.
5. The response has the shape of an OAuth 2.0 token response and `Cache-Control: no-store` ([http.go](../../internal/auth/http.go)).

**Tables touched:** `users` (read), `refresh_tokens` (insert).

---

## c. Refresh token rotation

```mermaid
sequenceDiagram
    autonumber
    participant C as Client
    participant A as "Auth via Gateway"
    participant PG as "PG auth"
    C->>A: POST /v1/auth/refresh refresh_token R1
    A->>PG: BEGIN
    A->>PG: SELECT refresh_tokens WHERE token_hash = sha256 R1 FOR UPDATE
    PG-->>A: row R1, not rotated, not revoked, not expired
    A->>PG: UPDATE refresh_tokens SET rotated_at = now WHERE id = R1
    A->>PG: GetUser, roles
    A->>PG: INSERT refresh_tokens R2, same family_id, parent_id R1
    A->>PG: COMMIT
    A-->>C: 200 new access token and R2
```

Each refresh token works **once**. [`Service.Refresh`](../../internal/auth/service.go) runs in one transaction:

1. `GetRefreshTokenForUpdate` locks the row, so two concurrent refreshes with the same token take turns: the second sees `rotated_at` set by the first.
2. A revoked or expired token is `401` ("invalid refresh token").
3. Otherwise the token is marked rotated, and a successor is issued **in the same family**, with `parent_id` pointing at the token it replaced.

---

## d. Refresh token reuse detection

```mermaid
sequenceDiagram
    autonumber
    participant T as Thief
    participant U as User
    participant A as Auth
    participant PG as "PG auth"
    Note over U,T: Both hold a copy of R1. The user already rotated R1 into R2.
    T->>A: POST /v1/auth/refresh R1
    A->>PG: SELECT R1 FOR UPDATE
    PG-->>A: rotated_at is set
    A->>PG: UPDATE refresh_tokens SET revoked_at = now WHERE family_id = F
    A->>PG: COMMIT the revocation
    A->>A: log warn refresh token reused, family revoked
    A-->>T: 401 invalid refresh token
    U->>A: POST /v1/auth/refresh R2
    A->>PG: SELECT R2 FOR UPDATE
    PG-->>A: revoked_at is set
    A-->>U: 401, user must log in again
```

If a token that was already rotated comes back, two parties hold copies of it and the service cannot tell which is legitimate. It revokes the **whole family** (`RevokeFamily`), and — unusually — **commits that revocation even though the request fails**, then logs `refresh token reused, family revoked` with `user_id`, `family_id` and the count. Every descendant token stops working; the user logs in again and gets a new family. Access tokens already issued remain valid until they expire (at most `AUTH_ACCESS_TOKEN_TTL`, 15 minutes by default).

---

## e. Logout

```mermaid
sequenceDiagram
    autonumber
    participant C as Client
    participant GW as Gateway
    participant A as Auth
    participant PG as "PG auth"
    C->>GW: POST /v1/auth/logout with Bearer token and refresh_token
    GW->>GW: Verifier.Require, per-user rate limit
    GW->>A: proxy
    A->>PG: UPDATE refresh_tokens SET revoked_at WHERE family_id = family of hash
    A-->>C: 204 No Content
```

`/v1/auth/logout` sits under the gateway's catch-all `"/v1/auth/"` **private** route, so the gateway requires a valid access token. [`Service.Logout`](../../internal/auth/service.go) revokes the family of the presented refresh token (`RevokeFamilyOf`). An unknown token is not an error: the session is over either way. Access tokens already issued keep working until they expire — there is no access-token denylist.

---

## f. Open a wallet

```mermaid
sequenceDiagram
    autonumber
    participant C as Client
    participant GW as Gateway
    participant R as Redis
    participant W as "Wallet gRPC 9081"
    participant PG as "PG wallet"
    C->>GW: POST /v1/wallets currency USD, Bearer token
    GW->>GW: Verifier.Require checks EdDSA JWT with public key
    GW->>R: ratelimit user bucket
    GW->>W: WalletService.CreateWallet over mTLS, authorization metadata forwarded
    W->>W: mtls.Authorize peer must be gateway
    W->>W: authn UnaryInterceptor re-verifies the same JWT
    W->>PG: GetSystemAccount settlement USD
    alt no settlement account
        W-->>GW: InvalidArgument, currency unsupported
    end
    W->>PG: BEGIN
    W->>PG: INSERT accounts kind wallet, normal_balance credit
    W->>PG: INSERT outbox wallet.events.wallet.created.v1 with trace_context
    W->>PG: COMMIT, trigger NOTIFY outbox
    W-->>GW: CreateWalletResponse
    GW-->>C: 201 Location /v1/wallets/ID
```

1. Wallet routes are **translated** by the gateway from REST to gRPC ([gateway/wallet.go](../../internal/gateway/wallet.go)) using a single shared [`walletclient.Client`](../../internal/wallet/walletclient/client.go) over mTLS (client certificate `gateway`, server name `wallet`), round-robin across `dns:///wallet:9081`.
2. `asCaller` forwards the user's own `Authorization` header as gRPC metadata; the wallet **verifies the JWT again** — the gateway is not trusted to vouch for the user.
3. The wallet's gRPC server ([cmd/wallet/main.go](../../cmd/wallet/main.go)) runs interceptors in this order: otelgrpc stats handler → `RequestID` → `Log` → `Recover` → `Errors` → `mtls.Authorize` (only `gateway` may call `WalletService`) → `UnaryInterceptor` (JWT).
4. [`Service.CreateWallet`](../../internal/wallet/service.go) accepts a currency only if a `settlement` system account exists for it (EUR, GBP, JPY, USD are seeded by migration `000002_wallets`).
5. [`Store.CreateAccount`](../../internal/wallet/store.go) inserts the account and, in the **same transaction**, writes `wallet.wallet.created.v1` to the `outbox` via [`enqueue`](../../internal/wallet/events.go). A second wallet in the same currency hits the partial unique index `accounts_wallet_owner_currency_idx` → `ErrAccountExists` → gRPC `AlreadyExists` → gateway `409 conflict`.
6. gRPC errors map back to HTTP through [`fromRPC`](../../internal/gateway/errors.go).

**Tables:** `accounts`, `outbox`. **Event:** `wallet.wallet.created.v1` on subject `wallet.events.wallet.created.v1`.

---

## g. Deposit, with idempotency

```mermaid
sequenceDiagram
    autonumber
    participant C as Client
    participant GW as Gateway
    participant W as Wallet
    participant R as Redis
    participant PG as "PG wallet"
    C->>GW: POST /v1/wallets/ID/deposits amount, currency, Idempotency-Key K
    GW->>W: gRPC Deposit idempotency_key K
    W->>W: key = user scope, K, sha256 of method and deterministic proto
    W->>R: GET idempotency:USER:K
    alt cached completed response
        R-->>W: fingerprint, status, body
        W-->>GW: stored response, header idempotent-replayed true
    else not cached
        W->>PG: INSERT idempotency_keys in_progress ON CONFLICT DO NOTHING
        alt new key
            W->>PG: BEGIN READ COMMITTED
            W->>PG: INSERT transactions and two entries, debit settlement, credit wallet
            W->>PG: INSERT outbox wallet.events.deposit.completed.v1
            W->>PG: UPDATE idempotency_keys completed WHERE status in_progress
            W->>PG: COMMIT, deferred balance trigger runs here
            W->>R: SET response, TTL 1h
            W-->>GW: new response
        else key exists
            W->>PG: SELECT idempotency_keys FOR UPDATE
            alt different fingerprint
                W-->>GW: FailedPrecondition, key reused
            else completed
                W-->>GW: replay stored response
            else in progress, under 1 min
                W-->>GW: Aborted, request in progress
            else in progress for over 1 min
                W->>PG: UPDATE locked_at, take the abandoned key over
            end
        end
    end
    GW-->>C: 201 plus Idempotent-Replayed true on a replay
```

The idempotency engine is [internal/platform/idempotency](../../internal/platform/idempotency) (state machine in [reliability.md](reliability.md#idempotency-engine)).

1. **Fast path.** [`Store.cached`](../../internal/platform/idempotency/cache.go) checks Redis key `idempotency:<scope>:<key>`. A hit whose fingerprint differs is refused as reused; a matching hit replays without touching Postgres. If Redis is down, it logs and falls through to Postgres.
2. **Claim.** [`Store.claim`](../../internal/platform/idempotency/store.go) inserts the key as `in_progress` with `expires_at = now() + 24h`. If another request is inserting the same key at that moment, the primary key `(scope, key)` makes this one wait.
3. **Existing key.** The row is locked `FOR UPDATE` and inspected: different fingerprint → `idempotency_key_reused`; `completed` → replay; `in_progress` with `locked_at` less than a minute ago → `request_in_progress`; older → the original request died, take it over.
4. **Work + completion in one transaction.** `Store.attempt` opens a `READ COMMITTED` transaction, runs the deposit through a `Service` bound to that transaction (`Service.WithTx`), and marks the key `completed` with the exact response bytes **in the same transaction**. Money moves and the key completes together or not at all. The whole attempt is wrapped in `postgres.Retry` for serialization failures and deadlocks.
5. The deposit itself ([ledger.go](../../internal/wallet/ledger.go)) posts debit `settlement` / credit wallet; the deferred constraint triggers in `000001_init_ledger` verify at `COMMIT` that debits equal credits per currency.
6. **Failure.** If the work fails (validation, 404, etc.), `release` deletes the `in_progress` row so the client can correct the request and reuse the key.
7. **Through the gateway.** Error mapping differs slightly from calling the wallet's REST API directly:

| Situation | Wallet REST (`/v1/wallets/{id}/deposits` on 8081) | Through the gateway (gRPC path) |
|---|---|---|
| Missing `Idempotency-Key` | `400 idempotency_key_required` | `422 invalid_input`, `fields.idempotency_key` |
| Same key, different body | `422 idempotency_key_reused` | `422 failed_precondition` |
| Same key, still running | `409 request_in_progress` | `409 request_in_progress` (gRPC `ABORTED`; the client policy retries it up to 3 times first) |
| Replay | `201` + `Idempotent-Replayed: true` | `201` + `Idempotent-Replayed: true` (from gRPC header `idempotent-replayed`) |

**Tables:** `idempotency_keys`, `transactions`, `entries`, `outbox`. **Event:** `wallet.deposit.completed.v1`.

---

## h. Peer-to-peer transfer, happy path

This is the system's central flow: an asynchronous **saga** orchestrated by the transfer service, with money moved by the wallet's `HoldService`, and the outcome fanned out by events.

### h.1 Accepting the transfer

```mermaid
sequenceDiagram
    autonumber
    participant C as Client
    participant GW as Gateway
    participant T as Transfer
    participant PG as "PG transfer"
    participant O as Orchestrator
    C->>GW: POST /v1/transfers from, to, amount, currency, Idempotency-Key
    GW->>GW: Require JWT, user rate limit, 3s timeout
    GW->>T: proxy POST /v1/transfers, traceparent and X-Request-ID
    T->>T: Require JWT again, validate shape
    T->>PG: INSERT transfers state pending ON CONFLICT user_id, idempotency_key DO NOTHING
    alt new
        PG-->>T: row
        T-->>GW: 202 Accepted, Location /v1/transfers/ID
        T->>O: Wake
    else same key used before
        T->>PG: GetTransferByKey
        alt same terms
            T-->>GW: 202 same transfer, Idempotent-Replayed true
        else different terms
            T-->>GW: 422 idempotency_key_reused
        end
    end
    GW-->>C: 202
```

[`Handler.create`](../../internal/transfer/http.go) validates only what it can check alone (UUIDs, `from != to`, `0 < amount <= 100,000,000`, ISO-shaped currency) and requires `Idempotency-Key` (1–255 chars). The row in `transfers` carries the request's trace context (`trace_context`) so later saga steps continue the same trace. The response is `202 Accepted` with the transfer JSON (`state: "pending"`) — nothing has moved yet.

### h.2 Running the saga

```mermaid
sequenceDiagram
    autonumber
    participant O as Orchestrator
    participant PG as "PG transfer"
    participant W as "Wallet HoldService"
    participant R as Redis
    participant WPG as "PG wallet"
    O->>PG: ClaimTransfers due, LIMIT 10 FOR UPDATE SKIP LOCKED, lease 10s, version+1
    Note over O: step hold for state pending
    O->>W: DescribeWallet to, over mTLS as transfer
    O->>PG: PaidBefore user, to
    O->>R: EVALSHA velocity.lua ZADD NX id:amount, returns count and sum
    O->>O: risk engine evaluates 7 rules, decision allow
    O->>PG: INSERT risk_decisions allow, decided_by risk engine
    O->>W: Hold hold_id = transfer id, owner, from, amount
    W->>WPG: lock wallet, check balance, debit wallet, credit holds, INSERT holds
    W-->>O: Hold held
    O->>PG: AdvanceTransfer pending to funds_held WHERE version matches
    O->>PG: INSERT transfer_steps hold succeeded
    Note over O: next step due now
    O->>PG: ClaimTransfers
    O->>W: Capture hold_id, to
    W->>WPG: lock hold, debit holds, credit receiver, settle hold captured
    W->>WPG: INSERT outbox wallet.events.transfer.completed.v1
    W-->>O: Hold captured
    O->>PG: AdvanceTransfer funds_held to completed
    O->>PG: INSERT transfer_steps capture succeeded
    O->>PG: INSERT outbox transfer.events.completed.v1
    O->>O: transfers_finished_total state completed +1
```

1. **Claim.** [`Orchestrator.Run`](../../internal/transfer/saga.go) loops: `RunOnce` claims up to `BatchSize` (10) due transfers with `ClaimTransfers` ([transfers.sql](../../db/transfer/queries/transfers.sql)) — `FOR UPDATE SKIP LOCKED`, setting `next_attempt_at` to now + `Lease` (10 s) and bumping `version`. Any number of orchestrators can run side by side. It wakes immediately on `Wake()` (a new transfer or a review), otherwise polls every second.
2. **Screen** (only in `pending`). [`RiskScreener.Screen`](../../internal/transfer/screen.go):
   - converts the amount to US cents (rounded **up**) with the FX provider for non-USD,
   - calls `HoldService.DescribeWallet` for the receiver (frozen? age?) — an unknown wallet becomes a `wallet_not_found` rejection,
   - asks `PaidBefore` (index `transfers_paid_idx`),
   - records the transfer in the Redis sliding window `risk:velocity:<user>` via [velocity.lua](../../internal/transfer/risk/velocity.lua) (`ZADD NX`, so a retried step counts once),
   - runs the rules in [rules.go](../../internal/transfer/risk/rules.go) and records the assessment in `risk_decisions`; metric `risk_decisions_total{decision}`.
3. **Hold.** `HoldService.Hold` with `hold_id = transfer id` ([wallet.go](../../internal/transfer/wallet.go)). The wallet ([holds.go](../../internal/wallet/holds.go)) locks the sender's account row, re-checks the balance, posts debit wallet / credit `holds` system account and inserts a `holds` row. Calling it again with the same ID and terms is a no-op.
4. **Advance.** [`Store.Advance`](../../internal/transfer/store.go) updates state with an optimistic check (`WHERE id AND state AND version`), appends `transfer_steps`, and — if the new state has one — writes an outbox event, all in one transaction.
5. **Capture.** `HoldService.Capture` pays the hold into the receiver: debit `holds`, credit receiver, `holds.status = captured`, and emits `wallet.transfer.completed.v1` in the wallet's outbox.
6. **Complete.** The transfer becomes `completed` and `transfer.completed.v1` is written to the transfer service's outbox.

#### Risk decision, as a flowchart

```mermaid
flowchart TD
    S["Signals: amount in US cents, Recent count and sum, RecentUnknown, ReceiverFrozen, ReceiverAge, PaidBefore"] --> R1{"receiver_frozen?"}
    R1 -- yes --> D1["ask Deny"]
    R1 --> R2{"Recent.Count over MaxCount 5?"}
    R2 -- yes --> D2["ask Deny"]
    R2 --> R3{"Recent.Amount over MaxAmount 200000?"}
    R3 -- yes --> V3["ask Review"]
    R3 --> R4{"RecentUnknown, Redis down?"}
    R4 -- yes --> V4["ask Review"]
    R4 --> R5{"Amount at least ReviewAbove 100000?"}
    R5 -- yes --> V5["ask Review"]
    R5 --> R6{"ReceiverAge under 24h and Amount over 25000?"}
    R6 -- yes --> V6["ask Review"]
    R6 --> R7{"not PaidBefore and Amount over 25000?"}
    R7 -- yes --> V7["ask Review"]
    R7 --> MAX["Decision = strongest asked, Allow if none. Reasons = every rule that asked"]
```

Every rule runs, even after a deny, so the `reasons` array in `risk_decisions` is a complete record. Rules never do I/O — the signals are gathered first — which keeps them trivially testable ([risk_test.go](../../internal/transfer/risk/risk_test.go)).

#### Worked example: Alice pays Bob $15.00

Starting balances: Alice 5,000 (USD cents), Bob 0. Transfer `T` of 1,500.

| Step | Ledger transaction (`transactions.description`) | Debit | Credit | Alice | Bob | `holds` USD |
|---|---|---|---|---|---|---|
| deposit (earlier) | `deposit` | `settlement` USD 5,000 | Alice 5,000 | 5,000 | 0 | 0 |
| hold | `hold` | Alice 1,500 | `holds` USD 1,500 | 3,500 | 0 | 1,500 |
| capture | `hold captured` | `holds` USD 1,500 | Bob 1,500 | 3,500 | 1,500 | 0 |

Rows written along the way:

| Database | Table | Rows |
|---|---|---|
| transfer | `transfers` | 1 (state `pending` → `funds_held` → `completed`, `version` bumped on every claim and advance) |
| transfer | `risk_decisions` | 1 per screening (`allow`, `decided_by = risk engine`) |
| transfer | `transfer_steps` | `hold succeeded`, `capture succeeded` |
| transfer | `outbox` | `transfer.events.completed.v1` |
| wallet | `transactions` / `entries` | 2 transactions, 4 entries |
| wallet | `holds` | 1 (`held` → `captured`, `settled_to = Bob`) |
| wallet | `outbox` | `wallet.events.transfer.completed.v1` |
| notification | `notifications` | 2 (one per event ID: sender email, receiver email) |
| webhook | `webhook_deliveries` | 1 per Alice's endpoint subscribed to `transfer.completed.v1` |

### h.3 Fan-out and the client's view

```mermaid
sequenceDiagram
    autonumber
    participant RW as "Relay in wallet"
    participant RT as "Relay in transfer"
    participant N as NATS
    participant NS as Notification
    participant WH as Webhook
    participant M as "Merchant server"
    participant C as Client
    RT->>N: publish transfer.events.completed.v1, Nats-Msg-Id = event id
    RW->>N: publish wallet.events.transfer.completed.v1
    N->>NS: deliver to durable notification on TRANSFER
    NS->>NS: email the sender, You sent 15.00 USD
    N->>NS: deliver to durable notification on WALLET
    NS->>NS: email the receiver, You received 15.00 USD
    N->>WH: deliver to durable webhook on TRANSFER
    WH->>WH: INSERT webhook_deliveries per matching endpoint
    WH->>M: POST signed payload, Webhook-Id, Webhook-Timestamp, Webhook-Signature
    M-->>WH: 2xx
```

- Both relays ([relay.go](../../internal/platform/outbox/relay.go)) publish with `Nats-Msg-Id` = event ID.
- The notification service has one durable consumer named `notification` on each stream: `transfer.events.>` on `TRANSFER` (emails the **sender**, keyed by `UserID`), and `wallet.events.transfer.completed.v1` on `WALLET` (emails the **receiver**, keyed by `To.OwnerID`). See [message.go](../../internal/notification/message.go).
- The webhook service's durable `webhook` consumer turns each transfer event into one delivery per subscribed endpoint (flow [u](#u-webhook-fan-out-and-delivery)).
- The client follows the transfer with `GET /v1/transfers/{id}` (the `Location` header), which returns the transfer row; another user's transfer is reported as `404`. Typical state progression seen while polling: `pending` → `funds_held` → `completed`.

```mermaid
sequenceDiagram
    participant C as Client
    participant GW as Gateway
    participant T as Transfer
    C->>GW: GET /v1/transfers/ID
    GW->>T: proxy
    T-->>C: 200 state completed
```

---

## i. Rejected at the hold: insufficient funds

```mermaid
sequenceDiagram
    autonumber
    participant O as Orchestrator
    participant W as "Wallet HoldService"
    participant PG as "PG transfer"
    O->>W: Hold
    W-->>O: FailedPrecondition, ErrorInfo reason insufficient_funds
    O->>O: rejection maps to Rejection insufficient_funds
    O->>PG: AdvanceTransfer pending to failed, failure_reason insufficient_funds
    O->>PG: INSERT transfer_steps hold rejected insufficient_funds
    O->>PG: INSERT outbox transfer.events.failed.v1
```

The wallet signals final business refusals as gRPC `FAILED_PRECONDITION` with an `ErrorInfo` reason ([grpcx/errors.go](../../internal/platform/grpcx/errors.go)). [`rejection()`](../../internal/transfer/wallet.go) turns them into a `*Rejection`:

| gRPC answer | Rejection reason |
|---|---|
| `FAILED_PRECONDITION` + `ErrorInfo` | the reason, e.g. `insufficient_funds`, `wallet_frozen`, `currency_mismatch`, `hold_settled` |
| `FAILED_PRECONDITION` without details | `failed_precondition` |
| `NOT_FOUND` | `wallet_not_found` |
| `INVALID_ARGUMENT` | `invalid_request` (e.g. amount currency differs from the sender wallet's) |
| anything else | not a rejection: **retry** (flow [m](#m-transient-failure-and-retry)) |

A rejection in `pending` leads to `failed` — nothing moved, so there is nothing to compensate. The sender gets "Your transfer of … didn't go through. Reason: insufficient_funds. Nothing left your wallet."

---

## j. Rejected at the capture: compensation and reversal

```mermaid
sequenceDiagram
    autonumber
    participant O as Orchestrator
    participant W as "Wallet HoldService"
    participant PG as "PG transfer"
    Note over O: state funds_held, money sits in the holds account
    O->>W: Capture to a EUR wallet
    W-->>O: FailedPrecondition currency_mismatch
    O->>PG: AdvanceTransfer funds_held to compensating, failure_reason currency_mismatch
    O->>PG: INSERT transfer_steps capture rejected
    O->>W: Release hold
    W-->>O: Hold released, money back in the sender wallet
    O->>PG: AdvanceTransfer compensating to reversed
    O->>PG: INSERT transfer_steps release succeeded
    O->>PG: INSERT outbox transfer.events.failed.v1 state reversed
```

`Capture` refuses when the receiving wallet's currency differs from the hold's (`currency_mismatch`), the receiver is frozen (`wallet_frozen`), or it does not exist (`wallet_not_found`). Because the hold already took the money, the saga **compensates**: state `compensating`, then `HoldService.Release` posts debit `holds` / credit the original wallet. A release always works — even into a frozen wallet — and the `release` step has **no rejection target**, so any error on it is retried until it succeeds. The final state is `reversed`, published as `transfer.failed.v1` with `state: "reversed"`. `cmd/chaos` deliberately sends 1 in 50 transfers to a EUR wallet to exercise exactly this path.

Ledger view of a $15.00 reversal:

| Step | Transaction | Debit | Credit | Sender | `holds` USD |
|---|---|---|---|---|---|
| hold | `hold` | sender 1,500 | `holds` 1,500 | −1,500 | +1,500 |
| capture refused | — (nothing posted) | | | | |
| release | `hold released` | `holds` 1,500 | sender 1,500 | ±0 | 0 |

The ledger is append-only, so the reversal is visible as two transactions that cancel out; `holds.status = released` and `holds.settled_to = sender`. The chaos harness's "ledger agrees with every saga" check relies on exactly this: completed ⇒ `captured` to the receiver, reversed ⇒ `released` to the sender, failed ⇒ no hold at all.

### Hold lifecycle in the wallet

```mermaid
stateDiagram-v2
    [*] --> held: Hold, debit wallet, credit holds
    held --> captured: Capture, debit holds, credit receiver, wallet transfer.completed event
    held --> released: Release, debit holds, credit original wallet
    captured --> captured: Capture again to the same wallet, no-op
    released --> released: Release again, no-op
    captured --> captured: Release, refused hold_settled
    released --> released: Capture, refused hold_settled
```

The `holds` table's `CHECK ((status = 'held') = (settle_tx_id IS NULL))` makes it impossible to record a settled hold without its settling transaction.

---

## k. Denied by the risk engine

```mermaid
sequenceDiagram
    autonumber
    participant O as Orchestrator
    participant R as Redis
    participant PG as "PG transfer"
    O->>R: velocity, count now 6 in 10 minutes
    O->>O: rules, velocity_count asks Deny
    O->>PG: INSERT risk_decisions deny, reasons velocity_count
    O->>PG: AdvanceTransfer pending to failed, risk_declined
    O->>PG: INSERT outbox transfer.events.failed.v1
```

Two rules deny outright: `receiver_frozen` and `velocity_count` (more than `TRANSFER_RISK_MAX_COUNT`, default 5, transfers in `TRANSFER_RISK_COUNT_WINDOW`, 10 min). The engine still evaluates **every** rule, so `reasons` lists everything that was wrong. A deny is returned from `screen` as `Rejection{Reason: "risk_declined"}`; no hold is placed.

---

## l. Sent to manual review

### l.1 Into review

```mermaid
sequenceDiagram
    autonumber
    participant O as Orchestrator
    participant W as "Wallet HoldService"
    participant PG as "PG transfer"
    O->>O: rules, large_amount asks Review
    O->>PG: INSERT risk_decisions review, reasons large_amount
    O->>W: Hold, the money is set aside anyway
    O->>PG: AdvanceTransfer pending to in_review, next_attempt_at now + 24h
    O->>PG: INSERT outbox transfer.events.review_required.v1
```

Review rules: `velocity_amount` (> `TRANSFER_RISK_MAX_AMOUNT` $2,000 per 24 h), `velocity_unknown` (Redis did not answer), `large_amount` (≥ `TRANSFER_RISK_REVIEW_ABOVE` $1,000), `new_wallet` (receiver younger than 24 h and > $250), `new_recipient` (never paid this wallet and > $250). A review **holds the money** and parks the transfer in `in_review`, due again only when `TRANSFER_REVIEW_TIMEOUT` (24 h) elapses. The user gets "Your transfer … is being reviewed".

### l.2 Approve or reject

```mermaid
sequenceDiagram
    autonumber
    participant Ops as "Ops tool, cert ops"
    participant T as "Transfer internal 9083"
    participant PG as "PG transfer"
    participant O as Orchestrator
    Ops->>T: POST /internal/transfers/ID/approve note, Bearer reviewer JWT, mTLS
    T->>T: mtls.Allow ops, Verifier.Require, RequireRole reviewer
    T->>PG: GetTransfer
    T->>PG: BEGIN
    T->>PG: AdvanceTransfer in_review to funds_held WHERE version
    T->>PG: INSERT transfer_steps review succeeded, note
    T->>PG: INSERT risk_decisions approve, decided_by reviewer id
    T->>PG: INSERT audit_log transfer.approve, client ops, request_id, trace_id
    T->>PG: COMMIT
    T->>O: Wake
    T-->>Ops: 200 transfer funds_held
    O->>O: capture as in the happy path
```

- The review API is only on the transfer service's internal mTLS listener and only for the `ops` certificate, **and** for a signed-in user whose token carries the `reviewer` role ([cmd/transfer/main.go](../../cmd/transfer/main.go)). The gateway never routes `/internal/` — calling it through port 8080 returns `404`.
- The reviewer's identity comes from the token, never from the request body. `note` is mandatory.
- [`Store.Review`](../../internal/transfer/store.go) records the verdict in `risk_decisions`, the history in `transfer_steps` and an [`audit.Record`](../../internal/platform/audit/audit.go) row in `audit_log`, all in the transaction that moves the state. If someone (or the timeout) decided first, the optimistic check fails and the API answers `409 conflict` ("transfer is not in review").
- **Reject** sets `failure_reason = review_rejected` and moves to `compensating`; the orchestrator then releases the hold → `reversed`.

### l.3 Review timeout

```mermaid
sequenceDiagram
    participant O as Orchestrator
    participant PG as "PG transfer"
    participant W as "Wallet HoldService"
    Note over O,PG: 24h later the in_review transfer is due
    O->>PG: ClaimTransfers includes in_review
    O->>O: step review, timedOut returns Rejection review_timed_out
    O->>PG: in_review to compensating
    O->>W: Release
    O->>PG: compensating to reversed
```

Nobody's money stays held forever: the `review` saga step is [`timedOut`](../../internal/transfer/saga.go), which only runs once the review deadline has passed, and always rejects.

---

## m. Transient failure and retry

```mermaid
sequenceDiagram
    autonumber
    participant O as Orchestrator
    participant W as Wallet
    participant PG as "PG transfer"
    O->>W: Hold
    W--xO: UNAVAILABLE after the client's own 3 tries
    O->>O: backoff attempt 0, about 0.5s to 1s
    O->>PG: RetryTransfer attempts+1, next_attempt_at, WHERE version
    O->>PG: INSERT transfer_steps hold failed, error text
    O->>O: transfer_step_retries_total step hold +1
    Note over O: later, when due
    O->>W: Hold, same hold_id
    W-->>O: Hold held
    O->>PG: pending to funds_held, attempts reset to 0
```

Any error that is not a `Rejection` — a timeout, `UNAVAILABLE`, a Postgres blip — is retried. A timeout does not mean the call failed; because every step is idempotent (the hold ID is the transfer ID), the retry is the same call. The delay is `min(Backoff << attempts, 1m)` with half jitter (see [reliability.md](reliability.md#saga-orchestration)). Every try is appended to `transfer_steps`, so `chaos/saga.sql` can print the full history of the most-retried transfer.

---

## n. Orchestrator crash and resume

```mermaid
sequenceDiagram
    autonumber
    participant O1 as "Orchestrator 1"
    participant O2 as "Orchestrator 2"
    participant PG as "PG transfer"
    participant W as Wallet
    O1->>PG: Claim T, version 3 to 4, next_attempt_at now + 10s
    O1->>W: Hold T
    Note over O1: process dies before AdvanceTransfer
    Note over PG: T is still pending, due again after the lease
    O2->>PG: Claim T, version 4 to 5
    O2->>W: Hold T again, wallet sees the hold exists with same terms, no-op
    O2->>PG: AdvanceTransfer pending to funds_held WHERE version 5
```

The transfer row *is* the saga's state; there is nothing in memory to lose. A claim is a 10-second lease. If the worker dies, the lease expires and any replica claims it. If the first worker was merely slow and later tries to advance, its `version` is stale: `AdvanceTransfer` matches no row, `ErrStale` is returned and logged as "transfer moved on without us". Covered by `TestSagaResumesAfterCrash` in [saga_test.go](../../internal/transfer/saga_test.go).

---

## o. FX quote and conversion

```mermaid
sequenceDiagram
    autonumber
    participant C as Client
    participant GW as Gateway
    participant W as "Wallet REST 8081"
    participant PG as "PG wallet"
    C->>GW: POST /v1/fx/quotes from USD, to EUR, sell_amount 10000
    GW->>W: proxy, Require JWT, user rate limit
    W->>W: rate USD/EUR 0.9215, buy rounds down, fee 50 bps rounds up
    W->>PG: INSERT fx_quotes, expires_at now + 30s by DB clock
    W-->>C: 201 id, sell, buy, fee, rate, expires_at
    C->>GW: POST /v1/fx/conversions quote_id, Idempotency-Key
    GW->>W: proxy
    W->>PG: idempotency claim
    W->>PG: BEGIN, SELECT fx_quotes FOR UPDATE, expired flag
    alt already used
        W-->>C: 422 quote_used
    else expired
        W-->>C: 422 quote_expired
    else ok
        W->>PG: lock both own wallets in UUID order, check sell + fee
        W->>PG: INSERT 4 or 6 entries, each currency balances
        W->>PG: UPDATE fx_quotes SET transaction_id
        W->>PG: INSERT outbox wallet.events.conversion.completed.v1
        W->>PG: complete idempotency key, COMMIT
        W-->>C: 201 quote with transaction_id
    end
```

- Quotes and conversions are proxied by the gateway to the wallet's **REST** API (`/v1/fx/`), not translated to gRPC.
- [`Service.Quote`](../../internal/wallet/fx.go) accepts exactly one of `sell_amount` / `buy_amount`. Selling uses `fx.Convert(..., fx.Down)`; buying uses `fx.Cost` (rounds up). The fee is `ceil(sell × WALLET_FX_FEE_BPS / 10000)`, charged on top of the sell amount. Rates are exact decimals (`fx.Rate`, ten-billionths) — never floats ([internal/fx](../../internal/fx)).
- The quote's TTL (`WALLET_FX_QUOTE_TTL`, 30 s) is measured by the **database** clock — the same clock `LockQuote` uses to compute `expired`.
- [`Store.Convert`](../../internal/wallet/fx.go) postings: customer's sell wallet → `fx` (sell currency); `fx` (buy currency) → customer's buy wallet; plus fee: sell wallet → `fx_fees`. Each currency balances on its own, which is exactly what the deferred trigger checks (and what `TestTwoEntryConversionIsUnbalanced` proves).
- **Races.** Two conversions of the same quote with *different* keys serialize on `FOR UPDATE`; the second sees `transaction_id` set and gets `quote_used`. `fx_quotes.transaction_id UNIQUE` backs this up. Two with the *same* key go through idempotency: one runs, the other replays or gets `409 request_in_progress`. [api/fx.http](../../api/fx.http) uses the quote ID as the idempotency key.
- Missing wallet in either currency → `422 wallet_required`; frozen → `wallet_frozen`; not enough to cover sell + fee → `insufficient_funds`.

#### Worked example: sell $100.00 for euros

Dev rate `USD/EUR = 0.9215` ([devrates.json](../../internal/fx/devrates.json)), fee 50 bps.

| Quantity | Formula | Value |
|---|---|---|
| `sell_amount` | given | 10,000 USD cents |
| `buy_amount` | `10,000 × 0.9215`, rounded down | 9,215 EUR cents |
| `fee` | `(10,000 × 50 + 9,999) / 10,000`, integer | 50 USD cents |
| debited from the USD wallet | sell + fee | 10,050 USD cents |

The six postings of the `fx conversion` transaction:

| Account | Direction | Amount | Currency |
|---|---|---|---|
| Alice USD wallet | debit | 10,000 | USD |
| `fx` USD | credit | 10,000 | USD |
| `fx` EUR | debit | 9,215 | EUR |
| Alice EUR wallet | credit | 9,215 | EUR |
| Alice USD wallet | debit | 50 | USD |
| `fx_fees` USD | credit | 50 | USD |

USD: debits 10,050 = credits 10,050. EUR: 9,215 = 9,215. The `fx` accounts' balances are the house's position in each currency; `fx_fees` is revenue.

Buying an exact amount works backwards: `buy_amount = 5,000` EUR cents costs `fx.Cost(5000) = 5,426` USD cents (rounded up to the smallest amount that converts to at least 5,000), plus a fee of 28 cents (27.13 rounded up) — the case checked in [fx_test.go](../../internal/fx/fx_test.go).

#### Quote lifecycle

```mermaid
stateDiagram-v2
    [*] --> open: POST /v1/fx/quotes
    open --> used: conversion commits, transaction_id set
    open --> expired: expires_at passes, by DB clock
    used --> used: another conversion, 422 quote_used
    expired --> expired: conversion attempt, 422 quote_expired
    used --> [*]
    expired --> [*]
```

There is no explicit `status` column: "used" is `transaction_id IS NOT NULL` and "expired" is computed as `expires_at <= now()` inside `LockQuote`.

---

## p. Wallet statement (CSV streaming)

```mermaid
sequenceDiagram
    autonumber
    participant C as Client
    participant GW as Gateway
    participant W as "Wallet REST 8081"
    participant RP as "Reports pool"
    C->>GW: GET /v1/wallets/ID/statement.csv?from=2026-11-01&to=2026-11-30
    GW->>W: proxy, 1 minute route timeout
    W->>W: period check, to on or after from, at most a year
    W->>W: Service.Wallet ownership check
    W->>RP: BEGIN REPEATABLE READ READ ONLY
    W->>RP: BalanceBefore from, opening balance
    W-->>C: 200 headers, text/csv, attachment, no-store
    loop 500 entries a page
        W->>RP: StatementPage after created_at, id
        W-->>C: CSV rows, running balance
    end
    W->>RP: ROLLBACK
```

- Served from the wallet's REST API (proxied, not gRPC) because it is a file, not a message.
- [`Store.Statement`](../../internal/wallet/report.go) is an iterator over keyset pages (500 rows) in one snapshot transaction on the **reports pool** (`WALLET_DB_REPORT_CONNS`, default 2): memory stays flat, balances add up, and a month-end rush cannot starve payments of connections. The covering index `entries_account_id_created_at_idx (account_id, created_at, id) INCLUDE (direction, amount)` serves both queries.
- Columns: `date, description, amount, balance, currency, transaction_id`; amounts formatted with the currency's own minor units (`fx.Format`); descriptions beginning with `= + - @ \t \r` are prefixed with `'` to defeat CSV formula injection.
- Once streaming has begun, an error panics with `http.ErrAbortHandler`: the client sees a broken download, never a short file that looks complete.

---

## q. Trial balance for finance

```mermaid
sequenceDiagram
    autonumber
    participant F as "Finance tool, cert ops"
    participant W as "Wallet internal 9091"
    participant RP as "Reports pool"
    F->>W: GET /internal/trial-balance.csv?date=2026-11-30 over mTLS
    W->>W: mtls.Allow ops
    W->>RP: TrialBalance before 2026-12-01
    RP-->>W: per currency, per account, and a ROLLUP total
    W-->>F: CSV currency, account, debits, credits, balance
```

Customer wallets are summed into one line, `customer wallets`; system accounts (`settlement`, `holds`, `fx`, `fx_fees`) appear by name; each currency's `total` row must have a balance of zero. [loadtest/month-end.sh](../../loadtest/month-end.sh) hammers this endpoint eight-wide for a minute to demonstrate the reports bulkhead.

---

## r. Scheduled reconciliation

```mermaid
sequenceDiagram
    autonumber
    participant W1 as "Wallet replica 1"
    participant W2 as "Wallet replica 2"
    participant PG as "PG wallet"
    W1->>PG: dedicated connection, pg_advisory_lock hashtext wallet-jobs
    PG-->>W1: granted, jobs_leader = 1
    W2->>PG: pg_advisory_lock, blocks
    loop every 5s
        W1->>PG: ping the session
    end
    Note over W1: slot due, Every 24h At 2h is 02:00 UTC
    W1->>PG: INSERT job_runs reconcile, slot ON CONFLICT DO NOTHING RETURNING id
    W1->>PG: BEGIN REPEATABLE READ READ ONLY on reports pool
    W1->>PG: 5 invariant queries
    W1->>PG: UPDATE job_runs status, summary checks and discrepancies
    Note over W1: replica 1 dies, its session ends
    PG-->>W2: lock granted, replica 2 leads
```

- [`Elector`](../../internal/platform/jobs/leader.go) holds a Postgres advisory lock on a connection of its own (not from the pool), pings it every 5 s, and steps down cleanly on shutdown.
- [`Runner`](../../internal/platform/jobs/jobs.go) computes the same slots on every replica (`Job.Next`). The `UNIQUE (job, slot)` constraint on `job_runs` guarantees a slot runs at most once, even if two replicas wrongly believe they lead. A run's deadline is the next slot.
- [`Store.Reconcile`](../../internal/wallet/reconcile.go) checks: `trial_balance`, `unbalanced_transaction`, `overdrawn_wallet`, `holds_account` (equals the sum of open holds), `outbox_lag` (> 5 min). Each discrepancy is logged at error level; the gauge `reconciliation_discrepancies` is read from the latest succeeded run at every scrape. `make reconciliation` prints the last findings.
- Schedule: `WALLET_RECONCILE_EVERY` (24h) and `WALLET_RECONCILE_AT` (2h); Compose sets 15 s for demos.

---

## s. Outbox relay

```mermaid
sequenceDiagram
    autonumber
    participant S as "Service tx"
    participant PG as Postgres
    participant L as "Relay listener"
    participant R as Relay
    participant N as NATS
    S->>PG: INSERT outbox in the business transaction
    S->>PG: COMMIT
    PG-->>L: NOTIFY outbox, sent at commit only
    L->>R: wake
    R->>PG: BEGIN, SELECT unpublished ORDER BY seq LIMIT 100 FOR UPDATE SKIP LOCKED
    loop each row in order
        R->>N: PublishMsg subject, payload, traceparent header, Nats-Msg-Id event_id
        N-->>R: ack, or duplicate dropped
    end
    R->>PG: UPDATE outbox SET published_at WHERE seq = ANY published
    R->>PG: COMMIT
```

[`Relay`](../../internal/platform/outbox/relay.go) runs in the wallet and transfer services. A statement-level trigger (`outbox_notify`) issues `pg_notify('outbox', '')` — transactional, so it fires only on commit. The listener uses a hijacked pool connection; if it fails, the relay keeps polling and reconnects after 5 s. On a publish failure the batch stops so no event overtakes an earlier one; what did publish is still marked. A crash between publish and mark re-publishes, and JetStream's 10-minute `Duplicates` window drops the copy. Metrics: `outbox_pending_events`, `outbox_lag_seconds`.

---

## t. Notification consumer, retries and dead letters

```mermaid
sequenceDiagram
    autonumber
    participant N as NATS
    participant NS as Notification
    participant A as "Auth internal 9082"
    participant PG as "PG notification"
    participant SM as "SMTP, Mailpit"
    N->>NS: message, delivery n
    NS->>NS: decode event, compose message
    NS->>A: GET /internal/users/ID over mTLS as notification, cached 1 min
    NS->>PG: BEGIN, INSERT notifications event_id ON CONFLICT DO NOTHING
    alt row existed
        NS->>PG: COMMIT, already sent, skip
        NS->>N: Ack
    else new
        NS->>SM: send, Message-ID is the event id
        alt sent
            NS->>PG: COMMIT
            NS->>N: Ack
        else transient error and n below 5
            NS->>PG: ROLLBACK
            NS->>N: NakWithDelay backoff
        else permanent error, or n reached 5
            NS->>PG: INSERT dead_letters stream, seq, payload, error
            NS->>N: Term
        end
    end
```

- Consumer config ([consume.go](../../internal/notification/consume.go)): durable `notification`, `DeliverNew`, explicit acks, `AckWait` 30 s, `MaxDeliver` 5, `MaxAckPending` 100. Each message gets 15 s.
- Permanent errors (`PermanentError`): undecodable event, missing event ID, user `404` from auth, SMTP `5xx`. Anything else is retried with `NakWithDelay(min(1s << (n-1), 1m))` plus half jitter.
- Dead letters go to `dead_letters` and increment `notification_dead_letters_total`. Operators list them with `make dead-letters` and resend with `make replay-dead-letters` (the binary's `-replay-dead-letters` flag), which runs them through the same idempotent `process` and stamps `replayed_at`.
- Events other than the four handled types are acked and ignored.

### Which event becomes which email

| Event type | Stream | Recipient | Subject line | Body |
|---|---|---|---|---|
| `transfer.completed.v1` | `TRANSFER` | sender (`UserID`) | `You sent 15.00 USD` | `Your transfer went through. Transfer ID: …` |
| `transfer.review_required.v1` | `TRANSFER` | sender | `Your transfer of 15.00 USD is being reviewed` | money is set aside while we check it |
| `transfer.failed.v1` | `TRANSFER` | sender | `Your transfer of 15.00 USD didn't go through` | `Reason: <failure_reason>. Nothing left your wallet.` |
| `wallet.transfer.completed.v1` | `WALLET` | receiver (`To.OwnerID`) | `You received 15.00 USD` | `It's in your wallet, ready to spend.` |
| anything else (`wallet.created`, `deposit.completed`, `conversion.completed`) | — | nobody | — | acked, ignored |

Amounts are formatted by `money()` in [message.go](../../internal/notification/message.go) (two decimals, except JPY). Emails go from `no-reply@payments.example` with `Message-ID: <event-id@payments.example>`, so a mail system can drop a duplicate.

### Message outcome decision

```mermaid
flowchart TD
    M["Message delivery n"] --> P{"process error?"}
    P -- none --> ACK["Ack"]
    P -- "PermanentError" --> DL["INSERT dead_letters"]
    P -- "other error" --> N{"n below MaxAttempts 5?"}
    N -- yes --> NAK["NakWithDelay min of 1s times 2 to the n-1 and 1m, half jitter"]
    N -- no --> DL
    DL --> OK{"insert ok?"}
    OK -- yes --> TERM["Term, notification_dead_letters_total +1"]
    OK -- no --> NAK2["Nak, let the server redeliver if it still will"]
```

---

## u. Webhook fan-out and delivery

```mermaid
sequenceDiagram
    autonumber
    participant N as NATS
    participant F as FanOut
    participant PG as "PG webhook"
    participant Wk as Worker
    participant M as "Merchant receiver"
    N->>F: transfer event
    F->>PG: INSERT webhook_deliveries per endpoint wanting this type ON CONFLICT endpoint_id, event_id DO NOTHING
    F->>Wk: Wake, if rows were inserted
    F->>N: Ack
    Wk->>PG: ClaimDue LIMIT 20 FOR UPDATE SKIP LOCKED, lease 1 min
    par each delivery
        Wk->>M: POST payload, Webhook-Id event id, Webhook-Timestamp, Webhook-Signature v1
        alt 2xx
            Wk->>PG: RecordAttempt succeeded
        else error or non-2xx
            Wk->>PG: RecordAttempt pending, retry in schedule step plus up to 10 percent
        end
    end
    Note over Wk,PG: after the 7th retry fails, state failed
```

- [`FanOut`](../../internal/webhook/fanout.go) wraps each event in a stable envelope `{id, type, created_at, data}`. Undecodable events are `Term`ed; database errors are `NakWithDelay(5s)`.
- [`Worker`](../../internal/webhook/worker.go) sends up to 20 at once, wakes on demand or every second, and records status code, error and latency. Retry schedule `5s, 5m, 30m, 2h, 5h, 10h, 10h` (overridable with `WEBHOOK_RETRY_SCHEDULE`), about 27.6 hours in total. Metric `webhook_attempts_total{state}`.
- Signing ([signature.go](../../internal/webhook/signature/signature.go)) follows Standard Webhooks: HMAC-SHA256 of `id.timestamp.body` with the endpoint's `whsec_` secret. The ID is the event ID on every retry and replay, so receivers can dedupe; [cmd/webhook-receiver](../../cmd/webhook-receiver/main.go) shows how.
### Delivery state machine and retry timeline

```mermaid
stateDiagram-v2
    [*] --> pending: fan-out INSERT, due now
    pending --> pending: claimed, lease 1 min
    pending --> succeeded: receiver answered 2xx
    pending --> pending: failure, attempts below 8, due after schedule step
    pending --> failed: 8th attempt failed
    succeeded --> pending: user replay
    failed --> pending: user replay
```

| Attempt | Waits before it (plus up to 10 % jitter) | Cumulative |
|---|---|---|
| 1 | — (immediately) | 0 |
| 2 | 5 s | 5 s |
| 3 | 5 min | ~5 min |
| 4 | 30 min | ~35 min |
| 5 | 2 h | ~2 h 35 min |
| 6 | 5 h | ~7 h 35 min |
| 7 | 10 h | ~17 h 35 min |
| 8 | 10 h | ~27 h 35 min |
| after 8 | state `failed`, no more tries | |

A delivery that crashed mid-send (worker died before `RecordAttempt`) is retried when its 1-minute claim lease runs out — the receiver may therefore see an extra delivery, always with the same `Webhook-Id`.

### What the receiver sees

```http
POST /webhooks HTTP/1.1
Content-Type: application/json
User-Agent: payments-webhooks/1
Webhook-Id: 0195f1c2-7d3e-7a10-9c4b-2f6e8d1a0b37
Webhook-Timestamp: 1764979200
Webhook-Signature: v1,<base64 HMAC-SHA256 of "id.timestamp.body">

{"id":"0195f1c2-…","type":"transfer.completed.v1","created_at":"2026-12-06T00:00:00Z","data":{"id":"…","user_id":"…","from_wallet_id":"…","to_wallet_id":"…","amount":1500,"currency":"USD","state":"completed"}}
```

The receiver must verify the signature on the raw body first, reject timestamps more than 5 minutes from its own clock (`signature.Tolerance`), dedupe on `Webhook-Id`, and answer 2xx quickly — the client's whole-request timeout is 10 s.

- Users inspect deliveries with `GET /v1/webhooks/deliveries?endpoint=ID` (latest 50) and resend with `POST /v1/webhooks/deliveries/{id}/replay`, which resets the delivery to `pending`, attempts 0, due now → `202`.

```mermaid
sequenceDiagram
    participant U as User
    participant WH as Webhook API
    participant PG as "PG webhook"
    participant Wk as Worker
    U->>WH: POST /v1/webhooks/deliveries/ID/replay
    WH->>PG: UPDATE state pending, attempts 0, due now, scoped to user
    WH->>Wk: Wake
    WH-->>U: 202 id, state pending
```

---

## v. Graceful shutdown

```mermaid
sequenceDiagram
    autonumber
    participant K as "Kubernetes or Compose"
    participant S as Service
    participant LB as "Load balancer"
    K->>S: SIGTERM
    S->>S: readiness /readyz returns 503 draining, gRPC health NOT_SERVING
    LB->>S: probe fails, stop routing
    S->>S: sleep DrainDelay, 5s in Helm
    S->>S: http.Server.Shutdown and grpc GracefulStop within ShutdownTimeout 10s
    S->>S: stop background workers in order
    S->>S: close NATS, Postgres pools, Redis
    S->>S: flush trace batch
    S-->>K: exit 0, within terminationGracePeriodSeconds 30
```

Order of the background work per service (from each `cmd/*/main.go`):

| Service | After the servers stop |
|---|---|
| wallet | The scheduled-job leader stops **immediately** on the signal (so another replica can take over), the outbox relay keeps publishing while servers drain, then stops; then NATS, both pools, Redis close. |
| transfer | The orchestrator finishes in-flight steps (they run with `context.WithoutCancel`) and records them; **then** the relay publishes the events they wrote; then the wallet client, Redis, NATS, pool close. |
| notification | Each consumer `Drain()`s: stop pulling, finish what it has. |
| webhook | Consumer drains, then the worker finishes its claimed batch. |
| gateway, auth | Servers only. |

Anything cut short is redone on the next start: an outbox batch rolls back and is republished; an unacked message is redelivered.

---

## w. The journey of a distributed trace

```mermaid
sequenceDiagram
    autonumber
    participant C as Client
    participant GW as Gateway
    participant T as Transfer
    participant PGT as "PG transfer"
    participant O as Orchestrator
    participant W as Wallet
    participant N as NATS
    participant NS as Notification
    C->>GW: traceparent from client, only linked
    GW->>GW: new root span POST /v1/transfers
    GW->>T: otelhttp transport injects traceparent
    T->>PGT: span per query, INSERT transfers with trace_context
    Note over O: seconds later, another goroutine
    O->>O: Extract trace_context, span saga hold
    O->>W: otelgrpc client span, server span
    W->>W: query spans in the wallet
    O->>PGT: outbox row with trace_context of the final step
    PGT->>N: relay span publish, traceparent in NATS headers
    N->>NS: consumer span process subject
    NS->>NS: auth lookup span, smtp send span
```

- Tracing is set up by [telemetry.Setup](../../internal/platform/telemetry/telemetry.go) and is on only when `OTEL_EXPORTER_OTLP_ENDPOINT` is set (Jaeger in Compose). W3C `traceparent`/`tracestate` and baggage propagate. Sampling: 100 % in development, 10 % in production, parent-based so a trace is kept whole or not at all.
- The gateway is a **public endpoint**: it always starts a new trace and only *links* the client's context — outsiders do not decide sampling.
- Trace context crosses the asynchronous gaps via [`telemetry.Carry`/`Extract`](../../internal/platform/telemetry/carry.go): stored in `transfers.trace_context` and `outbox.trace_context`, and in NATS message headers through [`natsx.HeaderCarrier`](../../internal/platform/natsx/natsx.go).
- Every Postgres query inside a trace gets a span named after its sqlc query (`-- name: ClaimTransfers`) with the SQL text but **never the arguments** ([tracing.go](../../internal/platform/postgres/tracing.go)).
- Logs carry `trace_id` and `span_id` ([logging/context.go](../../internal/platform/logging/context.go)), plus `request_id` — `X-Request-ID` travels through proxies as a header and through gRPC as `x-request-id` metadata.
