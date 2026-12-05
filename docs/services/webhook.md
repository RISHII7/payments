# Webhook service

The webhook service lets merchants stop polling. A user registers an HTTPS endpoint and the transfer events they care about; from then on, every matching event is delivered to their server as a signed `POST`, retried on a schedule that spans more than a day, and logged attempt by attempt. The user can read the delivery log and replay any delivery. Signatures follow the Standard Webhooks scheme (HMAC-SHA256 over the message ID, timestamp and body), and the outbound HTTP client refuses to connect to internal addresses, which protects the platform against server-side request forgery (SSRF).

Source: [`cmd/webhook`](../../cmd/webhook), [`internal/webhook`](../../internal/webhook), [`internal/webhook/signature`](../../internal/webhook/signature), [`db/webhook`](../../db/webhook). Receiver side: [api/webhooks.md](../api/webhooks.md) and the sample [`cmd/webhook-receiver`](tools.md#webhook-receiver).

## Contents

- [Responsibilities and boundaries](#responsibilities-and-boundaries)
- [Component diagram](#component-diagram)
- [Listeners and ports](#listeners-and-ports)
- [Routes](#routes)
- [Registering an endpoint](#registering-an-endpoint)
- [From event to delivery: fan-out](#from-event-to-delivery-fan-out)
- [The delivery worker](#the-delivery-worker)
- [Retry schedule](#retry-schedule)
- [Delivery lifecycle](#delivery-lifecycle)
- [What a receiver gets](#what-a-receiver-gets)
- [Signing](#signing)
- [SSRF protection](#ssrf-protection)
- [Delivery log and replay](#delivery-log-and-replay)
- [Database](#database)
- [Startup and shutdown](#startup-and-shutdown)
- [Readiness](#readiness)
- [Configuration](#configuration)
- [Metrics](#metrics)
- [Failure behaviour](#failure-behaviour)
- [Limitations and known gaps](#limitations-and-known-gaps)

## Responsibilities and boundaries

| Does | Never does |
|---|---|
| Store users' endpoints and their signing secrets | Show a secret again after the create response |
| Turn `TRANSFER` events into one delivery per subscribed endpoint | Follow redirects, or use an environment proxy |
| Sign, send, retry and log every delivery | Connect to link-local addresses (like the cloud metadata service), ever; or to loopback/private addresses in production |
| Let users read and replay their own deliveries | Let a user see or replay someone else's endpoint or delivery (`404`) |

## Component diagram

```mermaid
flowchart TB
    subgraph process["webhook process"]
        main["cmd/webhook/main.go"]
        mw["HTTP :8085, Observe, RequestID, AccessLog, Recover"]
        api["API, /v1/webhooks/* behind verifier.Require"]
        fanout["FanOut, durable consumer webhook on TRANSFER"]
        worker["Worker, claim due, send, record"]
        client["SSRF-safe http.Client"]
        sig["signature.Sign"]
    end
    main --> mw
    mw --> api
    nats[("NATS TRANSFER stream")] --> fanout
    fanout -->|"INSERT deliveries"| db[("webhook DB")]
    fanout -.->|wake| worker
    api --> db
    api -.->|"wake on replay"| worker
    worker --> db
    worker --> sig
    worker --> client
    client -->|"signed POST"| merchant["Merchant endpoint"]
```

## Listeners and ports

| Port | Env | Serves | Auth |
|---|---|---|---|
| `8085` | `WEBHOOK_HTTP_ADDR` | `/v1/webhooks/*`, `/healthz`, `/readyz`, `/metrics` | Bearer JWT on `/v1/*` |

The webhook service has no mTLS listener and no TLS directory; the gateway reaches it over plain HTTP inside the network (`GATEWAY_WEBHOOK_URL`).

## Routes

| Method and path | Request | Response |
|---|---|---|
| `POST /v1/webhooks/endpoints` | `{"url","event_types":[...]}` | `201` endpoint **including `secret`** (the only time it is shown) |
| `GET /v1/webhooks/endpoints` | — | `200 {"endpoints":[{"id","url","event_types","created_at"}]}` (never secrets) |
| `DELETE /v1/webhooks/endpoints/{id}` | — | `204`; its deliveries are deleted with it (`ON DELETE CASCADE`) |
| `GET /v1/webhooks/deliveries?endpoint=<id>` | — | `200 {"deliveries":[...]}`: the latest 50, newest first |
| `POST /v1/webhooks/deliveries/{id}/replay` | — | `202 {"id","state":"pending"}` |

Every route acts only on the caller's own endpoints and deliveries: someone else's is `404`, "the same, to them". Full detail: [api/rest.md](../api/rest.md).

## Registering an endpoint

Validation in [`api.go`](../../internal/webhook/api.go) and [`client.go`](../../internal/webhook/client.go):

| Field | Rule |
|---|---|
| `url` | absolute `http` or `https` URL with a host |
| | `https` only when `APP_ENV=production` |
| | no `user:password@` |
| | if the host is an IP literal, it must pass `checkAddr` (below) |
| `event_types` | one or more of `transfer.completed.v1`, `transfer.failed.v1`, `transfer.review_required.v1` |

The endpoint gets a UUIDv7 ID and a fresh secret: `whsec_` + base64 of 32 random bytes. Example response:

```json
{
  "id": "0193f1b0-6a2c-7e11-8d3f-5a4b3c2d1e0f",
  "user_id": "0193f0c1-...",
  "url": "https://shop.example/webhooks",
  "event_types": ["transfer.completed.v1", "transfer.failed.v1"],
  "secret": "whsec_q3J0...=",
  "created_at": "2026-12-06T10:00:00Z"
}
```

## From event to delivery: fan-out

[`FanOut`](../../internal/webhook/fanout.go) is a durable pull consumer named `webhook` on the `TRANSFER` stream:

| Setting | Value |
|---|---|
| Filter | `transfer.events.>` |
| `DeliverPolicy` | `DeliverNew` |
| `AckPolicy` | explicit |
| `AckWait` | 30 s |

For each message (15 s timeout, consumer span `fan out <subject>`):

```mermaid
flowchart TD
    m["TRANSFER event"] --> d{"envelope and transfer data decode?"}
    d -->|no| term["log dropping event, Term"]
    d -->|yes| p["wrap in Payload: id, type, created_at, data"]
    p --> q["FanOut SQL: INSERT one delivery per endpoint of user_id subscribed to the type, ON CONFLICT DO NOTHING"]
    q -->|error| nak["NakWithDelay 5s"]
    q -->|"n rows"| w{"n > 0?"}
    w -->|yes| wake["wake the worker"]
    w -->|no| ack["Ack"]
    wake --> ack
```

`UNIQUE (endpoint_id, event_id)` makes fan-out idempotent: the same event redelivered by NATS finds its deliveries already there and writes nothing. The `payload` column stores **the exact bytes** that will be signed and sent on every attempt.

## The delivery worker

[`Worker`](../../internal/webhook/worker.go):

```mermaid
flowchart TD
    r(["Run"]) --> dd["DeliverDue: ClaimDue up to 20"]
    dd --> send["send all claimed in parallel, context.WithoutCancel"]
    send --> rec["RecordAttempt for each"]
    rec --> full{"claimed exactly 20?"}
    full -->|yes| dd
    full -->|no| wait["wait for wake, 1s tick, or shutdown"]
    wait --> dd
```

| Setting | Value |
|---|---|
| Batch size | 20 deliveries per claim |
| Idle tick | 1 s (for retries coming due) |
| Lease | 1 minute: `ClaimDue` sets `next_attempt_at = now() + 1 minute` on claimed rows |
| Concurrency between workers | `FOR UPDATE SKIP LOCKED`: replicas share the queue |
| Crash recovery | a worker that dies holding a batch only delays it until the lease ends |

One attempt:

```mermaid
sequenceDiagram
    autonumber
    participant W as Worker
    participant DB as webhook DB
    participant M as Merchant
    W->>DB: ClaimDue, lease 1 minute
    W->>W: Sign: Webhook-Id = event ID, Webhook-Timestamp = now
    W->>M: POST url, signed headers, JSON payload
    alt 2xx within 10s
        M-->>W: 204
        W->>DB: RecordAttempt succeeded, status, ms
    else non-2xx, timeout, refused, or redirect
        M-->>W: 500 or nothing
        W->>W: retry: next wait from Schedule plus up to 10 percent jitter
        W->>DB: RecordAttempt pending with next_attempt_at, or failed
    end
```

Request headers: `Content-Type: application/json`, `User-Agent: payments-webhooks/1`, plus the three signature headers. Up to 64 KiB of the response body is read and discarded so the connection can be reused. Any `2xx` is success; anything else, including a `3xx` (redirects are never followed), is a failure. The stored `last_error` strips Go's `*url.Error` wrapper, so the merchant sees the real cause, not the method and URL they already know.

## Retry schedule

`webhook.Schedule` (overridable with `WEBHOOK_RETRY_SCHEDULE`, e.g. `5s,10s,20s` in tests):

| After attempt | Wait before the next | Cumulative (without jitter) |
|---|---|---|
| 1 | 5 s | 5 s |
| 2 | 5 min | ~5 min |
| 3 | 30 min | ~35 min |
| 4 | 2 h | ~2 h 35 min |
| 5 | 5 h | ~7 h 35 min |
| 6 | 10 h | ~17 h 35 min |
| 7 | 10 h | ~27 h 35 min |
| 8 | — | state becomes `failed` |

Eight attempts in total over "a day and a bit", "so a receiver that's down overnight still gets everything". Each wait gets up to 10% extra at random, so a receiver coming back isn't hit by every retry at once. The next attempt time is computed by the database clock (`now() + make_interval(secs => ...)`), the same clock `ClaimDue` compares against.

## Delivery lifecycle

```mermaid
stateDiagram-v2
    [*] --> pending: fan-out
    pending --> pending: attempt failed, retries left
    pending --> succeeded: 2xx
    pending --> failed: attempt 8 failed
    succeeded --> pending: replay
    failed --> pending: replay
```

## What a receiver gets

```http
POST /webhooks HTTP/1.1
Content-Type: application/json
User-Agent: payments-webhooks/1
Webhook-Id: 0193f1c2-7d3e-7a10-9c4b-2f6e8d1a0b37
Webhook-Timestamp: 1765015200
Webhook-Signature: v1,K5oZfzN95Z9UVu1EsfQmfVNQhnkZ2pj9o9NDN/H/pI4=

{"id":"0193f1c2-...","type":"transfer.completed.v1","created_at":"2026-12-06T10:00:00Z",
 "data":{"id":"...","user_id":"...","from_wallet_id":"...","to_wallet_id":"...",
         "amount":1500,"currency":"USD","state":"completed"}}
```

The envelope (`Payload`) "stays the same whatever changes inside our system". `Webhook-Id` is the **event's** ID: identical on every retry and replay, so the receiver can recognise duplicates. Receiver guidance and verification code: [api/webhooks.md](../api/webhooks.md).

## Signing

[`signature.go`](../../internal/webhook/signature/signature.go):

| Part | Value |
|---|---|
| Secret | `whsec_` + standard base64 of 32 random bytes; the HMAC key is the decoded bytes |
| Signed content | `<id>.<unix timestamp>.<raw body>` |
| Algorithm | HMAC-SHA256 |
| Header value | `v1,<standard base64 MAC>` |
| Verification | headers present; timestamp within ±5 minutes (`Tolerance`); compare against every space-separated signature in constant time (`hmac.Equal`) |
| Errors | `ErrMissingHeaders`, `ErrTimestamp`, `ErrNoMatch` |

Verify on the **raw body, before decoding anything**. Multiple signatures in one header are accepted so a secret can be rotated without downtime (the sending side has no rotation API yet).

## SSRF protection

A webhook URL is chosen by a user, so the service must never be tricked into calling something inside its own network.

```mermaid
flowchart TD
    a["Endpoint URL submitted"] --> b{"absolute http or https, no userinfo?"}
    b -->|no| x["422 invalid_input"]
    b -->|yes| c{"production and not https?"}
    c -->|yes| x
    c -->|no| d{"host is an IP literal?"}
    d -->|yes| e{"checkAddr ok?"}
    e -->|no| x
    e -->|yes| ok["stored"]
    d -->|"no, a name"| ok
    ok --> s["at every delivery: DNS resolves, dialer Control runs checkAddr on the actual IP"]
    s -->|refused| f["attempt failed, retried, eventually failed"]
    s -->|allowed| g["connect"]
```

`checkAddr` refuses:

| Address | Development | Production |
|---|---|---|
| Unspecified (`0.0.0.0`, `::`) | refused | refused |
| Link-local (`169.254.0.0/16`, `fe80::/10`, e.g. the cloud metadata service `169.254.169.254`) | refused | refused |
| Multicast | refused | refused |
| Loopback (`127.0.0.0/8`, `::1`) | allowed | refused |
| Private (`10/8`, `172.16/12`, `192.168/16`, `fc00::/7`) | allowed | refused |

IPv4-mapped IPv6 addresses are unmapped first. The check in the **dialer's `Control` hook** is the one that matters: "a check of the URL alone is fooled by a name that resolves to 10.0.0.1, or that changes after we look" (DNS rebinding). Other client hardening: total timeout 10 s ("slow is the same as down"), dial 5 s, TLS handshake 5 s, `MaxIdleConnsPerHost` 10, **no proxy from the environment** (it would connect for us, unchecked), **no redirects** (`http.ErrUseLastResponse`).

## Delivery log and replay

`GET /v1/webhooks/deliveries?endpoint=<id>` returns the latest 50 deliveries for one of the caller's endpoints: `id`, `event_id`, `event_type`, `state`, `attempts`, `last_status` (`0` = no response at all), `last_error`, `last_response_ms`, `next_attempt_at`, `created_at`.

`POST /v1/webhooks/deliveries/{id}/replay` resets the delivery to `pending`, `attempts = 0`, due now, "with the whole schedule ahead", and wakes the worker. It works whatever happened before, including after success.

## Database

Database `webhook` (owner `webhook_owner`, runtime `webhook_app`):

| Table | Purpose |
|---|---|
| `webhook_endpoints` | `id`, `user_id` (indexed), `url`, `event_types text[]`, `secret`, `created_at` |
| `webhook_deliveries` | the work queue **and** the delivery log: `endpoint_id → endpoints ON DELETE CASCADE`, `event_id`, `event_type`, `payload bytea`, `state` (`pending`/`succeeded`/`failed`), `attempts`, `next_attempt_at`, `last_status`, `last_error`, `last_response_ms`, `created_at`; `UNIQUE (endpoint_id, event_id)`; partial index `webhook_deliveries_due_idx ON (next_attempt_at) WHERE state = 'pending'` |

See [data/data-model.md](../data/data-model.md).

## Startup and shutdown

Startup ([`cmd/webhook/main.go`](../../cmd/webhook/main.go)):

1. Flags `-healthcheck`, `-migrate`; config (exit 2).
2. Logger; `-migrate` applies migrations and exits.
3. Telemetry; pool; auth public key → verifier.
4. Build the worker with `NewClient(production)` and `WEBHOOK_RETRY_SCHEDULE`.
5. NATS connect (must succeed); JetStream.
6. Probes (`postgres`, `nats`), `/metrics`, `/v1/` API behind `Require`, JSON 404.
7. Wait for the `TRANSFER` stream; start the fan-out consumer.
8. Start the worker on its **own** context ("it keeps sending while the server drains").
9. Listen on `8085`.

Shutdown:

1. `probes.Drain(WEBHOOK_DRAIN_DELAY)`.
2. `srv.Shutdown` within `WEBHOOK_SHUTDOWN_TIMEOUT`.
3. Fan-out consumer `Drain()` and wait for `Closed()`.
4. Stop the worker and wait: it finishes and records its current batch.
5. Close NATS and the pool.
6. Flush traces.

## Readiness

`/readyz` checks `postgres` and `nats`.

## Configuration

From [`cmd/webhook/config.go`](../../cmd/webhook/config.go):

| Variable | Default | Meaning | Validation |
|---|---|---|---|
| `APP_ENV` | `development` | `production` requires https and refuses private and loopback targets | |
| `WEBHOOK_HTTP_ADDR` | `:8085` | | |
| `WEBHOOK_SHUTDOWN_TIMEOUT` | `10s` | | |
| `WEBHOOK_DRAIN_DELAY` | `0` | | |
| `LOG_LEVEL` / `LOG_FORMAT` | `info` / `text` | | |
| `WEBHOOK_DATABASE_URL` | **required** | | set |
| `WEBHOOK_DB_MAX_CONNS` | `10` | | 1–100 |
| `WEBHOOK_NATS_URL` | `nats://localhost:4222` | | |
| `WEBHOOK_AUTH_PUBLIC_KEY_FILE` | **required** | | set |
| `WEBHOOK_RETRY_SCHEDULE` | `5s,5m,30m,2h,5h,10h,10h` | waits before each retry, comma-separated | each must parse as a duration |

## Metrics

| Metric | Type | Labels | Meaning |
|---|---|---|---|
| `webhook_attempts_total` | counter | `state` = `succeeded`/`pending`/`failed` | attempts, by what happened next |
| `http_request_duration_seconds` | histogram | `method`, `route`, `code` | API RED metrics |

## Failure behaviour

| Failure | Effect |
|---|---|
| Merchant down | Retried on the schedule for ~27.5 h, then `failed`; replayable |
| Merchant slow (> 10 s) | Counts as a failure |
| Webhook service crashes mid-batch | Claimed deliveries are retried after their 1-minute lease |
| NATS down | Not ready; the durable consumer resumes from where it was |
| Postgres down | Not ready; fan-out naks (retry in 5 s); the worker logs and retries |
| Undecodable event | Dropped with `Term` (retrying can't fix it) |

## Limitations and known gaps

- Only transfer events can be subscribed to; wallet events (deposits, conversions) are not offered.
- Secrets are stored in plaintext in `webhook_endpoints.secret`; there is no secret rotation endpoint (the verifier already accepts multiple signatures).
- No endpoint update (change URL or event types): delete and recreate.
- The delivery log shows only the latest 50 per endpoint, without pagination.
- No metric for queue depth or age of the oldest pending delivery.
- Delivery `failed` sends no notification to the user.
- Fan-out uses `DeliverNew`: events published before the consumer first existed are never delivered.
