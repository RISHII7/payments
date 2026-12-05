# 0004. Make money-moving requests idempotent, with keys in Postgres and a Redis cache

**Status:** Accepted

This record explains how a client can retry any request that moves money without it ever happening twice.

## Contents

- [Context](#context)
- [Decision](#decision)
- [Consequences](#consequences)

## Context

When a request times out, the client can't know whether it happened. The only safe move is to retry, so the server must recognize the retry. A unique constraint on the business row isn't enough on its own: the client also needs the **same answer** it would have got. Two copies of a request may also arrive at the same moment, or a request may crash halfway.

## Decision

We will require an `Idempotency-Key` header (1–255 characters) on requests that move money, and run each key once ([internal/platform/idempotency](../../../internal/platform/idempotency/)):

1. **Key identity.** `(scope, key)`, where scope is the calling user: clients choose keys, so they're only unique per caller.
2. **Fingerprint.** SHA-256 of method, path and the re-encoded request (gRPC: deterministic protobuf). The same key with a different request is `422 idempotency_key_reused`.
3. **Claim.** Insert the key `in_progress`. A concurrent duplicate waits on the primary key, then sees it: `409 request_in_progress` (gRPC `ABORTED`).
4. **Work and completion in one transaction.** The money moves and the stored response (status and exact body bytes) commit together, or neither does. The completion is conditional on `status = 'in_progress'`, so a takeover can't double-complete.
5. **Failure releases the key**, so a corrected request can reuse it.
6. **Abandoned claims** (locked more than 1 minute) are taken over.
7. **Replay** returns the stored bytes with `Idempotent-Replayed: true`.
8. **Postgres is the truth; Redis is a cache.** Completed responses are cached for 1 hour (fingerprint included); Redis errors fall through to Postgres. Keys expire after 24 hours and are cleaned up hourly.

```mermaid
sequenceDiagram
    participant C as Client
    participant H as Handler
    participant R as Redis
    participant P as Postgres
    C->>H: POST with Idempotency-Key K
    H->>R: GET idempotency scope K
    alt cached and same fingerprint
        R-->>H: stored response
        H-->>C: same bytes, Idempotent-Replayed true
    else not cached
        H->>P: INSERT K in_progress ON CONFLICT DO NOTHING
        alt K completed earlier
            P-->>H: stored response
            H-->>C: replay
        else K new or abandoned
            H->>P: BEGIN, do work, UPDATE K completed with response, COMMIT
            H->>R: SET cache 1h
            H-->>C: first response
        end
    end
```

The transfer service follows the same contract with a simpler mechanism: `UNIQUE (user_id, idempotency_key)` on `transfers`, `ON CONFLICT DO NOTHING`, and a comparison of the stored transfer with the new request. Saga steps use the transfer ID as the hold ID, so every wallet call is idempotent too.

## Consequences

**Easier**

- Clients get exactly-once semantics from at-least-once networks; the chaos harness relies on this to retry through faults.
- A replay is byte-for-byte, so clients can't tell a replay from the original except by the header.
- A Redis outage costs only the fast path.

**Harder**

- Every idempotent handler must run its work inside the `Run` callback with a `Service.WithTx(tx)`-bound service.
- Keys are remembered for 24 hours only; a retry after that runs again.
- Two round trips to Postgres for a first request (claim, then work).
