# Webhooks Integration Guide

Webhooks let your server hear about your transfers the moment they finish, without polling. You register an HTTPS endpoint and choose event types; Payments POSTs a signed JSON message to it for every matching event, retries for about a day if your server is down, keeps a delivery log you can read, and lets you replay any delivery. Signatures follow the [Standard Webhooks](https://www.standardwebhooks.com/) scheme: HMAC-SHA256 over the message ID, timestamp and body. This guide covers registration, the payload, verifying signatures in Go, Node.js and Python, handling duplicates, the retry schedule, the delivery log, URL rules, and the example receiver in this repository.

## Contents

- [How it works](#how-it-works)
- [1. Register an endpoint](#1-register-an-endpoint)
- [2. Event types](#2-event-types)
- [3. What you receive](#3-what-you-receive)
- [4. Verify the signature](#4-verify-the-signature)
- [5. Handle each event once](#5-handle-each-event-once)
- [6. Respond quickly](#6-respond-quickly)
- [Retries](#retries)
- [Delivery log and replay](#delivery-log-and-replay)
- [Endpoint URL rules and SSRF protection](#endpoint-url-rules-and-ssrf-protection)
- [The example receiver](#the-example-receiver)
- [Service internals](#service-internals)
- [Checklist](#checklist)
- [Known gaps](#known-gaps)

Related: API details in [rest.md](rest.md#webhooks), event schemas in [events.md](events.md), service design in [../services/webhook.md](../services/webhook.md).

---

## How it works

```mermaid
sequenceDiagram
    participant T as "transfer service"
    participant JS as "NATS TRANSFER stream"
    participant F as "webhook fan-out"
    participant DB as "webhook DB"
    participant W as "delivery worker"
    participant M as "your server"
    T->>JS: transfer.completed.v1 via outbox
    JS->>F: durable consumer webhook
    F->>DB: one delivery per matching endpoint of the sender
    F->>W: wake
    W->>DB: claim due deliveries, lease 1 min
    W->>M: POST signed JSON, 10 s timeout
    alt 2xx
        M-->>W: 204
        W->>DB: state succeeded
    else error, timeout or non-2xx
        M-->>W: 503
        W->>DB: attempts + 1, next attempt per schedule
    end
```

Webhooks are sent for transfers **you send**: deliveries are fanned out to the endpoints of the transfer's `user_id`, the sender.

## 1. Register an endpoint

```bash
curl -s https://api.payments.example/v1/webhooks/endpoints \
  -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' \
  -d '{"url": "https://shop.example/webhooks", "event_types": ["transfer.completed.v1", "transfer.failed.v1"]}'
```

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

**Store `secret` now.** It is shown only in this response; listing endpoints never returns it. It is `whsec_` followed by 32 random bytes in standard base64. You can register several endpoints; each has its own secret. To stop deliveries, `DELETE /v1/webhooks/endpoints/{id}` (this also deletes its delivery log).

## 2. Event types

| Event type | Sent when | `data.state` |
|---|---|---|
| `transfer.completed.v1` | The receiver has the money | `completed` |
| `transfer.failed.v1` | The transfer ended and nothing moved: refused up front, or the held money was returned | `failed` or `reversed` |
| `transfer.review_required.v1` | The money is held while a person reviews the transfer | `in_review` |

Subscribe to at least one; unknown types are refused (`422 invalid_input`).

## 3. What you receive

```http
POST /webhooks HTTP/1.1
Host: shop.example
Content-Type: application/json
User-Agent: payments-webhooks/1
Webhook-Id: 0193a8f7-5e6f-7a80-9b1c-2d3e4f5a6b7c
Webhook-Timestamp: 1796548860
Webhook-Signature: v1,3ZqTn9k1a0mC8zJ7yJbKcY3S0Y3o0iT1gq1v5S8wXxA=

{"id":"0193a8f7-5e6f-7a80-9b1c-2d3e4f5a6b7c","type":"transfer.completed.v1","created_at":"2026-12-06T09:21:00.398Z","data":{"id":"0193a8f7-4d5e-7f60-8172-8394a5b6c7d8","user_id":"0193a8f2-6b1c-7d2e-9f30-4a5b6c7d8e9f","from_wallet_id":"0193a8f3-1d2e-7f40-8a9b-0c1d2e3f4a5b","to_wallet_id":"0193a8f3-9e8d-7c6b-8a59-483726150493","amount":1500,"currency":"USD","state":"completed"}}
```

| Header | Meaning |
|---|---|
| `Webhook-Id` | The event's ID. **Identical on every retry and every replay**: your deduplication key. |
| `Webhook-Timestamp` | Unix seconds when this attempt was signed. Changes on each attempt. |
| `Webhook-Signature` | One or more space-separated signatures, each `v1,<base64 HMAC-SHA256>`. |
| `Content-Type` | `application/json` |
| `User-Agent` | `payments-webhooks/1` |

Body (the envelope stays stable whatever changes inside Payments):

| Field | Type | Meaning |
|---|---|---|
| `id` | UUID | Event ID, same as `Webhook-Id` |
| `type` | string | Event type |
| `created_at` | timestamp | When the event happened |
| `data` | object | The transfer: `id`, `user_id`, `from_wallet_id`, `to_wallet_id`, `amount` (minor units), `currency`, `state`, `failure_reason` (only when failed) |

The bytes are fixed when the delivery is created and are sent identically on every attempt.

## 4. Verify the signature

Always verify **before** parsing or trusting anything, using the **raw request body** exactly as received (not a re-serialized JSON object).

```mermaid
flowchart TB
    S["request received"] --> H{"Webhook-Id, Timestamp, Signature present?"}
    H -- no --> X1["reject 401: missing headers"]
    H -- yes --> T{"timestamp an integer within 5 min of now?"}
    T -- no --> X2["reject 401: replay or clock skew"]
    T -- yes --> K["key = base64 decode of secret after whsec_"]
    K --> M["expected = v1, + base64 of HMAC-SHA256 key, id.timestamp.body"]
    M --> C{"any listed signature equal, constant time?"}
    C -- no --> X3["reject 401: no signature matches"]
    C -- yes --> D{"Webhook-Id seen before?"}
    D -- yes --> OK1["respond 2xx, do nothing"]
    D -- no --> Q["record id, enqueue work, respond 2xx"]
```

The signed content is the three values joined by dots, with the body appended raw:

```
signed_content = "<Webhook-Id>.<Webhook-Timestamp>.<raw body bytes>"
signature      = "v1," + base64std( HMAC_SHA256( key = base64std_decode(secret without "whsec_"), signed_content ) )
```

| Rule | Value | Why |
|---|---|---|
| Algorithm | HMAC-SHA256 | |
| Key | Base64-decoded bytes after `whsec_` (not the string itself) | |
| Tolerance | ±5 minutes (`signature.Tolerance`) | Stops replay of captured messages |
| Comparison | Constant time | A byte-by-byte `==` leaks how many bytes matched |
| Multiple signatures | Accept if **any** space-separated signature matches | Lets secrets be rotated without downtime |

### Go

Use the package Payments itself uses, [`internal/webhook/signature`](../../internal/webhook/signature/signature.go) (copy it if you can't import an `internal` package):

```go
body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
if err != nil {
    http.Error(w, "body too large", http.StatusRequestEntityTooLarge)
    return
}
if err := signature.Verify(r.Header, secret, body, time.Now()); err != nil {
    // signature.ErrMissingHeaders, ErrTimestamp or ErrNoMatch
    http.Error(w, "invalid signature", http.StatusUnauthorized)
    return
}
```

Equivalent standalone code:

```go
func verify(h http.Header, secret string, body []byte, now time.Time) error {
    id, ts, sigs := h.Get("Webhook-Id"), h.Get("Webhook-Timestamp"), h.Get("Webhook-Signature")
    if id == "" || ts == "" || sigs == "" {
        return errors.New("missing headers")
    }
    sec, err := strconv.ParseInt(ts, 10, 64)
    if err != nil {
        return errors.New("bad timestamp")
    }
    if d := now.Sub(time.Unix(sec, 0)); d > 5*time.Minute || d < -5*time.Minute {
        return errors.New("timestamp outside tolerance")
    }
    key, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(secret, "whsec_"))
    if err != nil {
        return err
    }
    mac := hmac.New(sha256.New, key)
    fmt.Fprintf(mac, "%s.%d.", id, sec)
    mac.Write(body)
    want := "v1," + base64.StdEncoding.EncodeToString(mac.Sum(nil))
    for _, sig := range strings.Fields(sigs) {
        if hmac.Equal([]byte(sig), []byte(want)) {
            return nil
        }
    }
    return errors.New("no signature matches")
}
```

### Node.js

```js
import crypto from 'node:crypto';
import express from 'express';

const SECRET = process.env.WEBHOOK_SECRET;

function verify(headers, rawBody, now = Date.now()) {
  const id = headers['webhook-id'];
  const ts = headers['webhook-timestamp'];
  const sigs = headers['webhook-signature'];
  if (!id || !ts || !sigs) throw new Error('missing headers');
  const sec = Number(ts);
  if (!Number.isInteger(sec) || Math.abs(now / 1000 - sec) > 300) throw new Error('timestamp');
  const key = Buffer.from(SECRET.replace(/^whsec_/, ''), 'base64');
  const mac = crypto.createHmac('sha256', key).update(`${id}.${sec}.`).update(rawBody).digest('base64');
  const want = Buffer.from(`v1,${mac}`);
  for (const sig of sigs.split(' ')) {
    const got = Buffer.from(sig);
    if (got.length === want.length && crypto.timingSafeEqual(got, want)) return;
  }
  throw new Error('no signature matches');
}

const app = express();
// The raw body: never verify a re-serialized object.
app.post('/webhooks', express.raw({ type: 'application/json', limit: '1mb' }), (req, res) => {
  try {
    verify(req.headers, req.body);
  } catch {
    return res.sendStatus(401);
  }
  const event = JSON.parse(req.body);
  // dedupe on req.headers['webhook-id'], enqueue, then:
  res.sendStatus(204);
});
app.listen(8090);
```

### Python

```python
import base64, hashlib, hmac, os, time

SECRET = os.environ["WEBHOOK_SECRET"]

def verify(headers, raw_body: bytes, now: float | None = None) -> None:
    msg_id = headers.get("Webhook-Id")
    ts = headers.get("Webhook-Timestamp")
    sigs = headers.get("Webhook-Signature")
    if not (msg_id and ts and sigs):
        raise ValueError("missing headers")
    sec = int(ts)
    if abs((now or time.time()) - sec) > 300:
        raise ValueError("timestamp outside tolerance")
    key = base64.b64decode(SECRET.removeprefix("whsec_"))
    mac = hmac.new(key, f"{msg_id}.{sec}.".encode() + raw_body, hashlib.sha256).digest()
    want = "v1," + base64.b64encode(mac).decode()
    if not any(hmac.compare_digest(sig, want) for sig in sigs.split()):
        raise ValueError("no signature matches")

# Flask
from flask import Flask, request
app = Flask(__name__)

@app.post("/webhooks")
def webhooks():
    try:
        verify(request.headers, request.get_data())
    except ValueError:
        return "", 401
    event = request.get_json()
    # dedupe on request.headers["Webhook-Id"], enqueue, then:
    return "", 204
```

Because the scheme is Standard Webhooks, the official `standardwebhooks` libraries can also verify these messages.

## 5. Handle each event once

Delivery is **at least once**: a lost response, a timeout after you processed the event, or a manual replay all send the same event again, with the same `Webhook-Id`.

| Do | Don't |
|---|---|
| Store processed `Webhook-Id`s with a unique constraint, in the same transaction as your side effect | Assume one delivery per event |
| Return 2xx for a duplicate (it is a success: stop sending it) | Return an error for a duplicate (it will be retried for a day) |
| Use `data.state` to decide what happened | Assume order: deliveries are sent concurrently and retried independently, so after a failure, a transfer's `review_required` can arrive after its `completed` |

## 6. Respond quickly

| Rule | Value |
|---|---|
| Success | Any `2xx` status. The body is ignored (up to 64 KiB is read and discarded so the connection can be reused). |
| Whole-request timeout | 10 s, including connecting, TLS and reading headers ("slow is the same as down") |
| Connect timeout | 5 s; TLS handshake 5 s |
| Redirects | **Not followed.** A `3xx` counts as a failure. Register the final URL. |
| Proxies | None: the environment's HTTP proxy settings are ignored |

Acknowledge immediately and do the real work on a queue.

## Retries

Every failed attempt (connection error, timeout, non-2xx) is retried on a fixed schedule ([`webhook.Schedule`](../../internal/webhook/worker.go)), with up to **10% extra random delay** so that, when your server comes back, retries arrive spread out:

| Attempt | Wait before it | Cumulative (approx.) |
|---:|---|---|
| 1 | immediately | 0 |
| 2 | 5 s | 5 s |
| 3 | 5 min | 5 min |
| 4 | 30 min | 35 min |
| 5 | 2 h | 2 h 35 min |
| 6 | 5 h | 7 h 35 min |
| 7 | 10 h | 17 h 35 min |
| 8 | 10 h | 27 h 35 min |
| — | after attempt 8 fails | `state = failed`, no more attempts |

So a receiver that's down overnight still gets everything. Operators can change the schedule with `WEBHOOK_RETRY_SCHEDULE` (comma-separated durations, e.g. `1s,2s,5s` for tests). A failed delivery can still be [replayed](#delivery-log-and-replay).

```mermaid
stateDiagram-v2
    [*] --> pending: event fanned out
    pending --> succeeded: 2xx
    pending --> pending: failure, attempts within schedule
    pending --> failed: failure after the last retry
    succeeded --> pending: replay
    failed --> pending: replay
```

## Delivery log and replay

```bash
# The 50 most recent deliveries to one endpoint.
curl -s "https://api.payments.example/v1/webhooks/deliveries?endpoint=$ENDPOINT" -H "Authorization: Bearer $TOKEN"

# Send one again, from scratch.
curl -s -X POST "https://api.payments.example/v1/webhooks/deliveries/$DELIVERY/replay" -H "Authorization: Bearer $TOKEN"
```

Each log entry shows `state`, `attempts`, `last_status` (`0` = no HTTP response), `last_error`, `last_response_ms`, `next_attempt_at` and `created_at`. Replay resets the delivery to `pending` with zero attempts, due now, with the whole schedule ahead; it's sent with the same `Webhook-Id` and body (and a fresh timestamp and signature). See [rest.md](rest.md#webhooks) for full responses.

## Endpoint URL rules and SSRF protection

A webhook makes Payments open connections to URLs that users choose, so the service refuses anything that could reach its own network ([`client.go`](../../internal/webhook/client.go)).

| Rule | Development | Production (`APP_ENV=production`) |
|---|---|---|
| Absolute URL with a host, scheme `http` or `https` | required | required |
| Scheme | `http` or `https` | `https` only |
| `user:password@` in the URL | refused | refused |
| Unspecified (`0.0.0.0`, `::`), link-local (`169.254.0.0/16`, e.g. the cloud metadata service `169.254.169.254`, `fe80::/10`), multicast | refused | refused |
| Loopback (`127.0.0.0/8`, `::1`), private (`10/8`, `172.16/12`, `192.168/16`, `fc00::/7`) | allowed (so `host.docker.internal` works) | refused |

```mermaid
flowchart LR
    R["register URL"] --> C1{"checkURL: scheme, userinfo, IP literal"}
    C1 -- bad --> E["422 invalid_input"]
    C1 -- ok --> S["stored"]
    S --> D["delivery: DNS resolves the name"]
    D --> C2{"dialer Control: check the actual IP"}
    C2 -- internal --> F["attempt fails, retried, logged"]
    C2 -- ok --> P["POST"]
```

Two layers: the URL is checked at registration, and **every connection** is checked again at dial time, on the resolved IP, so a hostname that resolves to `10.0.0.1`, or changes after registration (DNS rebinding), is still blocked. IPv4-mapped IPv6 addresses are unmapped first.

## The example receiver

[`cmd/webhook-receiver`](../../cmd/webhook-receiver/main.go) is a minimal merchant server: it reads at most 1 MiB, verifies the signature before decoding anything, skips duplicate `Webhook-Id`s (in memory; a real receiver uses its database), logs the event and answers `204` at once.

```bash
# Terminal 1: the receiver, with the secret from registration.
WEBHOOK_SECRET=whsec_... go run ./cmd/webhook-receiver     # listens on :8090

# Terminal 2: register http://host.docker.internal:8090/webhooks (see api/webhooks.http),
# then make a transfer (api/transfers.http).
```

Output:

```
verified 0193a8f7-5e6f-7a80-9b1c-2d3e4f5a6b7c: transfer.completed.v1, 1500 USD
duplicate 0193a8f7-5e6f-7a80-9b1c-2d3e4f5a6b7c: already handled, skipping
rejected: signature: no signature matches
```

[`api/webhooks.http`](../../api/webhooks.http) also sends a forged webhook straight to the receiver (rejected) and tries to register the metadata service URL (refused).

## Service internals

| Component | Behaviour |
|---|---|
| Fan-out ([`fanout.go`](../../internal/webhook/fanout.go)) | Durable consumer `webhook` on `TRANSFER`; one `webhook_deliveries` row per endpoint of the sender subscribed to the type; `ON CONFLICT (endpoint_id, event_id) DO NOTHING` |
| Worker ([`worker.go`](../../internal/webhook/worker.go)) | Every second, or when woken, claims up to 20 due deliveries with `FOR UPDATE SKIP LOCKED` and a one-minute lease, sends them concurrently, records each attempt; a full batch loops immediately |
| Scaling | Any number of webhook replicas share the work through `SKIP LOCKED` |
| Shutdown | A claimed batch is always finished and recorded; otherwise it would wait for its lease |
| Metric | `webhook_attempts_total{state="succeeded"|"pending"|"failed"}` |

## Checklist

- [ ] Endpoint is `https`, publicly reachable, no redirects.
- [ ] Secret stored securely, never logged.
- [ ] Raw body used for verification; constant-time comparison; 5-minute tolerance.
- [ ] Deduplicate on `Webhook-Id` with a unique constraint.
- [ ] Respond `2xx` within a second or two; process asynchronously.
- [ ] Alert on `state = failed` in the delivery log; replay after fixing.

## Known gaps

- **No secret rotation API.** Verifiers accept multiple signatures, but the service signs with one secret and there is no endpoint to roll it; delete and re-register instead.
- **Only the sender's endpoints get events**; there are no webhooks for money received, deposits or conversions.
- **Secrets are stored in plaintext** in the webhook database (they are needed to sign).
- **No endpoint update** (change URL or event types): delete and re-create.
- **No per-endpoint disable after repeated failure**; every event is retried through the full schedule.
