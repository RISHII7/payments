# REST API Reference

The Payments public API is a JSON-over-HTTPS API served by the **gateway** on port `8080`. The gateway authenticates requests, applies rate limits and timeouts, and forwards each route to the service that owns it: auth, wallet (over gRPC or REST), transfer or webhook. This reference covers every public route with its request and response bodies, headers and errors, followed by the internal mTLS-only routes, the operational endpoints every service exposes, and the routes that exist on a service but are not published through the gateway.

## Contents

- [Base URL and routing](#base-url-and-routing)
- [Conventions](#conventions)
  - [Request pipeline](#request-pipeline)
  - [Authentication](#authentication)
  - [Request bodies](#request-bodies)
  - [Money](#money)
  - [Idempotency](#idempotency)
  - [Request IDs](#request-ids)
  - [Rate limits](#rate-limits)
  - [Timeouts and limits](#timeouts-and-limits)
  - [CORS](#cors)
  - [Security headers](#security-headers)
  - [Errors](#errors)
- [Auth](#auth)
- [Wallets](#wallets)
- [FX: quotes and conversions](#fx-quotes-and-conversions)
- [Transfers](#transfers)
- [Webhooks](#webhooks)
- [Internal routes (mTLS)](#internal-routes-mtls)
- [Operational endpoints](#operational-endpoints)
- [Service routes not exposed by the gateway](#service-routes-not-exposed-by-the-gateway)
- [End-to-end walkthrough](#end-to-end-walkthrough)
- [Known gaps](#known-gaps)

Related: [errors.md](errors.md) (every error code), [grpc.md](grpc.md), [webhooks.md](webhooks.md), [events.md](events.md). Ready-to-run request files live in [`api/*.http`](../../api) (VS Code REST Client).

---

## Base URL and routing

| Environment | Base URL |
|---|---|
| Local, services on the host (`make run-*`) | `http://localhost:8080` |
| Docker Compose (`docker compose --profile app up`) | `http://localhost:8080` |
| kind cluster (`make deploy`) | `http://localhost:8080` (NodePort 30080 mapped by `deploy/kind/cluster.yaml`) |
| Production | Behind a load balancer that terminates TLS (the gateway sends HSTS). |

```mermaid
flowchart LR
    C["Client"] -->|"HTTPS :8080"| G["gateway"]
    G -->|"HTTP proxy :8082"| A["auth, /v1/auth/*"]
    G -->|"gRPC + mTLS :9081"| WG["wallet gRPC, wallets, balance, deposits"]
    G -->|"HTTP proxy :8081"| WR["wallet REST, /v1/fx/*, statement.csv"]
    G -->|"HTTP proxy :8083"| T["transfer, /v1/transfers*"]
    G -->|"HTTP proxy :8085"| H["webhook, /v1/webhooks/*"]
```

| Route | Upstream | Transport | Gateway timeout | Rate-limit bucket |
|---|---|---|---|---|
| `POST /v1/auth/register` | auth `:8082` | reverse proxy | 5 s | per IP |
| `POST /v1/auth/login` | auth | reverse proxy | 5 s | per IP |
| `POST /v1/auth/refresh` | auth | reverse proxy | 5 s | per IP |
| `/v1/auth/*` (others: `logout`, `me`) | auth | reverse proxy | 5 s | per user (token required) |
| `POST /v1/wallets` | wallet `:9081` | gRPC `CreateWallet` | 3 s | per user |
| `GET /v1/wallets/{id}` | wallet | gRPC `GetWallet` | 3 s | per user |
| `GET /v1/wallets/{id}/balance` | wallet | gRPC `GetBalance` | 3 s | per user |
| `POST /v1/wallets/{id}/deposits` | wallet | gRPC `Deposit` | 3 s | per user |
| `GET /v1/wallets/{id}/statement.csv` | wallet `:8081` | reverse proxy (streamed) | 1 min | per user |
| `/v1/fx/*` | wallet `:8081` | reverse proxy | 3 s | per user |
| `POST /v1/transfers` | transfer `:8083` | reverse proxy | 3 s | per user |
| `GET /v1/transfers/{id}` | transfer | reverse proxy | 3 s | per user |
| `/v1/webhooks/*` | webhook `:8085` | reverse proxy | 3 s | per user |
| anything else | — | — | — | JSON `404 not_found` |

Routing is defined in [`internal/gateway/gateway.go`](../../internal/gateway/gateway.go). The gateway holds no business rules; services re-validate everything, including the access token.

---

## Conventions

### Request pipeline

```mermaid
flowchart TB
    IN["request"] --> O["Observe: span and metrics"]
    O --> RID["RequestID: X-Request-ID"]
    RID --> LOG["AccessLog"]
    LOG --> REC["Recover: panic to 500"]
    REC --> SH["secureHeaders"]
    SH --> CORS["cors: preflight answered here"]
    CORS --> LB["limitBody 64 KiB"]
    LB --> MUX{"route"}
    MUX -- public --> IP["rate limit by IP"]
    MUX -- private --> AUTH["Verifier.Require: Bearer JWT"]
    AUTH --> USR["rate limit by user"]
    IP --> TO["timeout"]
    USR --> TO
    TO --> UP["proxy or gRPC translation"]
```

### Authentication

Private routes need an access token from [`POST /v1/auth/login`](#post-v1authlogin):

```
Authorization: Bearer <access_token>
```

| Property | Value |
|---|---|
| Format | JWT, `alg: EdDSA` (Ed25519), header `kid` = first 8 bytes of SHA-256 of the public key, base64url |
| Claims | `iss: payments-auth`, `aud: payments-api`, `sub: <user id>`, `iat`, `exp`, `jti`, optional `roles: ["reviewer"]` |
| Lifetime | `AUTH_ACCESS_TOKEN_TTL`, default 15 minutes (allowed 1 m–1 h) |
| Clock leeway | 30 seconds |
| Verified by | The gateway, then again by the wallet, transfer and webhook services, with the auth service's public key only |
| Revocation | None before expiry: logout revokes the refresh token family; issued access tokens live until `exp` |

Missing token: `401 unauthenticated`, header `WWW-Authenticate: Bearer`. Bad, expired, wrong-issuer or wrong-key token: `401 unauthenticated`, header `WWW-Authenticate: Bearer error="invalid_token"`. The reason is logged server-side only.

### Request bodies

- `Content-Type: application/json`. Responses are `application/json` (except CSV downloads).
- Decoding is strict ([`httpx.DecodeJSON`](../../internal/platform/httpx/json.go)): exactly one JSON value, **unknown fields are rejected**, wrong types are rejected.
- Size caps: **64 KiB** at the gateway (`limitBody(64<<10)`), **1 MiB** inside each service.

| Problem | Status | Code | Message example |
|---|---|---|---|
| empty body | 400 | `bad_request` | `body must not be empty` |
| syntax error | 400 | `bad_request` | `malformed JSON at byte 17` |
| wrong type | 400 | `bad_request` | `field "amount" must be of type int64` |
| unknown field | 400 | `bad_request` | `unknown field "amnt"` |
| two JSON values | 400 | `bad_request` | `body must contain a single JSON value` |
| too large | 413 | `body_too_large` | `body must be at most 65536 bytes` |

### Money

Amounts are **integers in minor units** of the currency, with the currency always alongside:

```json
{"amount": 1050, "currency": "USD"}
```

`1050` USD is $10.50; `1050` JPY is ¥1,050. Supported currencies: `EUR`, `GBP`, `JPY`, `USD`. Every single movement is capped at `100000000` minor units. Exchange rates are decimal **strings** (`"0.9215"`). See [../data/ledger.md](../data/ledger.md#money-arithmetic-and-rounding).

### Idempotency

Every request that moves money takes an `Idempotency-Key` header: a client-chosen string of 1–255 characters, unique per operation (a UUID is ideal). Retry with the **same key and the same body** after a timeout or a 5xx: you get the original response, and nothing happens twice.

| Route | Key | Mechanism | Missing key | Same key, different body | First request still running |
|---|---|---|---|---|---|
| `POST /v1/wallets/{id}/deposits` | required | wallet `idempotency_keys` (Postgres + Redis cache), via gRPC | `422 invalid_input`, field `idempotency_key` | `422 failed_precondition` | `409 request_in_progress` (after the gateway's gRPC client retried twice) |
| `POST /v1/fx/conversions` | required | wallet `idempotency_keys` | `400 idempotency_key_required` | `422 idempotency_key_reused` | `409 request_in_progress` |
| `POST /v1/transfers` | required | `UNIQUE (user_id, idempotency_key)` on `transfers` | `400 idempotency_key_required` | `422 idempotency_key_reused` | n/a: the insert is atomic |

A replayed response carries `Idempotent-Replayed: true` and is otherwise byte-for-byte the first response. Keys are scoped to the authenticated user and kept 24 hours (deposits, conversions) or forever (transfers). The "same body" comparison is a SHA-256 fingerprint of method, path and the re-encoded body, so whitespace and field order don't matter.

```mermaid
sequenceDiagram
    participant C as Client
    participant S as Service
    C->>S: POST, Idempotency-Key K, body B
    S--xC: timeout, response lost
    Note over S: work committed with K completed
    C->>S: POST, Idempotency-Key K, body B, retry
    S-->>C: same status and body, Idempotent-Replayed true
    C->>S: POST, Idempotency-Key K, body B2
    S-->>C: 422 key reused
```

### Request IDs

Send `X-Request-ID` (1–64 characters of `A–Z a–z 0–9 - _`) to trace a request across services; otherwise the gateway generates one. It is returned in the `X-Request-ID` response header and in every error body as `request_id`, logged on every line, and forwarded to upstream services over HTTP and gRPC.

### Rate limits

A token bucket per client, kept in Redis so every gateway replica shares it ([`ratelimit.lua`](../../internal/gateway/ratelimit.lua)).

| Bucket | Applies to | Default | Variable |
|---|---|---|---|
| `ip:<remote address>` | public routes (register, login, refresh) | 20 requests / minute | `GATEWAY_IP_LIMIT` |
| `user:<user id>` | every route that needs a token | 120 requests / minute | `GATEWAY_USER_LIMIT` |

The bucket starts full and refills evenly over the minute. Response headers on rate-limited routes:

| Header | When | Meaning |
|---|---|---|
| `X-RateLimit-Limit` | always | Bucket size per minute |
| `X-RateLimit-Remaining` | always | Whole tokens left |
| `Retry-After` | on 429 | Seconds until the next token, rounded up |

Over the limit: `429 rate_limited`. If Redis is unreachable the limiter **fails open** (requests are allowed, a warning is logged, no rate-limit headers are sent). Private routes check the token **before** the limiter, so a missing token is `401`, not `429`.

### Timeouts and limits

| Limit | Value | Source |
|---|---|---|
| Header read | 5 s | `ReadHeaderTimeout` |
| Whole request read | 10 s | `ReadTimeout` |
| Whole response write | 15 s | `WriteTimeout` |
| Keep-alive idle | 60 s | `IdleTimeout` |
| Header size | 16 KiB | `MaxHeaderBytes` |
| Upstream dial | 2 s | proxy transport |
| Upstream response headers | 10 s | proxy transport |
| Per-route deadline | see [routing table](#base-url-and-routing) | `timeout(d)` middleware; the context deadline propagates upstream |

An upstream that misses its deadline: `504 upstream_timeout`. An upstream that can't be reached: `502 upstream_unavailable`.

### CORS

| Setting | Value |
|---|---|
| Allowed origins | `GATEWAY_CORS_ORIGINS`, comma-separated, default `http://localhost:5173` |
| `Access-Control-Allow-Methods` | `GET, POST` |
| `Access-Control-Allow-Headers` | `Authorization, Content-Type, Idempotency-Key, X-Request-ID` |
| `Access-Control-Expose-Headers` | `X-Request-ID, Retry-After, X-RateLimit-Limit, X-RateLimit-Remaining, Idempotent-Replayed` |
| `Access-Control-Max-Age` | `600` |
| Credentials | not allowed (no cookies; tokens go in `Authorization`) |

Preflights (`OPTIONS` with `Access-Control-Request-Method`) are answered `204` by the gateway and never reach routes or authentication; unknown origins get a `204` without allow headers. `Vary: Origin` is always set.

### Security headers

Every gateway response carries:

```
X-Content-Type-Options: nosniff
X-Frame-Options: DENY
Content-Security-Policy: default-src 'none'; frame-ancestors 'none'
Referrer-Policy: no-referrer
Strict-Transport-Security: max-age=63072000; includeSubDomains
```

Token responses add `Cache-Control: no-store`; CSV downloads add `Cache-Control: no-store`.

### Errors

Every error from every service has one shape:

```json
{
  "error": {
    "code": "invalid_input",
    "message": "invalid input: amount, currency",
    "request_id": "8KQ3Z2M5VJ7XWN4TBYRCFD6HAE",
    "fields": {
      "amount": "must be a positive number of minor units, like 1050 for 10.50",
      "currency": "must match the wallet's currency, USD"
    }
  }
}
```

Branch on `code`, never on `message`. `fields` appears only for `invalid_input`. 5xx messages are always the generic `internal server error`. The full catalog is in [errors.md](errors.md).

---

## Auth

Served by the auth service ([`internal/auth/http.go`](../../internal/auth/http.go)). Passwords are hashed with argon2id (64 MiB, 3 passes, 4 lanes), so these calls take tens of milliseconds by design.

```mermaid
sequenceDiagram
    participant C as Client
    participant G as Gateway
    participant A as Auth
    C->>G: POST /v1/auth/register
    G->>A: proxy
    A-->>C: 201 user
    C->>G: POST /v1/auth/login
    G->>A: proxy
    A-->>C: 200 access_token 15m, refresh_token 30d
    Note over C: use access_token on every call
    C->>G: POST /v1/auth/refresh, refresh_token R1
    G->>A: proxy
    A-->>C: 200 new pair, R1 retired
    C->>G: POST /v1/auth/refresh, R1 again
    A-->>C: 401, whole session family revoked
```

### `POST /v1/auth/register`

Public. Rate limit: per IP.

| Field | Type | Rules |
|---|---|---|
| `email` | string | A plain address (`mail.ParseAddress` must give back exactly the input), ≤ 254 characters, surrounding spaces trimmed. Unique case-insensitively. |
| `password` | string | 12–128 characters (Unicode code points). No composition rules. |

```bash
curl -s http://localhost:8080/v1/auth/register \
  -H 'Content-Type: application/json' \
  -d '{"email": "alice@example.com", "password": "correct horse battery staple"}'
```

`201 Created`

```json
{
  "id": "0193a8f2-6b1c-7d2e-9f30-4a5b6c7d8e9f",
  "email": "alice@example.com",
  "created_at": "2026-12-06T09:15:02.481Z"
}
```

| Status | Code | When |
|---|---|---|
| 400 | `bad_request` | Malformed body |
| 409 | `conflict` | `conflict: email already registered` |
| 422 | `invalid_input` | `fields.email`, `fields.password` |
| 429 | `rate_limited` | |

### `POST /v1/auth/login`

Public. Rate limit: per IP. Starts a new session (refresh-token family).

```bash
curl -s http://localhost:8080/v1/auth/login \
  -H 'Content-Type: application/json' \
  -d '{"email": "alice@example.com", "password": "correct horse battery staple"}'
```

`200 OK`, `Cache-Control: no-store` (OAuth 2.0 token response shape)

```json
{
  "access_token": "eyJhbGciOiJFZERTQSIsImtpZCI6Ik1zR3J3cUFfX2NBIiwidHlwIjoiSldUIn0.eyJpc3MiOiJwYXltZW50cy1hdXRoIiwic3ViIjoiMDE5M2E4ZjItNmIxYy03ZDJlLTlmMzAtNGE1YjZjN2Q4ZTlmIiwiYXVkIjpbInBheW1lbnRzLWFwaSJdfQ.sig",
  "token_type": "Bearer",
  "expires_in": 900,
  "refresh_token": "q8Yb0n3F2m4X7cV1sJ9tK6wR5pL0aZ8eH3uN2dG4iQo"
}
```

| Status | Code | When |
|---|---|---|
| 401 | `unauthenticated` | `unauthenticated: invalid email or password`. An unknown email and a wrong password are indistinguishable, including in timing (a dummy hash is verified for unknown emails). |
| 429 | `rate_limited` | |

### `POST /v1/auth/refresh`

Public. Rate limit: per IP. Trades a refresh token for a new pair and retires the old one (rotation). Roles are re-read from the database, so a removed role disappears from the next access token.

```bash
curl -s http://localhost:8080/v1/auth/refresh \
  -H 'Content-Type: application/json' \
  -d '{"refresh_token": "q8Yb0n3F2m4X7cV1sJ9tK6wR5pL0aZ8eH3uN2dG4iQo"}'
```

`200 OK`: same body as login.

| Status | Code | When |
|---|---|---|
| 401 | `unauthenticated` | `unauthenticated: invalid refresh token`: unknown, expired, revoked, **or reused**. Reuse of a rotated token revokes the entire family (every token from that login), forcing a new login. |

### `POST /v1/auth/logout`

**Through the gateway this route requires an access token** (it falls under the private `/v1/auth/` prefix); the auth service itself does not check one. Revokes the refresh token's whole family. An unknown token is not an error. Access tokens already issued remain valid until they expire.

```bash
curl -s -X POST http://localhost:8080/v1/auth/logout \
  -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' \
  -d '{"refresh_token": "q8Yb0n3F2m4X7cV1sJ9tK6wR5pL0aZ8eH3uN2dG4iQo"}'
```

`204 No Content`.

### `GET /v1/auth/me`

Private. Returns the user the token belongs to.

```bash
curl -s http://localhost:8080/v1/auth/me -H "Authorization: Bearer $TOKEN"
```

`200 OK`

```json
{"id": "0193a8f2-6b1c-7d2e-9f30-4a5b6c7d8e9f", "email": "alice@example.com", "created_at": "2026-12-06T09:15:02.481Z"}
```

`401 unauthenticated` without a valid token; `404 not_found` if the user was deleted.

---

## Wallets

A wallet is a customer account in one currency; a user has at most one wallet per currency. The gateway translates these routes to the wallet's gRPC API ([`internal/gateway/wallet.go`](../../internal/gateway/wallet.go)), forwarding the caller's own `Authorization` header for the wallet to verify again. Wallets owned by other users behave as if they don't exist (`404`).

```mermaid
sequenceDiagram
    participant C as Client
    participant G as Gateway
    participant W as "Wallet gRPC :9081"
    participant PG as "wallet DB"
    C->>G: POST /v1/wallets/{id}/deposits, Bearer, Idempotency-Key
    G->>G: verify JWT, rate limit, 3 s deadline
    G->>W: Deposit over mTLS, metadata authorization, x-request-id
    W->>W: mTLS caller must be gateway, verify JWT again
    W->>PG: claim idempotency key
    W->>PG: BEGIN, post entries, outbox event, complete key, COMMIT
    W-->>G: DepositResponse, header idempotent-replayed if replay
    G-->>C: 201 JSON, Idempotent-Replayed
```

### `POST /v1/wallets`

Private. Opens a wallet for the caller.

| Field | Type | Rules |
|---|---|---|
| `currency` | string | Three uppercase letters, and a supported currency (`EUR`, `GBP`, `JPY`, `USD`). |

```bash
curl -s http://localhost:8080/v1/wallets \
  -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' \
  -d '{"currency": "USD"}'
```

`201 Created`, `Location: /v1/wallets/0193a8f3-1d2e-7f40-8a9b-0c1d2e3f4a5b`

```json
{
  "id": "0193a8f3-1d2e-7f40-8a9b-0c1d2e3f4a5b",
  "owner_id": "0193a8f2-6b1c-7d2e-9f30-4a5b6c7d8e9f",
  "currency": "USD",
  "created_at": "2026-12-06T09:16:11.902Z"
}
```

| Status | Code | When |
|---|---|---|
| 409 | `conflict` | The user already has a wallet in that currency. |
| 422 | `invalid_input` | `fields.currency`: `must be a three-letter ISO 4217 code, like USD` or `unsupported currency`. |

Emits `wallet.wallet.created.v1`.

### `GET /v1/wallets/{id}`

Private. `200 OK` with the same body as create. `404 not_found` for unknown or someone else's wallet; `422 invalid_input` (`fields.wallet_id: must be a UUID`) for a malformed ID (gRPC treats it as an invalid argument).

### `GET /v1/wallets/{id}/balance`

Private. Balance derived from ledger entries.

```bash
curl -s http://localhost:8080/v1/wallets/$WALLET/balance -H "Authorization: Bearer $TOKEN"
```

`200 OK`

```json
{"wallet_id": "0193a8f3-1d2e-7f40-8a9b-0c1d2e3f4a5b", "balance": {"amount": 5000, "currency": "USD"}}
```

Errors as for `GET /v1/wallets/{id}`.

### `POST /v1/wallets/{id}/deposits`

Private. **Idempotency-Key required.** Adds money from outside to one of the caller's wallets (debit `settlement`, credit wallet).

| Field | Type | Rules |
|---|---|---|
| `amount` | integer | 1 … 100000000 minor units |
| `currency` | string | Must equal the wallet's currency |

```bash
curl -s http://localhost:8080/v1/wallets/$WALLET/deposits \
  -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' \
  -H "Idempotency-Key: $(uuidgen)" \
  -d '{"amount": 5000, "currency": "USD"}'
```

`201 Created` (replays: `201` with `Idempotent-Replayed: true`)

```json
{
  "transaction_id": "0193a8f4-0a1b-7c2d-8e3f-405162738495",
  "wallet_id": "0193a8f3-1d2e-7f40-8a9b-0c1d2e3f4a5b",
  "amount": {"amount": 5000, "currency": "USD"},
  "created_at": "2026-12-06T09:17:40.125Z"
}
```

| Status | Code | When |
|---|---|---|
| 404 | `not_found` | Unknown or someone else's wallet |
| 409 | `request_in_progress` | Same key still running |
| 422 | `invalid_input` | `fields.amount`, `fields.currency`, `fields.idempotency_key` (missing or > 255 chars) |
| 422 | `failed_precondition` | Key reused with a different body |

Emits `wallet.deposit.completed.v1`. Deposits are not linked to any real bank movement; see [Known gaps](#known-gaps).

### `GET /v1/wallets/{id}/statement.csv`

Private. Proxied to the wallet's REST API and streamed. Gateway deadline: 1 minute.

| Query | Format | Rules |
|---|---|---|
| `from` | `YYYY-MM-DD` | First day, UTC, included |
| `to` | `YYYY-MM-DD` | Last day, UTC, included; on or after `from`, at most one year later |

```bash
curl -s -o statement.csv \
  "http://localhost:8080/v1/wallets/$WALLET/statement.csv?from=2026-11-01&to=2026-11-30" \
  -H "Authorization: Bearer $TOKEN"
```

`200 OK`, `Content-Type: text/csv; charset=utf-8`, `Content-Disposition: attachment; filename="statement-2026-11-01-to-2026-11-30.csv"`, `Cache-Control: no-store`

```csv
date,description,amount,balance,currency,transaction_id
2026-11-03T14:02:11Z,deposit,500.00,500.00,USD,0193a8f4-0a1b-7c2d-8e3f-405162738495
2026-11-04T08:30:00Z,hold,-25.00,475.00,USD,0193a8f5-77aa-7bcd-8ef0-112233445566
```

`amount` is positive for money in, negative for money out; `balance` is the running balance (opening balance computed from earlier entries). Descriptions starting with `= + - @`, tab or CR are prefixed with `'`. Errors: `404 not_found`, `422 invalid_input` (`fields.from`, `fields.to`). A failure after streaming started aborts the connection rather than returning a short file.

---

## FX: quotes and conversions

Proxied to the wallet REST API (`/v1/fx/*`, 3 s deadline). A conversion moves money between **two of the caller's own wallets** at a quoted price. See [../data/ledger.md](../data/ledger.md#fx-conversion).

```mermaid
sequenceDiagram
    participant C as Client
    participant W as "Wallet REST via gateway"
    C->>W: POST /v1/fx/quotes from, to, sell_amount or buy_amount
    W-->>C: 201 quote, valid 30 s
    C->>W: POST /v1/fx/conversions quote_id, Idempotency-Key
    W-->>C: 201 quote with transaction_id
    C->>W: POST /v1/fx/conversions same quote, new key
    W-->>C: 422 quote_used
```

### `POST /v1/fx/quotes`

Private. Prices a conversion and holds the price for `WALLET_FX_QUOTE_TTL` (30 s by default). Fee: `WALLET_FX_FEE_BPS` basis points of the sell amount (default 50 = 0.5%), rounded up, charged on top.

| Field | Type | Rules |
|---|---|---|
| `from` | string | Currency to sell; must be quotable (`EUR`, `GBP`, `JPY`, `USD`) |
| `to` | string | Currency to buy; quotable; different from `from` |
| `sell_amount` | integer | Minor units of `from` to sell. Set exactly one of `sell_amount`/`buy_amount`. |
| `buy_amount` | integer | Minor units of `to` wanted. |

Sell-side quote:

```bash
curl -s http://localhost:8080/v1/fx/quotes \
  -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' \
  -d '{"from": "USD", "to": "EUR", "sell_amount": 10000}'
```

`201 Created`

```json
{
  "id": "0193a8f6-2b3c-7d4e-9f50-61728394a5b6",
  "sell": {"amount": 10000, "currency": "USD"},
  "buy": {"amount": 9215, "currency": "EUR"},
  "fee": {"amount": 50, "currency": "USD"},
  "rate": "0.9215",
  "expires_at": "2026-12-06T09:20:30.000Z"
}
```

Buy-side quote (`{"from": "USD", "to": "EUR", "buy_amount": 5000}`) gives `sell` 5426, `buy` 5000, `fee` 28: the sell amount rounds up so the customer gets at least what they asked.

| Status | Code | When |
|---|---|---|
| 422 | `invalid_input` | `fields.from`/`fields.to` `unsupported currency`; `fields.to` `must be a different currency`; `fields.sell_amount` `set either sell_amount or buy_amount` / `too small to buy anything`; `fields.buy_amount` `would cost more than 100000000`; out-of-range amounts |
| 500 | `internal` | No rate available for the pair |

### `POST /v1/fx/conversions`

Private. **Idempotency-Key required** (using the quote ID as the key is a good choice). Converts exactly what the quote says.

| Field | Type | Rules |
|---|---|---|
| `quote_id` | UUID | A quote the caller created |

```bash
curl -s http://localhost:8080/v1/fx/conversions \
  -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' \
  -H "Idempotency-Key: $QUOTE" \
  -d "{\"quote_id\": \"$QUOTE\"}"
```

`201 Created`: the quote plus the ledger transaction that used it.

```json
{
  "id": "0193a8f6-2b3c-7d4e-9f50-61728394a5b6",
  "sell": {"amount": 10000, "currency": "USD"},
  "buy": {"amount": 9215, "currency": "EUR"},
  "fee": {"amount": 50, "currency": "USD"},
  "rate": "0.9215",
  "expires_at": "2026-12-06T09:20:30.000Z",
  "transaction_id": "0193a8f6-9c8d-7e6f-8a5b-4c3d2e1f0a9b"
}
```

| Status | Code | When |
|---|---|---|
| 400 | `idempotency_key_required` | |
| 404 | `not_found` | Unknown quote, or someone else's |
| 409 | `request_in_progress` | |
| 422 | `quote_used` | Already converted (with a different key) |
| 422 | `quote_expired` | Past `expires_at` (database clock) |
| 422 | `wallet_required` | The caller has no wallet in one of the currencies |
| 422 | `wallet_frozen` | |
| 422 | `insufficient_funds` | Sell wallet below `sell + fee` |
| 422 | `idempotency_key_reused` | |

Emits `wallet.conversion.completed.v1`.

---

## Transfers

Transfers between wallets are **asynchronous sagas** run by the transfer service ([`internal/transfer`](../../internal/transfer)). The POST is accepted at once with `202` and a `Location` to poll; the money moves in the background: risk screening, hold, optional human review, capture (or release). Outcomes are also published as events, emailed, and delivered by webhook.

```mermaid
stateDiagram-v2
    [*] --> pending: POST 202
    pending --> funds_held: risk allow, hold ok
    pending --> in_review: risk review, hold ok
    pending --> failed: risk deny or hold rejected
    in_review --> funds_held: reviewer approves
    in_review --> compensating: rejected or timed out
    funds_held --> completed: capture ok
    funds_held --> compensating: capture rejected
    compensating --> reversed: release ok
    completed --> [*]
    failed --> [*]
    reversed --> [*]
```

### `POST /v1/transfers`

Private. **Idempotency-Key header required.**

| Field | Type | Rules (checked synchronously) |
|---|---|---|
| `from` | UUID | Sender wallet; must belong to the caller (checked later by the wallet: otherwise the saga fails with `wallet_not_found`) |
| `to` | UUID | Receiver wallet; different from `from` |
| `amount` | integer | 1 … 100000000 |
| `currency` | string | Three uppercase letters; must match both wallets (checked in the saga) |

```bash
curl -si http://localhost:8080/v1/transfers \
  -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' \
  -H "Idempotency-Key: $(uuidgen)" \
  -d "{\"from\": \"$ALICE_WALLET\", \"to\": \"$BOB_WALLET\", \"amount\": 1500, \"currency\": \"USD\"}"
```

`202 Accepted`, `Location: /v1/transfers/0193a8f7-4d5e-7f60-8172-8394a5b6c7d8`

```json
{
  "id": "0193a8f7-4d5e-7f60-8172-8394a5b6c7d8",
  "from": "0193a8f3-1d2e-7f40-8a9b-0c1d2e3f4a5b",
  "to": "0193a8f3-9e8d-7c6b-8a59-483726150493",
  "amount": 1500,
  "currency": "USD",
  "state": "pending",
  "created_at": "2026-12-06T09:21:00.312Z",
  "updated_at": "2026-12-06T09:21:00.312Z"
}
```

A retry with the same key and body returns `202` with the existing transfer (in whatever state it has reached) and `Idempotent-Replayed: true`.

| Status | Code | When |
|---|---|---|
| 400 | `bad_request` | Malformed body (checked before the key) |
| 400 | `idempotency_key_required` | Missing or > 255 characters |
| 422 | `invalid_input` | `fields.from`/`fields.to` `must be a wallet ID`, `fields.to` `must be a different wallet`, `fields.amount`, `fields.currency` |
| 422 | `idempotency_key_reused` | Same key, different `from`/`to`/`amount`/`currency` |

### `GET /v1/transfers/{id}`

Private. Only the creator can see a transfer; anyone else gets `404`.

```bash
curl -s http://localhost:8080/v1/transfers/$TRANSFER -H "Authorization: Bearer $TOKEN"
```

`200 OK`, completed:

```json
{
  "id": "0193a8f7-4d5e-7f60-8172-8394a5b6c7d8",
  "from": "0193a8f3-1d2e-7f40-8a9b-0c1d2e3f4a5b",
  "to": "0193a8f3-9e8d-7c6b-8a59-483726150493",
  "amount": 1500,
  "currency": "USD",
  "state": "completed",
  "created_at": "2026-12-06T09:21:00.312Z",
  "updated_at": "2026-12-06T09:21:00.401Z"
}
```

Failed (nothing moved):

```json
{
  "id": "0193a8f7-aaaa-7bbb-8ccc-ddddeeeeffff",
  "from": "0193a8f3-1d2e-7f40-8a9b-0c1d2e3f4a5b",
  "to": "0193a8f3-9e8d-7c6b-8a59-483726150493",
  "amount": 900000,
  "currency": "USD",
  "state": "failed",
  "failure_reason": "insufficient_funds",
  "created_at": "2026-12-06T09:22:10.000Z",
  "updated_at": "2026-12-06T09:22:10.080Z"
}
```

| `state` | Final | Meaning |
|---|---|---|
| `pending` | no | Accepted; nothing has moved |
| `in_review` | no | Money held; a person must approve (default timeout `TRANSFER_REVIEW_TIMEOUT` = 24 h, then reversed) |
| `funds_held` | no | Money left the sender into a hold |
| `compensating` | no | A later step failed; the hold is being returned |
| `completed` | yes | The receiver has the money |
| `failed` | yes | Refused before anything moved |
| `reversed` | yes | The hold went back to the sender |

`failure_reason` values are listed in [errors.md](errors.md#transfer-failure-reasons). Errors: `404 not_found`.

---

## Webhooks

Proxied to the webhook service ([`internal/webhook/api.go`](../../internal/webhook/api.go)). Full integration guide: [webhooks.md](webhooks.md).

### `POST /v1/webhooks/endpoints`

Private. Registers a URL to receive transfer events. **The response is the only time the signing secret is shown.**

| Field | Type | Rules |
|---|---|---|
| `url` | string | Absolute `http` or `https` URL; `https` only when `APP_ENV=production`; no `user:pass@`; IP literals must not be unspecified, link-local (e.g. `169.254.169.254`) or multicast, and in production not loopback or private |
| `event_types` | string[] | One or more of `transfer.completed.v1`, `transfer.failed.v1`, `transfer.review_required.v1` |

```bash
curl -s http://localhost:8080/v1/webhooks/endpoints \
  -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' \
  -d '{"url": "https://shop.example/webhooks", "event_types": ["transfer.completed.v1", "transfer.failed.v1"]}'
```

`201 Created`

```json
{
  "id": "0193a8f8-1111-7222-8333-444455556666",
  "user_id": "0193a8f2-6b1c-7d2e-9f30-4a5b6c7d8e9f",
  "url": "https://shop.example/webhooks",
  "event_types": ["transfer.completed.v1", "transfer.failed.v1"],
  "secret": "whsec_MfKQ9r12vOGT7aZb1kqyM3pXc0tR8wJxk2sL5nV6bYE=",
  "created_at": "2026-12-06T09:30:00.000Z"
}
```

| Status | Code | When |
|---|---|---|
| 422 | `invalid_input` | `fields.url`: `must be an absolute http or https URL`, `must be https`, `must not contain a username or password`, `must not point at 169.254.169.254, an internal address`; `fields.event_types`: `must list one or more of …` |

### `GET /v1/webhooks/endpoints`

Private. The caller's endpoints, oldest first, **without secrets**.

`200 OK`

```json
{
  "endpoints": [
    {
      "id": "0193a8f8-1111-7222-8333-444455556666",
      "url": "https://shop.example/webhooks",
      "event_types": ["transfer.completed.v1", "transfer.failed.v1"],
      "created_at": "2026-12-06T09:30:00.000Z"
    }
  ]
}
```

### `DELETE /v1/webhooks/endpoints/{id}`

Private. Deletes the endpoint and its whole delivery log. `204 No Content`; `404 not_found` for unknown or someone else's. Note the gateway's CORS policy does not list `DELETE`, so browsers can't call this cross-origin.

### `GET /v1/webhooks/deliveries?endpoint={endpoint_id}`

Private. The 50 most recent deliveries for one of the caller's endpoints, newest first.

`200 OK`

```json
{
  "deliveries": [
    {
      "id": "0193a8f9-aaaa-7bbb-8ccc-000011112222",
      "event_id": "0193a8f7-5e6f-7a80-9b1c-2d3e4f5a6b7c",
      "event_type": "transfer.completed.v1",
      "state": "pending",
      "attempts": 2,
      "last_status": 503,
      "last_error": "receiver answered 503 Service Unavailable",
      "last_response_ms": 41,
      "next_attempt_at": "2026-12-06T10:05:12.000Z",
      "created_at": "2026-12-06T09:35:07.000Z"
    }
  ]
}
```

`last_status: 0` means no HTTP response (connection refused, timeout). `state` is `pending`, `succeeded` or `failed` (gave up). Errors: `422 invalid_input` (`fields.endpoint: must be the ID of one of your endpoints`) when the query parameter is missing or malformed. An endpoint that isn't yours returns an empty list.

### `POST /v1/webhooks/deliveries/{id}/replay`

Private. Sends a delivery again as new: `pending`, zero attempts, due now, with the full retry schedule ahead. Works on succeeded and failed deliveries alike.

`202 Accepted`

```json
{"id": "0193a8f9-aaaa-7bbb-8ccc-000011112222", "state": "pending"}
```

`404 not_found` for unknown or someone else's delivery.

---

## Internal routes (mTLS)

These routes are **never routed by the gateway**. They are served on each service's internal port, over TLS 1.3 with **mandatory client certificates** from the Payments CA, and only the named callers (the single DNS name in their certificate) are allowed. The same routes are mounted on the plain HTTP port too, where `mtls.Allow` refuses them with `403 forbidden` because there is no verified certificate.

| Service | Internal port | Route | Allowed caller | Extra requirement |
|---|---|---|---|---|
| auth | `9082` | `GET /internal/users/{id}` | `notification` | — |
| wallet | `9091` | `GET /internal/trial-balance.csv?date=YYYY-MM-DD` | `ops` | — |
| wallet | `9091` | `GET /internal/debug/pprof/…` | `ops` | — |
| transfer | `9083` | `POST /internal/transfers/{id}/approve` | `ops` | Bearer JWT with role `reviewer` |
| transfer | `9083` | `POST /internal/transfers/{id}/reject` | `ops` | Bearer JWT with role `reviewer` |
| transfer | `9083` | `GET /internal/debug/pprof/…` | `ops` | — |
| gateway | `9088` | `GET /internal/debug/pprof/…` | `ops` | — |

Certificates come from `make certs` (`secrets/tls/<name>/{ca,cert,key}.pem`). Because each certificate's only name is the service name, call with `--connect-to` when using `localhost`:

```bash
OPS="--cacert secrets/tls/ops/ca.pem --cert secrets/tls/ops/cert.pem --key secrets/tls/ops/key.pem"
```

### `GET /internal/users/{id}` (auth)

Returns a user's email for the notification service, which only knows user IDs.

```bash
curl -s --cacert secrets/tls/notification/ca.pem \
  --cert secrets/tls/notification/cert.pem --key secrets/tls/notification/key.pem \
  --connect-to ::localhost: https://auth:9082/internal/users/$USER_ID
```

`200 OK`: `{"id": "...", "email": "alice@example.com", "created_at": "..."}`. `404 not_found` for an unknown or malformed ID; `403 forbidden` for any other caller.

### `GET /internal/trial-balance.csv` (wallet)

Every ledger account's debits, credits and balance up to the end of `date` (UTC), with a `total` per currency whose balance must be zero. Runs on the reports connection pool.

```bash
curl -s $OPS --connect-to ::localhost: \
  "https://wallet:9091/internal/trial-balance.csv?date=2026-12-06"
```

```csv
currency,account,debits,credits,balance
USD,customer wallets,125.50,525.00,-399.50
USD,fx,0.00,100.00,-100.00
USD,fx_fees,0.00,0.50,-0.50
USD,holds,25.00,25.00,0.00
USD,settlement,500.00,0.00,500.00
USD,total,650.50,650.50,0.00
```

`422 invalid_input` (`fields.date: must be a date, like 2026-11-30`). See [../data/ledger.md](../data/ledger.md#trial-balance-report).

### `POST /internal/transfers/{id}/approve` and `/reject` (transfer)

A reviewer's verdict on a transfer in `in_review`. The reviewer is whoever signed in (the JWT subject), never a name in the body. Recorded in `risk_decisions`, `transfer_steps` and `audit_log` (`transfer.approve` / `transfer.reject`) in one transaction, then the orchestrator is woken to capture or release.

| Field | Type | Rules |
|---|---|---|
| `note` | string | Required: why |

```bash
curl -s $OPS --connect-to ::localhost: \
  https://transfer:9083/internal/transfers/$TRANSFER/approve \
  -H "Authorization: Bearer $REVIEWER_TOKEN" -H 'Content-Type: application/json' \
  -d '{"note": "Called Alice: she is buying Bob'"'"'s car."}'
```

`200 OK`: the transfer, now `funds_held` (approve) or `compensating` with `failure_reason: "review_rejected"` (reject).

| Status | Code | When |
|---|---|---|
| 401 | `unauthenticated` | No or invalid JWT |
| 403 | `forbidden` | Not the `ops` certificate, or the user lacks the `reviewer` role (`forbidden: only a reviewer may do this`) |
| 404 | `not_found` | Unknown transfer |
| 409 | `conflict` | `conflict: transfer is not in review` (never was, or someone or the timeout decided first) |
| 422 | `invalid_input` | `fields.note: is required: say why` |

### `/internal/debug/pprof/` (wallet, transfer, gateway)

Go's profiler for the `ops` certificate: `GET /internal/debug/pprof/profile?seconds=30` (CPU), `/trace?seconds=5`, and named profiles like `/internal/debug/pprof/heap`, `/goroutine`, `/allocs`.

```bash
curl -s $OPS --connect-to ::localhost: -o cpu.pprof \
  "https://wallet:9091/internal/debug/pprof/profile?seconds=30"
go tool pprof cpu.pprof
```

---

## Operational endpoints

Every service serves these on its HTTP port (the gateway on its separate metrics port `9080`, never on `8080`). They are excluded from access logs, tracing and request metrics.

| Path | Purpose | Response |
|---|---|---|
| `GET /healthz` | Liveness: the process answers. Checks nothing else on purpose. | `200 {"status":"ok"}` |
| `GET /readyz` | Readiness: dependencies reachable within 2 s. | `200 {"status":"ready"}`; `503 {"status":"unavailable","failed":["postgres"]}`; `503 {"status":"draining"}` during shutdown |
| `GET /metrics` | Prometheus exposition | text |

| Service | Port | Readiness checks |
|---|---|---|
| gateway | `9080` | none (a downstream outage must not take every gateway out) |
| wallet | `8081` | `postgres` |
| auth | `8082` | `postgres` |
| transfer | `8083` | `postgres` |
| notification | `8084` | `postgres`, `nats` |
| webhook | `8085` | `postgres`, `nats` |

The Docker `HEALTHCHECK` runs `/service -healthcheck`, which calls `/readyz` on `127.0.0.1`.

---

## Service routes not exposed by the gateway

Some routes exist on a service's own REST API but are not published through the gateway. They require a valid access token and are reachable only from inside the network.

| Service | Route | Notes |
|---|---|---|
| wallet `:8081` | `POST /v1/transfers` | **Direct, synchronous** wallet-to-wallet transfer in one ledger transaction (`201` with `{transaction_id, from, to, amount: {amount, currency}, created_at}`), idempotent, emits `wallet.transfer.completed.v1`. The gateway sends `POST /v1/transfers` to the **transfer saga service** instead, so public clients always get the asynchronous, risk-screened flow. |
| wallet `:8081` | `GET /v1/wallets/{id}/entries?limit=&cursor=` | Ledger entries, newest first; `limit` 1–100 (default 20); opaque `next_cursor`. Body: `{"entries": [{"id", "transaction_id", "direction", "amount": {...}, "created_at"}], "next_cursor": "..."}`. |
| wallet `:8081` | `POST /v1/wallets`, `GET /v1/wallets/{id}`, `/balance`, `/deposits` | REST twins of the gRPC routes the gateway uses. Differences: a malformed wallet ID is `404` (not `422`); a missing `Idempotency-Key` on deposits is `400 idempotency_key_required`; key reuse is `422 idempotency_key_reused`. |

Wallet direct transfer example:

```bash
curl -s http://localhost:8081/v1/transfers \
  -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' \
  -H "Idempotency-Key: $(uuidgen)" \
  -d "{\"from\": \"$ALICE_WALLET\", \"to\": \"$BOB_WALLET\", \"amount\": 1500, \"currency\": \"USD\"}"
```

```json
{
  "transaction_id": "0193a8fa-0000-7111-8222-333344445555",
  "from": "0193a8f3-1d2e-7f40-8a9b-0c1d2e3f4a5b",
  "to": "0193a8f3-9e8d-7c6b-8a59-483726150493",
  "amount": {"amount": 1500, "currency": "USD"},
  "created_at": "2026-12-06T09:40:00.000Z"
}
```

Errors: `422 invalid_input` (`fields.from`, `fields.to`: `no such wallet`, `must be a different wallet`, `must be a USD wallet, like from`; `fields.currency`), `422 insufficient_funds`, plus the idempotency errors.

---

## End-to-end walkthrough

```bash
API=http://localhost:8080
PW='correct horse battery staple'

for who in alice bob; do
  curl -s $API/v1/auth/register -H 'Content-Type: application/json' \
    -d "{\"email\": \"$who@example.com\", \"password\": \"$PW\"}" > /dev/null
done
ALICE=$(curl -s $API/v1/auth/login -d "{\"email\":\"alice@example.com\",\"password\":\"$PW\"}" | jq -r .access_token)
BOB=$(curl -s $API/v1/auth/login -d "{\"email\":\"bob@example.com\",\"password\":\"$PW\"}" | jq -r .access_token)

AW=$(curl -s $API/v1/wallets -H "Authorization: Bearer $ALICE" -d '{"currency":"USD"}' | jq -r .id)
BW=$(curl -s $API/v1/wallets -H "Authorization: Bearer $BOB" -d '{"currency":"USD"}' | jq -r .id)

curl -s $API/v1/wallets/$AW/deposits -H "Authorization: Bearer $ALICE" \
  -H "Idempotency-Key: $(uuidgen)" -d '{"amount": 5000, "currency": "USD"}'

LOC=$(curl -si $API/v1/transfers -H "Authorization: Bearer $ALICE" -H "Idempotency-Key: $(uuidgen)" \
  -d "{\"from\":\"$AW\",\"to\":\"$BW\",\"amount\":1500,\"currency\":\"USD\"}" | grep -i ^location | cut -d' ' -f2 | tr -d '\r')
sleep 1
curl -s $API$LOC -H "Authorization: Bearer $ALICE" | jq .state     # "completed"
curl -s $API/v1/wallets/$BW/balance -H "Authorization: Bearer $BOB" # 1500
```

(The services decode JSON regardless of `Content-Type`, which is why the short `curl -d` calls above work; send `Content-Type: application/json` in real clients.)

---

## Known gaps

- **Rate limiting by IP uses the TCP peer address** (`r.RemoteAddr`), not `X-Forwarded-For`. Behind a load balancer that doesn't preserve client addresses, every client shares one bucket.
- **`WriteTimeout` is 15 s**, shorter than the statement route's 1-minute deadline, so a statement download that takes longer than 15 seconds is cut off by the server.
- **Deposits are self-service** and not backed by a real funding source: treat them as a simulation of incoming bank transfers.
- **No list endpoints** for a user's wallets or transfers through the gateway, and no transfer cancellation.
- **CORS allows `GET, POST` only**, so a browser cannot preflight `DELETE /v1/webhooks/endpoints/{id}`.
- **Logout through the gateway needs a valid access token** in addition to the refresh token.
- **FX rates are the built-in development rates**; production mode refuses to start without a real provider.
