# Notification service

The notification service tells users what happened to their money. Nobody calls it: it reacts to the events the transfer and wallet services publish on NATS JetStream, writes one email per event to the right user, and sends it through SMTP (Mailpit in development). It is **idempotent**: an event delivered twice, or replayed from the dead-letter table, never produces a second email. Messages that keep failing are retried with exponential backoff and then parked in a `dead_letters` table, from which an operator can replay them once the cause is fixed.

Source: [`cmd/notification`](../../cmd/notification), [`internal/notification`](../../internal/notification), [`db/notification`](../../db/notification).

## Contents

- [Responsibilities and boundaries](#responsibilities-and-boundaries)
- [Component diagram](#component-diagram)
- [Listeners and ports](#listeners-and-ports)
- [What it consumes](#what-it-consumes)
- [Which emails it sends](#which-emails-it-sends)
- [Processing one message](#processing-one-message)
- [Exactly one email per event](#exactly-one-email-per-event)
- [Retries and dead letters](#retries-and-dead-letters)
- [Replaying dead letters](#replaying-dead-letters)
- [Finding a user's address](#finding-a-users-address)
- [Sending email](#sending-email)
- [Database](#database)
- [Startup and shutdown](#startup-and-shutdown)
- [Readiness](#readiness)
- [Configuration](#configuration)
- [Metrics and traces](#metrics-and-traces)
- [Failure behaviour](#failure-behaviour)
- [Limitations and known gaps](#limitations-and-known-gaps)

## Responsibilities and boundaries

| Does | Never does |
|---|---|
| Consume `TRANSFER` and `WALLET` events with durable pull consumers | Create the streams: the publishers create them |
| Compose and send one email per relevant event | Send twice for the same event ID |
| Look up email addresses from the auth service, over mTLS | Read addresses from events: events carry only user IDs |
| Keep a record of sent notifications and dead letters | Serve any API: its HTTP port has probes and metrics only |

## Component diagram

```mermaid
flowchart TB
    subgraph process["notification process"]
        main["cmd/notification/main.go"]
        http["HTTP :8084, /healthz /readyz /metrics, else 404"]
        c1["durable consumer notification, on TRANSFER, transfer.events.>"]
        c2["durable consumer notification, on WALLET, wallet.events.transfer.completed.v1"]
        notifier["Notifier, handle, process, Notify, backoff, deadLetter, Replay"]
        compose["compose: event to Message"]
        store["Store, Deliver, DeadLetter, DeadLetters, Replayed"]
        users["CachedUsers, 1 minute, over AuthUsers"]
        smtp["SMTP sender"]
    end
    nats[("NATS JetStream")] --> c1
    nats --> c2
    c1 --> notifier
    c2 --> notifier
    notifier --> compose
    notifier --> users
    notifier --> store
    store --> smtp
    users -->|"HTTPS mTLS, cert notification"| auth["auth :9082, GET /internal/users/{id}"]
    smtp -->|SMTP| mail["Mailpit :1025 or a mail server"]
    store --> db[("notification DB, notifications, dead_letters")]
    main --> http
```

## Listeners and ports

| Port | Env | Serves | Auth |
|---|---|---|---|
| `8084` | `NOTIFICATION_HTTP_ADDR` | `/healthz`, `/readyz`, `/metrics`; every other path is a JSON `404` | none |

It has no internal mTLS listener: it is a **client** of mTLS (to auth), not a server.

## What it consumes

Both consumers are created by [`Notifier.Consume`](../../internal/notification/consume.go), named `notification`, one per stream:

| Stream | Filter subject | Event types handled |
|---|---|---|
| `TRANSFER` | `transfer.events.>` | `transfer.completed.v1`, `transfer.failed.v1`, `transfer.review_required.v1` |
| `WALLET` | `wallet.events.transfer.completed.v1` | `wallet.transfer.completed.v1` |

Consumer configuration:

| Setting | Value | Why |
|---|---|---|
| `Durable` | `notification` | lives on the server; survives restarts; shared by all replicas |
| `DeliverPolicy` | `DeliverNew` | "no emails about last month" when the consumer is first created |
| `AckPolicy` | explicit | a message is done only when acknowledged |
| `AckWait` | 30 s | unacknowledged messages are redelivered |
| `MaxDeliver` | `MaxAttempts` = 5 | the server stops after 5 deliveries |
| `MaxAckPending` | 100 | messages in flight at once, across every instance |

Before creating a consumer, `natsx.WaitForStream` waits (polling every second) for the stream to exist, because in Kubernetes services start in no particular order.

## Which emails it sends

[`compose`](../../internal/notification/message.go) maps an event to a message:

| Event | Recipient | Subject | Body |
|---|---|---|---|
| `transfer.completed.v1` | the sender (`user_id`) | `You sent 15.00 USD` | `Your transfer went through. Transfer ID: <id>` |
| `transfer.review_required.v1` | the sender | `Your transfer of 1500.00 USD is being reviewed` | `The money is set aside while we check it. We'll email you when it's decided.` |
| `transfer.failed.v1` | the sender | `Your transfer of 15.00 USD didn't go through` | `Reason: <failure_reason>. Nothing left your wallet.` |
| `wallet.transfer.completed.v1` | the receiver (`to.owner_id`) | `You received 15.00 USD` | `It's in your wallet, ready to spend.` |
| anything else | — | ignored (acknowledged, nothing sent) | |

A completed saga therefore produces two emails: the sender's "You sent" (from the transfer event) and the receiver's "You received" (from the wallet's capture event). Amounts are formatted as `amount/100` with two decimals, except JPY which has no minor unit.

## Processing one message

```mermaid
sequenceDiagram
    autonumber
    participant N as NATS
    participant H as Notifier.handle
    participant U as CachedUsers
    participant A as auth :9082
    participant DB as notification DB
    participant S as SMTP
    N->>H: message, delivery n
    H->>H: context 15s, span 'process subject' continuing the relay's trace
    H->>H: decode envelope, permanent if bad JSON or nil ID
    H->>H: compose, skip if not interesting
    H->>U: Email(user)
    U->>A: GET /internal/users/{id} on a cache miss
    A-->>U: email
    H->>DB: BEGIN, INSERT notifications ON CONFLICT DO NOTHING
    alt row inserted
        H->>S: send email
        alt sent
            H->>DB: COMMIT
            H->>N: Ack
        else SMTP error
            H->>DB: ROLLBACK
            H->>N: Nak with delay, or dead letter
        end
    else already there
        H->>DB: COMMIT, nothing sent
        H->>N: Ack
    end
```

Each delivery runs with a 15 s timeout (half the 30 s `AckWait`), and its log lines carry `stream`, `seq` and `delivery`.

## Exactly one email per event

[`Store.Deliver`](../../internal/notification/store.go) records the message and calls `send` **inside one database transaction**:

1. `INSERT INTO notifications (event_id, ...) ON CONFLICT (event_id) DO NOTHING`. Zero rows means the event was handled before: commit, send nothing, return `false` ("already sent, skipping").
2. Otherwise the new row is locked until commit, so the same event delivered twice **at the same time** makes the second delivery wait here and then find the row.
3. Send the email. If sending fails, the transaction rolls back and the row disappears, so a retry can send.
4. Commit.

The event's ID (a UUIDv7 from the publisher) is the primary key of `notifications`, which is what makes the consumer idempotent. The email's `Message-ID` header is also `<event_id@payments.example>`, so a mail system that sees the same ID twice can drop the copy. `TestNotifyOnce` covers duplicates and concurrent deliveries.

## Retries and dead letters

```mermaid
flowchart TD
    p["process message"] --> ok{"error?"}
    ok -->|no| ack["Ack"]
    ok -->|yes| perm{"PermanentError?"}
    perm -->|no| last{"delivery < MaxAttempts 5?"}
    last -->|yes| nak["NakWithDelay backoff"]
    last -->|no| dl
    perm -->|yes| dl["INSERT dead_letters"]
    dl -->|stored| term["deadLetters counter +1, Term"]
    dl -->|"insert failed"| nak2["Nak: let the server try again"]
```

| Error | Permanent? |
|---|---|
| Message isn't valid JSON, or has no event ID | yes |
| Event `data` doesn't decode | yes |
| Auth says `404` for the user | yes |
| SMTP `5xx` reply (e.g. no such mailbox) | yes |
| Auth unreachable or non-404 error, SMTP down or `4xx`, database error | no: retried |

Backoff: `d = min(Backoff << min(delivery-1, 16), 1 minute)` with `Backoff = 1s`, then a random value in `[d/2, d]`. So about 0.5–1 s, 1–2 s, 2–4 s, 4–8 s before the fifth and last delivery.

A dead letter stores the stream, the stream sequence, the subject, the **raw payload exactly as it arrived** (it might not even decode), the error text and the number of deliveries; `(stream, seq)` is the primary key. `Term` tells JetStream to stop redelivering.

## Replaying dead letters

```bash
make dead-letters          # what we gave up on, and why
make replay-dead-letters   # after fixing the cause: send them again
```

`-replay-dead-letters` makes the binary run [`Notifier.Replay`](../../internal/notification/consume.go) and exit, **without** connecting to NATS: it lists dead letters where `replayed_at IS NULL` (oldest first), runs each payload through the same `process` path, and marks the successful ones `replayed_at = now()`. Failures stay for next time. Because `Notify` is idempotent, replaying never sends an email twice.

## Finding a user's address

| Layer | Behaviour |
|---|---|
| [`AuthUsers`](../../internal/notification/users.go) | `GET {NOTIFICATION_AUTH_URL}/internal/users/{id}` with an `http.Client` whose transport presents the `notification` certificate and expects the server name `auth`; 5 s timeout; `otelhttp` transport, so the call is a span and carries trace context. `200` → email; `404` → permanent error; anything else → transient |
| [`CachedUsers`](../../internal/notification/cache.go) | In-memory map with a 1-minute TTL per address. Errors are never cached. When it reaches 10 000 entries it is cleared and starts over. The auth call is made without holding the lock, so one slow call doesn't stall others. A changed address is picked up within a minute |

## Sending email

[`SMTP`](../../internal/notification/sender.go) dials `NOTIFICATION_SMTP_ADDR`, sets the connection deadline from the context (net/smtp knows nothing about contexts), and sends from `no-reply@payments.example`:

```
From: Payments <no-reply@payments.example>
To: alice@example.com
Subject: You sent 15.00 USD
Message-ID: <0193f1a2-...@payments.example>
Date: Sun, 06 Dec 2026 10:00:00 +0000
Content-Type: text/plain; charset=utf-8

Your transfer went through. Transfer ID: 0193f0c1-...
```

Each send is a client span `smtp send`. In development every email lands in Mailpit's inbox at <http://localhost:8025>.

## Database

Database `notification` (owner `notification_owner`, runtime `notification_app`):

| Table | Key | Purpose |
|---|---|---|
| `notifications` | `event_id` | one row per event we notified someone about: `user_id`, `recipient`, `subject`, `sent_at` |
| `dead_letters` | `(stream, seq)` | messages we gave up on: `subject`, `payload bytea`, `error`, `deliveries`, `failed_at`, `replayed_at` |

See [data/data-model.md](../data/data-model.md).

## Startup and shutdown

Startup ([`cmd/notification/main.go`](../../cmd/notification/main.go)):

1. Flags `-replay-dead-letters`, `-healthcheck`, `-migrate`; config (exit 2).
2. Logger; `-migrate` applies migrations and exits.
3. Telemetry; Postgres pool.
4. mTLS certificates; build the notifier: store, cached auth users (1 min), SMTP sender.
5. With `-replay-dead-letters`: replay, close the pool, log `dead letters replayed sent=<n>`, exit.
6. NATS connect (must succeed); JetStream.
7. Probes (`postgres`, `nats`), `/metrics`, JSON 404.
8. For each stream, wait for it and start the durable consumer.
9. Listen on `8084`.

Shutdown:

1. `probes.Drain(NOTIFICATION_DRAIN_DELAY)`.
2. `srv.Shutdown` within `NOTIFICATION_SHUTDOWN_TIMEOUT`.
3. For each consumer: `Drain()` (stop pulling, finish the messages already received) and wait for `Closed()`. "One that's cut short is delivered again, later: at least once."
4. Close NATS and the pool.
5. Flush traces.

## Readiness

`/readyz` checks `postgres` and `nats` (`nc.IsConnected()`): its work arrives through NATS, so here NATS is part of being ready (unlike the wallet and transfer services).

## Configuration

From [`cmd/notification/config.go`](../../cmd/notification/config.go):

| Variable | Default | Meaning | Validation |
|---|---|---|---|
| `APP_ENV` | `development` | | |
| `NOTIFICATION_HTTP_ADDR` | `:8084` | probes and metrics | |
| `NOTIFICATION_SHUTDOWN_TIMEOUT` | `10s` | | |
| `NOTIFICATION_DRAIN_DELAY` | `0` | | |
| `LOG_LEVEL` / `LOG_FORMAT` | `info` / `text` | | |
| `NOTIFICATION_DATABASE_URL` | **required** | | set |
| `NOTIFICATION_DB_MAX_CONNS` | `10` | | 1–100 |
| `NOTIFICATION_NATS_URL` | `nats://localhost:4222` | | |
| `NOTIFICATION_AUTH_URL` | `https://localhost:9082` | auth's internal mTLS port | |
| `NOTIFICATION_SMTP_ADDR` | `localhost:1025` | Mailpit in development | |
| `NOTIFICATION_TLS_DIR` | `secrets/tls/notification` | | |

## Metrics and traces

| Metric | Type | Meaning |
|---|---|---|
| `notification_dead_letters_total` | counter | messages given up on; "should stay at zero. When it moves, someone should look." Shown on the Grafana dashboard |
| `http_request_duration_seconds` | histogram | probe traffic is excluded, so mostly empty |

Traces: each delivery is a consumer span `process <subject>`, a child of the outbox relay's `publish` span (trace context travels in NATS headers), so a transfer's trace runs from the client's request through the saga to the email. Retries show up as separate spans.

## Failure behaviour

| Failure | Effect |
|---|---|
| SMTP down | Transient: retried up to 5 deliveries, then dead-lettered; replay later |
| Auth down | Transient (unless cached): same as above |
| User deleted | Permanent: dead letter |
| Bad event payload | Permanent: dead letter with the raw bytes |
| NATS down | Not ready; consumers resume where they left off (durable) when NATS returns |
| Postgres down | Not ready; deliveries fail transiently |
| Crash after sending, before commit | Row rolled back; the event is redelivered and the email sent again: the rare at-least-once case, softened by the stable `Message-ID` |

## Limitations and known gaps

- Plain-text emails only, in English, with no templates or user preferences (no opt-out).
- SMTP without TLS or authentication: fine for Mailpit, not for a real provider; the code comment notes production would use an email provider's API.
- Money formatting assumes two decimals for every currency except JPY.
- No emails for deposits, conversions or wallet creation (those events are not consumed).
- `MaxDeliver` on the server and `MaxAttempts` in code must stay equal (both come from `n.MaxAttempts`).
