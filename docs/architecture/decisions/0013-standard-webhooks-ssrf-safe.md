# 0013. Sign webhooks per Standard Webhooks and deliver them SSRF-safely

**Status:** Accepted

This record explains how merchants can trust that a webhook came from us, and how we stop merchants' URLs from being used to reach our own network.

## Contents

- [Context](#context)
- [Decision](#decision)
- [Consequences](#consequences)

## Context

Webhooks are HTTP requests to URLs that users choose. Two threats follow. Receivers must be able to tell our requests from forgeries and replays. And a user can register a URL that points inside our network, like the cloud metadata service at `169.254.169.254`, or a hostname that resolves to `10.0.0.1`, or changes after we check it, to make our servers attack ourselves (server-side request forgery). Receivers are also often down, so delivery must be durable and retried for a long time.

## Decision

**Signing** ([signature.go](../../../internal/webhook/signature/signature.go)), following the Standard Webhooks scheme:

- A per-endpoint secret `whsec_<base64 of 32 random bytes>`, shown once at creation.
- Headers `Webhook-Id` (the event ID, stable across retries and replays), `Webhook-Timestamp` (Unix seconds), `Webhook-Signature: v1,<base64 HMAC-SHA256 of "id.timestamp.body">`.
- Verification on the raw body, before parsing; 5-minute tolerance; constant-time comparison; several space-separated signatures accepted, for secret rotation.

**SSRF protection** ([client.go](../../../internal/webhook/client.go)):

- At registration: absolute `http`/`https` URL, no userinfo; in production `https` only; literal IPs checked.
- At **every** connection: the dialer's `Control` hook checks the resolved address. Always refused: unspecified, link-local (metadata service), multicast. In production also refused: loopback and private ranges.
- No proxy from the environment (it would connect for us, unchecked); redirects are failures; 10 s total timeout; 5 s TLS handshake.

**Durable delivery** ([fanout.go](../../../internal/webhook/fanout.go), [worker.go](../../../internal/webhook/worker.go)): one `webhook_deliveries` row per event per endpoint (unique), exact payload bytes stored; workers claim 20 at a time with a 1-minute lease and `SKIP LOCKED`; retries after 5s, 5m, 30m, 2h, 5h, 10h, 10h with up to 10% jitter; a delivery log and manual replay.

```mermaid
flowchart TB
    U["user registers URL"] --> V1{"checkURL: scheme, userinfo, literal IP"}
    V1 -->|"bad"| E422["422 invalid_input"]
    V1 -->|"ok"| ST[("webhook_endpoints")]
    EV["transfer event"] --> FO["fan out"] --> DQ[("webhook_deliveries")]
    DQ --> WK["worker"]
    WK --> DNS["resolve host"]
    DNS --> V2{"dialer Control:, resolved IP allowed?"}
    V2 -->|"no"| FAIL["attempt fails, retried"]
    V2 -->|"yes"| SEND["POST signed body"]
    SEND --> R{"2xx?"}
    R -->|"yes"| OK["succeeded"]
    R -->|"no"| RET["pending, next retry, or failed"]
```

## Consequences

**Easier**

- Receivers verify with any Standard Webhooks library; the example receiver shows how ([cmd/webhook-receiver](../../../cmd/webhook-receiver/main.go)).
- DNS rebinding can't bypass the check, because it runs on the address actually dialed.
- A receiver down overnight still gets everything (about 27.6 hours of retries).

**Harder**

- Development allows plain `http` and private addresses (so `host.docker.internal` works); production must set `APP_ENV=production`.
- Secrets are stored in plaintext in `webhook_endpoints.secret` (they must be, to sign).
- No API to rotate a secret yet, even though verification supports several signatures.
