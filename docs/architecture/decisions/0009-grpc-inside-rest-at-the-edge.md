# 0009. Use gRPC between services and REST at the edge

**Status:** Accepted

This record explains why the public API is JSON over HTTP, why the wallet also speaks gRPC, and why the gateway translates between them.

## Contents

- [Context](#context)
- [Decision](#decision)
- [Consequences](#consequences)

## Context

External clients (browsers, mobile apps, merchants) expect JSON over HTTP, with familiar status codes and headers. Internal callers want a typed, versioned contract, efficient connections, deadlines, and automatic retries that a client library can configure in one place. The wallet is called by both.

## Decision

We will:

- Define the wallet's internal contract in [`proto/wallet/v1/wallet.proto`](../../../proto/wallet/v1/wallet.proto): `WalletService` (for the gateway, with the user's JWT) and `HoldService` (for sagas). `buf lint` (STANDARD) and `buf breaking` (FILE) run in CI; a breaking change means `wallet.v2` served alongside.
- Keep REST at the edge. The gateway serves the wallet routes by calling gRPC and translating ([gateway/wallet.go](../../../internal/gateway/wallet.go)), forwarding the user's `Authorization` as metadata, and mapping statuses back with `fromRPC` ([errors.go](../../../internal/gateway/errors.go)), the mirror of the server's `grpcx.ToStatus`.
- Keep REST for streaming files and user-only routes: statements (`statement.csv`) and FX quotes and conversions are proxied to the wallet's REST API, because "Statements are files, not messages".
- Give every internal caller one client, [`walletclient`](../../../internal/wallet/walletclient/client.go): round-robin over all addresses from headless DNS (`dns:///wallet-grpc:9081`), retries on `UNAVAILABLE` for reads, on `UNAVAILABLE` and `ABORTED` for idempotent writes and holds, retry throttling, a per-call deadline (gateway 5 s, transfer 3 s), request-ID propagation, and tracing.
- Have the gRPC server close connections after about 30 seconds (`MaxConnectionAge`, 10 s grace) so new replicas get traffic.

| gRPC code | Gateway HTTP status | Code in body |
|---|---|---|
| `InvalidArgument` | 422 | `invalid_input`, with fields |
| `FailedPrecondition` | 422 | the `ErrorInfo` reason, like `insufficient_funds` |
| `NotFound` | 404 | `not_found` |
| `AlreadyExists` | 409 | `conflict` |
| `Aborted` | 409 | `request_in_progress` |
| `Unauthenticated` | 401 | `unauthenticated` |
| `PermissionDenied` | 403 | `forbidden` |
| `DeadlineExceeded` | 504 | `upstream_timeout` |
| `Unavailable` | 502 | `upstream_unavailable` |

```mermaid
flowchart LR
    C(["Client JSON"]) --> G["gateway"]
    G -->|"gRPC + JWT metadata"| WS["WalletService"]
    G -->|"HTTP proxy"| WR["wallet REST: statements, FX"]
    T["transfer"] -->|"gRPC, no JWT"| HS["HoldService"]
    WS --> SVC["wallet Service: same rules"]
    WR --> SVC
    HS --> SVC
```

## Consequences

**Easier**

- Both APIs share one `Service`, so the rules are identical whichever way a request comes in.
- Internal calls are typed, retried safely, and load-balanced per call.
- The public JSON can stay stable while internals change.

**Harder**

- Two representations to maintain (JSON shapes in the gateway, protobuf messages) and a translation layer.
- Mixed routing at the gateway: some wallet routes go over gRPC, others over HTTP.
- Generated code in `gen/` must be regenerated with `make generate`.
