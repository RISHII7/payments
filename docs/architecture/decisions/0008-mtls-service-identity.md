# 0008. Authenticate services with mTLS certificates that name them

**Status:** Accepted

This record explains how services prove who they are to each other, and how each internal API decides who may call it.

## Contents

- [Context](#context)
- [Decision](#decision)
- [Consequences](#consequences)

## Context

The `HoldService` moves money for any user without a user token, because sagas run for users who may be long gone. Back-office APIs (reviews, trial balance, user emails, profiling) must never be reachable by customers. "Being inside our network proves nothing": a compromised pod, or a misrouted request, must not be able to call them.

## Decision

We will give every service a certificate from our own CA, whose **only** DNS name is the service's name, and use mutual TLS 1.3 for gRPC and for every internal port ([mtls.go](../../../internal/platform/mtls/mtls.go), [authz.go](../../../internal/platform/mtls/authz.go)).

- `Server()` requires and verifies a client certificate from our CA; `Client(server)` verifies the server's name.
- `Peer` reads the caller's name from the verified chain: exactly one DNS name, or nothing.
- **HTTP:** `mtls.Allow(names...)` admits only listed callers, `403` otherwise, and logs the refusal.
- **gRPC:** `mtls.Authorize(map[service][]caller)` checks each RPC's service: `WalletService` ← gateway, `HoldService` ← transfer, `Health` ← gateway, transfer. Unlisted services can't be called at all.
- The caller's name goes into the context, every log line (`peer`), and the audit log (`client`).
- Development certificates come from [`cmd/devca`](../../../cmd/devca/main.go) (`make certs`): a fresh ECDSA P-256 CA each run whose private key never touches disk, 7-day validity, certificates for `gateway wallet auth transfer notification ops`.

| Internal surface | Port | Allowed |
|---|---|---|
| Wallet gRPC | 9081 | per gRPC service, above |
| Wallet internal | 9091 | `ops` |
| Auth internal | 9082 | `notification` |
| Transfer internal | 9083 | `ops`, plus a `reviewer` JWT for reviews |
| Gateway internal | 9088 | `ops` |

```mermaid
sequenceDiagram
    participant T as transfer
    participant W as wallet gRPC 9081
    T->>W: TLS 1.3 ClientHello with cert CN transfer
    W->>W: verify chain against our CA
    W-->>T: server cert DNS wallet
    T->>T: verify name is wallet
    T->>W: HoldService.Hold
    W->>W: Authorize: HoldService allows transfer
    W-->>T: Hold
```

## Consequences

**Easier**

- Authorization is by identity, not network location; a request can't reach `/internal/` on the plain port.
- The audit log records which service asked.
- Certificates are short-lived in development, so rotation is routine.

**Harder**

- Every service needs its certificate directory (`*_TLS_DIR`), mounted as a Secret.
- Gateway → auth, transfer, webhook and wallet REST remain plain HTTP; the webhook service doesn't load certificates. Those paths rely on JWT verification alone.
- A production deployment needs a real CA and automated renewal; the development CA lasts a week.
