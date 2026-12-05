# gRPC API Reference

The wallet service exposes its API over gRPC for Payments' own services, on port `9081`, defined in [`proto/wallet/v1/wallet.proto`](../../proto/wallet/v1/wallet.proto). Two services live there: **`wallet.v1.WalletService`**, which the gateway calls on behalf of end users, and **`wallet.v1.HoldService`**, which the transfer service's sagas call to set money aside, capture it and release it. Every connection is mutual TLS; every caller is authorized by the name in its certificate; `WalletService` additionally requires the end user's access token. External clients never call gRPC directly: they use the [REST API](rest.md) through the gateway.

## Contents

- [Overview](#overview)
- [Transport and security](#transport-and-security)
- [Server interceptor chain](#server-interceptor-chain)
- [WalletService](#walletservice)
- [HoldService](#holdservice)
- [Messages](#messages)
- [Idempotency over gRPC](#idempotency-over-grpc)
- [Error model](#error-model)
- [The Go client: walletclient](#the-go-client-walletclient)
- [Load balancing and connection lifetime](#load-balancing-and-connection-lifetime)
- [Contract management with buf](#contract-management-with-buf)
- [Trying it with grpcurl](#trying-it-with-grpcurl)
- [Known gaps](#known-gaps)

---

## Overview

```mermaid
flowchart LR
    G["gateway, cert: gateway"] -->|"WalletService, + user JWT"| W["wallet :9081"]
    T["transfer, cert: transfer"] -->|"HoldService, no JWT"| W
    G -->|"grpc.health.v1.Health"| W
    T -->|"grpc.health.v1.Health"| W
    X["anyone else, even with a CA cert"] -. "PermissionDenied" .-> W
```

| Service | Full name | Callers (mTLS name) | Needs user JWT | Used by |
|---|---|---|---|---|
| WalletService | `wallet.v1.WalletService` | `gateway` | yes | [`internal/gateway/wallet.go`](../../internal/gateway/wallet.go) |
| HoldService | `wallet.v1.HoldService` | `transfer` | no | [`internal/transfer/wallet.go`](../../internal/transfer/wallet.go), [`screen.go`](../../internal/transfer/screen.go) |
| Health | `grpc.health.v1.Health` | `gateway`, `transfer` | no | standard health checks |
| Reflection | `grpc.reflection.v1.ServerReflection` | any client with a CA certificate | no | registered only when `APP_ENV=development` |

Server code: [`internal/wallet/grpc.go`](../../internal/wallet/grpc.go), wired in [`cmd/wallet/main.go`](../../cmd/wallet/main.go). Generated code: [`gen/wallet/v1`](../../gen/wallet/v1).

## Transport and security

| Aspect | Value | Source |
|---|---|---|
| Address | `WALLET_GRPC_ADDR`, default `:9081` | `cmd/wallet/config.go` |
| TLS | TLS 1.3 only, `RequireAndVerifyClientCert`, client CAs = Payments CA | [`mtls.Config.Server`](../../internal/platform/mtls/mtls.go) |
| Server identity | Certificate whose only DNS name is `wallet`; clients set `ServerName: "wallet"` | `mtls.Config.Client("wallet")` |
| Caller identity | The single DNS name in the client certificate's verified chain | [`mtls.Peer`](../../internal/platform/mtls/authz.go) |
| Caller authorization | Per gRPC service, a list of allowed names ([`mtls.Authorize`](../../internal/platform/mtls/authz.go)); a service not listed can't be called | `cmd/wallet/main.go` |
| User authentication | `authorization: Bearer <JWT>` metadata, verified with the auth public key ([`Verifier.UnaryInterceptor`](../../internal/platform/authn/grpc.go)); `HoldService` and `Health` are exempt | `noToken` list |
| Certificates | `make certs` → `secrets/tls/<name>/{ca,cert,key}.pem`, from a throwaway development CA ([`cmd/devca`](../../cmd/devca/main.go)), valid 7 days | Makefile |

Why `HoldService` has no JWT: sagas run long after the user's request and the user's token has expired; the transfer service is trusted, by its certificate, to say which user it acts for (`owner_id`).

## Server interceptor chain

[`grpcx.NewServer`](../../internal/platform/grpcx/interceptors.go) builds every gRPC server. The OpenTelemetry stats handler runs first, then unary interceptors outermost-first:

```mermaid
flowchart TB
    IN["RPC arrives"] --> OT["otelgrpc stats handler: span, trace context"]
    OT --> RID["RequestID: x-request-id metadata, echoed in header"]
    RID --> LOG["Log: one line per RPC, method, code, duration"]
    LOG --> REC["Recover: panic to Internal"]
    REC --> ERR["Errors: Go error to status via ToStatus"]
    ERR --> AZ["mtls.Authorize: caller name allowed for this service?"]
    AZ --> JWT["authn.UnaryInterceptor: Bearer JWT unless exempt"]
    JWT --> H["handler"]
```

Because `Errors` sits outside `Authorize` and the JWT check, their refusals are converted to `PermissionDenied` and `Unauthenticated` like any handler error. These are unary interceptors only; the streaming reflection service bypasses them (see [Known gaps](#known-gaps)).

---

## WalletService

Acts **as the authenticated user**: it only sees that user's wallets (`Service.As(user)`); other users' wallets and system accounts are `NOT_FOUND`.

| RPC | Request → Response | What it does | Idempotent | Client retry policy |
|---|---|---|---|---|
| `CreateWallet` | `CreateWalletRequest` → `CreateWalletResponse` | Opens a wallet for the caller in one currency; at most one per currency. Emits `wallet.wallet.created.v1`. | No (second call is `ALREADY_EXISTS`) | none |
| `GetWallet` | `GetWalletRequest` → `GetWalletResponse` | One of the caller's wallets. | Read | `UNAVAILABLE` ×3 |
| `GetBalance` | `GetBalanceRequest` → `GetBalanceResponse` | Balance derived from ledger entries. | Read | `UNAVAILABLE` ×3 |
| `Deposit` | `DepositRequest` → `DepositResponse` | Adds money from outside (settlement → wallet). Emits `wallet.deposit.completed.v1`. | Yes, by `idempotency_key` | `UNAVAILABLE`, `ABORTED` ×3 |
| `Transfer` | `TransferRequest` → `TransferResponse` | Moves money synchronously between two wallets in one currency, from one of the caller's. Emits `wallet.transfer.completed.v1`. Not used by the gateway today. | Yes, by `idempotency_key` | `UNAVAILABLE`, `ABORTED` ×3 |

```mermaid
sequenceDiagram
    participant G as gateway
    participant W as "wallet gRPC"
    participant I as "idempotency store"
    participant PG as "wallet DB"
    G->>W: Deposit idempotency_key, wallet_id, amount, metadata authorization, x-request-id
    W->>W: mTLS name = gateway, JWT valid
    W->>I: Run key = user, key, fingerprint
    alt first time
        I->>PG: claim key in_progress
        I->>PG: BEGIN, ledger + outbox, store proto bytes, COMMIT
        W-->>G: DepositResponse
    else replay
        I-->>W: stored proto bytes
        W-->>G: same DepositResponse, header idempotent-replayed true
    end
```

## HoldService

Called by the transfer service's saga. Every call is safe to repeat: **the hold ID is the transfer's ID**, chosen by the caller.

| RPC | Request → Response | What it does | Repeat behaviour | Rule errors |
|---|---|---|---|---|
| `Hold` | `HoldRequest` → `HoldResponse` | Acting as `owner_id`, moves `amount` from `wallet_id` into the `holds` account if it can cover it. | Same ID + same terms: returns the hold. Same ID, different wallet or amount: `ALREADY_EXISTS`. | `insufficient_funds`, `wallet_frozen` |
| `Capture` | `CaptureRequest` → `CaptureResponse` | Pays the hold into `to_wallet_id` (anyone's wallet). Emits `wallet.transfer.completed.v1`. | Captured to the same wallet: returns the hold. | `hold_settled`, `currency_mismatch`, `wallet_frozen` |
| `Release` | `ReleaseRequest` → `ReleaseResponse` | Gives the hold back to its wallet; always works, even into a frozen wallet. | Already released: returns the hold. | `hold_settled` |
| `DescribeWallet` | `DescribeWalletRequest` → `DescribeWalletResponse` | Anyone's wallet, including `frozen` and `create_time`: the risk screener's view of the receiver. | Read | — |

```mermaid
sequenceDiagram
    participant O as "transfer orchestrator"
    participant H as "wallet HoldService"
    O->>H: DescribeWallet receiver, risk signals
    O->>H: Hold hold_id = transfer id, owner_id, wallet_id, amount
    H-->>O: Hold status held
    alt allowed or approved
        O->>H: Capture hold_id, to_wallet_id
        H-->>O: Hold status captured
    else rejected later
        O->>H: Release hold_id
        H-->>O: Hold status released
    end
    Note over O,H: a timeout is retried with the same hold_id, never doubles
```

The transfer service turns the wallet's answers into saga outcomes ([`rejection`](../../internal/transfer/wallet.go)):

| gRPC status from HoldService | Saga treats it as | `failure_reason` |
|---|---|---|
| `FAILED_PRECONDITION` with `ErrorInfo` | permanent rejection | the `ErrorInfo.reason`, e.g. `insufficient_funds` |
| `FAILED_PRECONDITION` without details | permanent rejection | `failed_precondition` |
| `NOT_FOUND` | permanent rejection | `wallet_not_found` |
| `INVALID_ARGUMENT` | permanent rejection | `invalid_request` |
| anything else (`UNAVAILABLE`, `DEADLINE_EXCEEDED`, `INTERNAL`, …) | transient: retry with backoff | — |

---

## Messages

`Money` is used everywhere: **minor units, never a float**.

| Message | Field | # | Type | Notes |
|---|---|---|---|---|
| `Money` | `amount_minor` | 1 | `int64` | `1050` is 10.50 USD |
| | `currency` | 2 | `string` | ISO 4217, e.g. `USD` |
| `Wallet` | `id` | 1 | `string` | UUID |
| | `owner_id` | 2 | `string` | UUID |
| | `currency` | 3 | `string` | |
| | `create_time` | 4 | `google.protobuf.Timestamp` | |
| | `frozen` | 5 | `bool` | A frozen wallet can't send or receive |
| `Hold` | `id` | 1 | `string` | The transfer ID |
| | `wallet_id` | 2 | `string` | Sender |
| | `amount` | 3 | `Money` | |
| | `status` | 4 | `string` | `held`, `captured` or `released` |
| `CreateWalletRequest` | `currency` | 1 | `string` | |
| `CreateWalletResponse` | `wallet` | 1 | `Wallet` | |
| `GetWalletRequest` | `wallet_id` | 1 | `string` | |
| `GetWalletResponse` | `wallet` | 1 | `Wallet` | |
| `GetBalanceRequest` | `wallet_id` | 1 | `string` | |
| `GetBalanceResponse` | `wallet_id` | 1 | `string` | |
| | `balance` | 2 | `Money` | |
| `DepositRequest` | `idempotency_key` | 1 | `string` | 1–255 characters, unique per deposit |
| | `wallet_id` | 2 | `string` | |
| | `amount` | 3 | `Money` | |
| `DepositResponse` | `transaction_id` | 1 | `string` | Ledger transaction |
| | `wallet_id` | 2 | `string` | |
| | `amount` | 3 | `Money` | |
| | `create_time` | 4 | `Timestamp` | |
| `TransferRequest` | `idempotency_key` | 1 | `string` | 1–255 characters |
| | `from_wallet_id` | 2 | `string` | Must be the caller's |
| | `to_wallet_id` | 3 | `string` | Anyone's, same currency |
| | `amount` | 4 | `Money` | |
| `TransferResponse` | `transaction_id` | 1 | `string` | |
| | `from_wallet_id` | 2 | `string` | |
| | `to_wallet_id` | 3 | `string` | |
| | `amount` | 4 | `Money` | |
| | `create_time` | 5 | `Timestamp` | |
| `HoldRequest` | `hold_id` | 1 | `string` | UUID chosen by the caller |
| | `owner_id` | 2 | `string` | The wallet must be theirs |
| | `wallet_id` | 3 | `string` | |
| | `amount` | 4 | `Money` | Currency must match the wallet |
| `HoldResponse` | `hold` | 1 | `Hold` | |
| `CaptureRequest` | `hold_id` | 1 | `string` | |
| | `to_wallet_id` | 2 | `string` | |
| `CaptureResponse` | `hold` | 1 | `Hold` | |
| `ReleaseRequest` | `hold_id` | 1 | `string` | |
| `ReleaseResponse` | `hold` | 1 | `Hold` | |
| `DescribeWalletRequest` | `wallet_id` | 1 | `string` | |
| `DescribeWalletResponse` | `wallet` | 1 | `Wallet` | |

Malformed UUIDs in any ID field are `INVALID_ARGUMENT` with a `BadRequest` field violation (`must be a UUID`), unlike REST, where an unknown path ID is `404`.

## Idempotency over gRPC

`Deposit` and `Transfer` use the same [`idempotency.Store`](../../internal/platform/idempotency/store.go) as the REST API, through [`GRPCServer.once`](../../internal/wallet/grpc.go):

| Step | Detail |
|---|---|
| Scope | The authenticated user's ID (no user → `UNAUTHENTICATED`) |
| Key | `idempotency_key` field; empty or > 255 characters → `INVALID_ARGUMENT`, field `idempotency_key` |
| Fingerprint | SHA-256 of `"gRPC " + full method + "\n" + proto.MarshalOptions{Deterministic: true}` of the whole request |
| Stored response | `response_code = 0` (`codes.OK`), `response_body` = the marshalled response proto |
| Replay | The stored bytes are unmarshalled into the response; response header `idempotent-replayed: true` |
| Key reused with a different request | `FAILED_PRECONDITION` (no `ErrorInfo`) |
| Same key still running | `ABORTED`; the client's retry policy retries it automatically |

The gateway copies `idempotent-replayed` into the HTTP `Idempotent-Replayed` header.

## Error model

Handlers return Go errors; [`grpcx.ToStatus`](../../internal/platform/grpcx/errors.go) is the only place that turns them into statuses.

| Go error | gRPC code | Details attached |
|---|---|---|
| already a `status` | unchanged | — |
| `*apperr.ValidationError` | `INVALID_ARGUMENT` | `google.rpc.BadRequest` with one `FieldViolation` per field, sorted by field |
| `*apperr.RuleError` | `FAILED_PRECONDITION` | `google.rpc.ErrorInfo{reason: <rule code>, domain: "payments"}` |
| wraps `apperr.ErrNotFound` | `NOT_FOUND` | — |
| wraps `apperr.ErrConflict` | `ALREADY_EXISTS` | — |
| wraps `apperr.ErrUnauthenticated` | `UNAUTHENTICATED` | — |
| wraps `apperr.ErrForbidden` | `PERMISSION_DENIED` | — |
| `idempotency.ErrKeyReused` | `FAILED_PRECONDITION` | — |
| `idempotency.ErrInProgress` | `ABORTED` | — |
| `context.DeadlineExceeded` / `Canceled` | `DEADLINE_EXCEEDED` / `CANCELED` | — |
| anything else | `INTERNAL`, message `internal error` (real error logged) | — |
| panic | `INTERNAL` (logged with stack) | — |

Rule codes that can appear as `ErrorInfo.reason`: `insufficient_funds`, `wallet_frozen`, `currency_mismatch`, `hold_settled` (and, through REST only, `quote_expired`, `quote_used`, `wallet_required`).

Example: an overdrawing `Transfer` returns

```
code: FAILED_PRECONDITION
message: "transfer: wallet 0193…: insufficient funds"
details:
  - type.googleapis.com/google.rpc.ErrorInfo
    reason: "insufficient_funds"
    domain: "payments"
```

The gateway maps statuses back to HTTP with [`fromRPC`](../../internal/gateway/errors.go), the mirror image:

| gRPC code | HTTP status | Error code |
|---|---|---|
| `INVALID_ARGUMENT` | 422 | `invalid_input` (with `fields` rebuilt from `BadRequest`) |
| `FAILED_PRECONDITION` | 422 | `ErrorInfo.reason` if present, else `failed_precondition` |
| `NOT_FOUND` | 404 | `not_found` |
| `ALREADY_EXISTS` | 409 | `conflict` |
| `ABORTED` | 409 | `request_in_progress` |
| `UNAUTHENTICATED` | 401 | `unauthenticated` |
| `PERMISSION_DENIED` | 403 | `forbidden` |
| `DEADLINE_EXCEEDED` | 504 | `upstream_timeout` |
| `UNAVAILABLE` | 502 | `upstream_unavailable` (details logged only) |
| any other | 500 | `internal` |

## The Go client: walletclient

Services never use the bare generated client; [`walletclient.New`](../../internal/wallet/walletclient/client.go) gives every caller the same deadlines, retries and request-ID propagation.

```go
creds := credentials.NewTLS(certs.Client("wallet"))
wallet, err := walletclient.New("dns:///wallet:9081", creds, 3*time.Second)
defer wallet.Close()
resp, err := wallet.GetBalance(authn.WithToken(ctx, token), &walletv1.GetBalanceRequest{WalletId: id})
```

| Feature | Detail |
|---|---|
| Target | `dns:///host:port`: the DNS resolver returns every address |
| Load balancing | `round_robin` over all resolved addresses |
| Interceptors | `grpcx.PropagateRequestID` (sends `x-request-id`), `deadline(timeout)` (each call gets at most `timeout`, or the caller's earlier deadline) |
| Tracing | `otelgrpc.NewClientHandler()`: a span per call, trace context in metadata |
| Connection | Lazy: `grpc.NewClient` connects on first call and reconnects by itself |
| Timeouts used | gateway: 5 s; transfer: 3 s (retries included) |
| Token helper | `authn.WithToken(ctx, token)` adds `authorization: Bearer …` metadata |

Retry policy from the embedded service config:

| Methods | Max attempts | Initial backoff | Max backoff | Multiplier | Retryable codes | Why safe |
|---|---|---|---|---|---|---|
| `GetWallet`, `GetBalance` | 3 | 0.1 s | 1 s | 2 | `UNAVAILABLE` | Reads |
| `Deposit`, `Transfer` | 3 | 0.2 s | 2 s | 2 | `UNAVAILABLE`, `ABORTED` | Same message, same idempotency key |
| all of `HoldService` | 3 | 0.2 s | 2 s | 2 | `UNAVAILABLE`, `ABORTED` | The hold ID is the key |
| `CreateWallet` | — | — | — | — | — | Not retried |

`retryThrottling: {maxTokens: 10, tokenRatio: 0.1}` stops retries when most calls fail, so a struggling wallet isn't hammered.

## Load balancing and connection lifetime

```mermaid
flowchart LR
    C["walletclient, round_robin"] -->|"dns:///wallet-grpc:9081"| DNS["headless Service, clusterIP None"]
    DNS --> P1["wallet pod 1"]
    DNS --> P2["wallet pod 2"]
    DNS --> P3["wallet pod 3, new"]
    P1 -. "MaxConnectionAge 30s, grace 10s" .-> C
```

- In Kubernetes the Helm chart creates a **headless** Service `wallet-grpc` for any service with a `grpc` port, so DNS returns every ready pod and the client balances calls itself (`GATEWAY_WALLET_ADDR` / `TRANSFER_WALLET_ADDR` = `dns:///wallet-grpc:9081`).
- The server closes each connection after about 30 s (`MaxConnectionAge`) with a 10 s grace, so clients re-resolve and new replicas (for example from the HPA, 2–4 wallet pods at 70% CPU) get their share.
- Shutdown: `healthSrv.Shutdown()` marks gRPC health `NOT_SERVING`, then [`grpcx.Shutdown`](../../internal/platform/grpcx/interceptors.go) runs `GracefulStop`, falling back to `Stop` at the shutdown deadline.

## Contract management with buf

| File | Setting | Meaning |
|---|---|---|
| [`buf.yaml`](../../buf.yaml) | `modules: [{path: proto}]` | Contracts live in `proto/` |
| | `lint.use: [STANDARD]` | Buf's standard style rules |
| | `breaking.use: [FILE]` | Strictest breaking-change detection, per file |
| [`buf.gen.yaml`](../../buf.gen.yaml) | `clean: true` | `gen/` is wiped first, so removed protos leave no code behind |
| | managed `go_package_prefix` = `github.com/RISHII7/payments/gen` | No `go_package` options needed in the protos |
| | plugins `protoc-gen-go`, `protoc-gen-go-grpc`, `paths=source_relative` | Output in `gen/wallet/v1` |

- `make generate` runs `sqlc generate`, `buf lint`, `buf generate`.
- CI (`.github/workflows/ci.yml`, `lint` job) runs `bufbuild/buf-action` with lint, and on pull requests a breaking-change check against the base branch. Nothing is pushed to the Buf registry.
- **Versioning policy** (from the proto's header): `wallet.v1` never breaks. A breaking change means a new package `wallet.v2`, served next to `v1` until every client has moved.

## Trying it with grpcurl

Reflection is registered only in development. The server requires a client certificate, so pass one, and set the server name to `wallet`:

```bash
TLS="-cacert secrets/tls/gateway/ca.pem -cert secrets/tls/gateway/cert.pem \
     -key secrets/tls/gateway/key.pem -servername wallet"

# What's there (reflection is a streaming RPC).
grpcurl $TLS localhost:9081 list
grpcurl $TLS localhost:9081 describe wallet.v1.WalletService

# Health, as the gateway.
grpcurl $TLS localhost:9081 grpc.health.v1.Health/Check

# A balance, as the gateway, for a user.
grpcurl $TLS -H "authorization: Bearer $TOKEN" \
  -d "{\"wallet_id\": \"$WALLET\"}" localhost:9081 wallet.v1.WalletService/GetBalance

# A deposit; send it twice to see the replay header.
grpcurl $TLS -v -H "authorization: Bearer $TOKEN" \
  -d "{\"idempotency_key\": \"dep-1\", \"wallet_id\": \"$WALLET\", \"amount\": {\"amount_minor\": 5000, \"currency\": \"USD\"}}" \
  localhost:9081 wallet.v1.WalletService/Deposit
```

Using the `ops` or `transfer` certificate for `WalletService` returns `PERMISSION_DENIED: forbidden: "ops" may not call wallet.v1.WalletService`.

## Known gaps

- **Only unary RPCs are protected by `mtls.Authorize` and the JWT interceptor.** The wallet has no streaming RPCs of its own, but the development-only reflection service is streaming and is reachable by any holder of a CA-signed certificate. It is not registered in production.
- **`WalletService.Transfer` is unused** by the gateway: public transfers go through the transfer saga service and `HoldService`.
- **`HoldService.Hold` trusts `owner_id`**: correct because only the `transfer` certificate may call it, but it means the transfer service's certificate is effectively a key to every wallet.
- **No other service has a gRPC API**; auth, transfer and webhook are HTTP only.
