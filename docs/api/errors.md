# Errors Reference

Every Payments service reports errors the same way: an HTTP status plus a stable, machine-readable `code` in one JSON envelope, or, over gRPC, a status code with structured details. Clients branch on `code`, never on `message`. Transfers are asynchronous, so a transfer that fails in its saga does not produce an HTTP error at all: it ends in state `failed` or `reversed` with a `failure_reason`. This document lists every error code, every failure reason, how Go errors become HTTP and gRPC errors, how the gateway translates between them, and which errors are worth retrying.

## Contents

- [The error envelope](#the-error-envelope)
- [How errors are classified](#how-errors-are-classified)
- [Error code catalog](#error-code-catalog)
- [Validation messages](#validation-messages)
- [Transfer failure reasons](#transfer-failure-reasons)
- [gRPC mapping](#grpc-mapping)
- [Same problem, different routes](#same-problem-different-routes)
- [Retry guidance](#retry-guidance)
- [Logging and privacy](#logging-and-privacy)

---

## The error envelope

```json
{
  "error": {
    "code": "insufficient_funds",
    "message": "insufficient funds",
    "request_id": "8KQ3Z2M5VJ7XWN4TBYRCFD6HAE",
    "fields": {"amount": "..."}
  }
}
```

| Field | Always | Meaning |
|---|---|---|
| `code` | yes | Stable identifier from the [catalog](#error-code-catalog). |
| `message` | yes | Human-readable, may change. For 5xx always `internal server error` (real cause is logged). |
| `request_id` | when known | Same as the `X-Request-ID` response header: quote it in support requests. |
| `fields` | only `invalid_input` | Map of field name → problem. |

Written by [`httpx.Error`](../../internal/platform/httpx/errors.go). Panics are caught by `httpx.Recover` and returned as `500 internal`. Unknown routes, and known paths with the wrong method, return `404 not_found` (`route not found`) because every mux has a JSON catch-all.

## How errors are classified

Services return Go errors; one function per transport turns them into responses.

```mermaid
flowchart TB
    E["handler returns error"] --> R{"requestError from httpx.NewError?"}
    R -- yes --> RS["its own status and code"]
    R -- no --> V{"apperr.ValidationError?"}
    V -- yes --> VS["422 invalid_input with fields"]
    V -- no --> RU{"apperr.RuleError?"}
    RU -- yes --> RUS["422 with the rule's code"]
    RU -- no --> NF{"wraps ErrNotFound?"}
    NF -- yes --> NFS["404 not_found"]
    NF -- no --> CF{"wraps ErrConflict?"}
    CF -- yes --> CFS["409 conflict"]
    CF -- no --> UA{"wraps ErrUnauthenticated?"}
    UA -- yes --> UAS["401 unauthenticated"]
    UA -- no --> FB{"wraps ErrForbidden?"}
    FB -- yes --> FBS["403 forbidden"]
    FB -- no --> IN["500 internal, logged"]
```

| Go error ([`apperr`](../../internal/platform/apperr/apperr.go), [`httpx`](../../internal/platform/httpx)) | HTTP status | `code` |
|---|---|---|
| `httpx.NewError(status, code, msg)` (request-level problems, gateway errors, idempotency errors) | as given | as given |
| `*apperr.ValidationError` | 422 | `invalid_input` |
| `*apperr.RuleError` | 422 | the rule's `Code` |
| wraps `apperr.ErrNotFound` | 404 | `not_found` |
| wraps `apperr.ErrConflict` | 409 | `conflict` |
| wraps `apperr.ErrUnauthenticated` | 401 | `unauthenticated` |
| wraps `apperr.ErrForbidden` | 403 | `forbidden` |
| anything else | 500 | `internal` |

## Error code catalog

| Code | Status | Meaning | Typical routes | Retry? |
|---|---|---|---|---|
| `bad_request` | 400 | Body empty, malformed JSON, wrong field type, unknown field, or more than one JSON value | every route with a body | No: fix the request |
| `body_too_large` | 413 | Body over 64 KiB (gateway) or 1 MiB (service) | every route with a body | No |
| `idempotency_key_required` | 400 | Missing `Idempotency-Key`, or longer than 255 characters | `POST /v1/transfers`, `POST /v1/fx/conversions`, wallet REST deposits and transfers | No: add a key |
| `invalid_input` | 422 | One or more fields invalid; see `fields` | most routes | No |
| `unauthenticated` | 401 | Missing, invalid or expired access token; wrong email or password; invalid, expired, revoked or reused refresh token | all private routes, login, refresh | After refreshing the token or logging in again |
| `forbidden` | 403 | Authenticated, but not allowed: wrong mTLS caller, or missing `reviewer` role | `/internal/*` | No |
| `not_found` | 404 | Unknown resource, or one that belongs to someone else, or unknown route | resource routes | No |
| `conflict` | 409 | Clashes with current state: email already registered, wallet already exists in that currency, transfer not in review, hold ID reused with different terms | register, create wallet, review | No |
| `request_in_progress` | 409 | A request with this `Idempotency-Key` is still running | deposits, conversions | **Yes**, same key, after a short wait |
| `idempotency_key_reused` | 422 | The key was used before for a different request body | transfers, conversions, wallet REST | No: use a new key for a new request |
| `failed_precondition` | 422 | Over the gateway's deposit route: key reused with a different body (gRPC `FAILED_PRECONDITION` without details) | `POST /v1/wallets/{id}/deposits` | No |
| `insufficient_funds` | 422 | Wallet can't cover the amount (plus fee for conversions) | conversions, wallet direct transfers | After funding the wallet |
| `wallet_frozen` | 422 | A wallet involved is frozen | conversions; saga failure reason | No |
| `wallet_required` | 422 | No wallet in one of the quote's currencies | conversions | After opening the wallet |
| `quote_expired` | 422 | Quote past `expires_at` (30 s by default) | conversions | Get a new quote |
| `quote_used` | 422 | Quote already converted | conversions | Get a new quote |
| `currency_mismatch` | 422 | Capture into a wallet of a different currency | HoldService; saga failure reason | No |
| `hold_settled` | 422 | Hold already captured or released the other way | HoldService; saga failure reason | No |
| `rate_limited` | 429 | Token bucket empty; see `Retry-After` | every gateway route | **Yes**, after `Retry-After` seconds |
| `internal` | 500 | Our fault; details only in logs | any | Yes, with backoff and the same idempotency key |
| `upstream_unavailable` | 502 | The gateway couldn't reach the service | any gateway route | Yes, with backoff and the same key |
| `upstream_timeout` | 504 | The service didn't answer within the route's deadline | any gateway route | Yes, with the **same** idempotency key: the first try may have succeeded |

Rule errors are declared once each, as package variables:

| Code | Declared in |
|---|---|
| `insufficient_funds` | [`internal/wallet/transfer.go`](../../internal/wallet/transfer.go) |
| `wallet_frozen`, `currency_mismatch`, `hold_settled` | [`internal/wallet/holds.go`](../../internal/wallet/holds.go) |
| `quote_expired`, `quote_used`, `wallet_required` | [`internal/wallet/fx.go`](../../internal/wallet/fx.go) |
| `idempotency_key_required`, `idempotency_key_reused`, `request_in_progress` | [`internal/platform/idempotency/idempotency.go`](../../internal/platform/idempotency/idempotency.go) |
| `rate_limited`, `upstream_timeout`, `upstream_unavailable` | [`internal/gateway/errors.go`](../../internal/gateway/errors.go) |

## Validation messages

`invalid_input` responses explain each field. The messages clients will see:

| Field | Message | Where |
|---|---|---|
| `email` | `must be an email address, like alice@example.com` | register |
| `password` | `must be 12 to 128 characters long` | register |
| `currency` | `must be a three-letter ISO 4217 code, like USD` | create wallet, transfers |
| `currency` | `unsupported currency` | create wallet |
| `currency` | `must match the wallet's currency, USD` | deposits |
| `currency` | `must match the wallets' currency, USD` | wallet direct transfer |
| `amount` | `must be a positive number of minor units, like 1050 for 10.50` | deposits, transfers |
| `amount` | `must be at most 100000000` | deposits, transfers |
| `from`, `to` | `must be a wallet ID` | transfers |
| `from`, `to` | `no such wallet` | wallet direct transfer |
| `to` | `must be a different wallet` | transfers |
| `to` | `must be a USD wallet, like from` | wallet direct transfer |
| `wallet_id`, `hold_id`, `owner_id`, `to_wallet_id` | `must be a UUID` | gRPC routes, and gateway wallet routes |
| `idempotency_key` | `must be 1 to 255 characters` | gateway deposits (gRPC) |
| `from`, `to` | `unsupported currency` | FX quotes |
| `to` | `must be a different currency` | FX quotes |
| `sell_amount` | `set either sell_amount or buy_amount` | FX quotes |
| `sell_amount` | `too small to buy anything` | FX quotes |
| `sell_amount`, `buy_amount` | `must be between 1 and 100000000` | FX quotes |
| `buy_amount` | `would cost more than 100000000` | FX quotes |
| `limit` | `must be between 1 and 100`, `must be a whole number` | wallet entries |
| `cursor` | `invalid cursor` | wallet entries |
| `from`, `to`, `date` | `must be a date, like 2026-11-30` | statement, trial balance |
| `to` | `must be on or after from, and at most a year later` | statement |
| `url` | `must be an absolute http or https URL`, `must be https`, `must not contain a username or password`, `must not point at <ip>, an internal address` | webhook endpoints |
| `event_types` | `must list one or more of transfer.completed.v1, transfer.failed.v1, transfer.review_required.v1` | webhook endpoints |
| `endpoint` | `must be the ID of one of your endpoints` | webhook deliveries |
| `note` | `is required: say why` | review approve/reject |

## Transfer failure reasons

A transfer accepted with `202` can still fail. Its `failure_reason` (in `GET /v1/transfers/{id}`, in `transfer.failed.v1` events, webhooks and the email) says why. Where it lands depends on when it happened:

```mermaid
flowchart TB
    P["pending"] --> SC{"risk screening"}
    SC -- "receiver missing" --> F1["failed: wallet_not_found"]
    SC -- deny --> F2["failed: risk_declined"]
    SC -- "allow or review" --> HD{"Hold"}
    HD -- rejected --> F3["failed: insufficient_funds, wallet_frozen, wallet_not_found, invalid_request"]
    HD -- "ok, review" --> IR["in_review"]
    HD -- "ok, allow" --> FH["funds_held"]
    IR -- "reviewer rejects" --> C1["compensating: review_rejected"]
    IR -- "timeout" --> C2["compensating: review_timed_out"]
    IR -- "reviewer approves" --> FH
    FH --> CP{"Capture"}
    CP -- ok --> DONE["completed"]
    CP -- rejected --> C3["compensating: currency_mismatch, wallet_frozen, wallet_not_found, hold_settled"]
    C1 --> RV["reversed"]
    C2 --> RV
    C3 --> RV
```

| `failure_reason` | Final state | Cause | Money |
|---|---|---|---|
| `risk_declined` | `failed` | A deny rule fired: `receiver_frozen` or `velocity_count` (more than `TRANSFER_RISK_MAX_COUNT` transfers in `TRANSFER_RISK_COUNT_WINDOW`) | never moved |
| `insufficient_funds` | `failed` | Sender's balance below the amount at hold time | never moved |
| `wallet_frozen` | `failed` / `reversed` | Sender frozen at hold (`failed`), or receiver frozen at capture (`reversed`) | never moved / returned |
| `wallet_not_found` | `failed` / `reversed` | Receiver doesn't exist (screening), sender wallet doesn't exist or isn't the caller's (hold), or receiver vanished at capture | never moved / returned |
| `invalid_request` | `failed` | The wallet refused the hold's arguments, e.g. `currency` doesn't match the sender's wallet | never moved |
| `currency_mismatch` | `reversed` | Receiver's wallet is in a different currency from the hold | held, then returned |
| `hold_settled` | `reversed` | The hold was already settled differently (should not happen in normal operation) | returned |
| `failed_precondition` | `failed` / `reversed` | The wallet refused with `FAILED_PRECONDITION` but no reason | never moved / returned |
| `review_rejected` | `reversed` | A reviewer rejected it | held, then returned |
| `review_timed_out` | `reversed` | Nobody decided within `TRANSFER_REVIEW_TIMEOUT` (24 h) | held, then returned |

Transient failures (wallet unreachable, timeouts, database errors) never fail a transfer: the step is retried with exponential backoff (1 s doubling to 1 min, with jitter) until it succeeds or is rejected for good. A release is retried until it works.

## gRPC mapping

Server side, [`grpcx.ToStatus`](../../internal/platform/grpcx/errors.go):

| Go error | gRPC code | Details |
|---|---|---|
| `*apperr.ValidationError` | `INVALID_ARGUMENT` | `google.rpc.BadRequest` field violations |
| `*apperr.RuleError` | `FAILED_PRECONDITION` | `google.rpc.ErrorInfo{reason: code, domain: "payments"}` |
| `ErrNotFound` | `NOT_FOUND` | |
| `ErrConflict` | `ALREADY_EXISTS` | |
| `ErrUnauthenticated` | `UNAUTHENTICATED` | |
| `ErrForbidden` | `PERMISSION_DENIED` | |
| `idempotency.ErrKeyReused` | `FAILED_PRECONDITION` | none |
| `idempotency.ErrInProgress` | `ABORTED` | |
| context deadline / canceled | `DEADLINE_EXCEEDED` / `CANCELED` | |
| other, panic | `INTERNAL` | |

Gateway side, [`fromRPC`](../../internal/gateway/errors.go):

| gRPC code | HTTP | `code` |
|---|---|---|
| `INVALID_ARGUMENT` | 422 | `invalid_input` (+ `fields`) |
| `FAILED_PRECONDITION` | 422 | `ErrorInfo.reason`, else `failed_precondition` |
| `NOT_FOUND` | 404 | `not_found` |
| `ALREADY_EXISTS` | 409 | `conflict` |
| `ABORTED` | 409 | `request_in_progress` |
| `UNAUTHENTICATED` | 401 | `unauthenticated` |
| `PERMISSION_DENIED` | 403 | `forbidden` |
| `DEADLINE_EXCEEDED` | 504 | `upstream_timeout` |
| `UNAVAILABLE` | 502 | `upstream_unavailable` |
| other | 500 | `internal` |

Transfer saga side, [`rejection`](../../internal/transfer/wallet.go): `FAILED_PRECONDITION` → rejection with `ErrorInfo.reason`; `NOT_FOUND` → `wallet_not_found`; `INVALID_ARGUMENT` → `invalid_request`; anything else → retry.

## Same problem, different routes

Because the gateway reaches wallets over gRPC but proxies other routes, a few problems surface differently:

| Problem | Gateway wallet routes (gRPC) | Wallet REST / proxied routes |
|---|---|---|
| Malformed wallet ID in the path | `422 invalid_input` (`wallet_id: must be a UUID`) | `404 not_found` |
| Missing `Idempotency-Key` on a deposit | `422 invalid_input` (`idempotency_key`) | `400 idempotency_key_required` |
| Key reused with another body | `422 failed_precondition` | `422 idempotency_key_reused` |
| Request with same key still running | gRPC client retries `ABORTED` up to 3 times, then `409 request_in_progress` | `409 request_in_progress` |

## Retry guidance

```mermaid
flowchart TB
    R["response"] --> S{"status"}
    S -- "2xx" --> OK["done"]
    S -- "no response, timeout" --> RT["retry with the SAME Idempotency-Key"]
    S -- "429" --> W["wait Retry-After, then retry"]
    S -- "409 request_in_progress" --> RT
    S -- "500, 502, 504" --> RT
    S -- "401" --> RF["refresh the token, then retry"]
    S -- "other 4xx" --> FIX["don't retry: fix the request or the state"]
    RT --> B["exponential backoff with full jitter, cap a few seconds"]
```

- **Always resend money-moving requests with the same key and body** until you get a final answer. A timeout does not mean it failed. [`cmd/chaos/client.go`](../../cmd/chaos/client.go) is a reference client: it treats no answer, 5xx, 429 and `request_in_progress` as "ask again", waits a random time up to a ceiling that doubles from 250 ms to 5 s, and keeps the key.
- **Never reuse a key for a different request.**
- **For transfers, a `202` is not success.** Poll `Location` (or use webhooks) until `state` is final.

## Logging and privacy

- 5xx details are logged with the request ID and trace ID; clients only see `internal server error`.
- Authentication failures tell clients only that the token or credentials are no good; the precise reason is logged at info level.
- Upstream connection errors (which name internal addresses) are logged, never returned.
- gRPC `INTERNAL` errors are logged by the `Errors` interceptor with the real cause.
