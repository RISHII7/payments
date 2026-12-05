# 0007. Authenticate users with Ed25519 JWTs and rotating refresh tokens

**Status:** Accepted

This record explains how every service knows who a request is for without calling the auth service, and how stolen refresh tokens are detected.

## Contents

- [Context](#context)
- [Decision](#decision)
- [Consequences](#consequences)

## Context

Every request to the wallet, transfer and webhook services needs a verified user. Calling auth on every request would make auth a bottleneck and a single point of failure. Shared-secret signing (HMAC) would put the ability to mint tokens in every service. Long-lived bearer tokens are dangerous if leaked.

## Decision

We will issue two tokens at login ([tokens.go](../../../internal/auth/tokens.go), [service.go](../../../internal/auth/service.go)):

**Access token:** a JWT signed with **Ed25519** (`EdDSA`) by the auth service's private key, which no other service has. Claims: `iss=payments-auth`, `aud=payments-api`, `sub`, `iat`, `exp`, `jti`, `roles`. Header `kid` names the key. Lifetime 15 minutes (configurable 1m–1h). Every service verifies it locally with the **public** key ([authn.go](../../../internal/platform/authn/authn.go)): only `EdDSA` accepted (no `alg: none` tricks), issuer, audience, expiry required, 30 s leeway.

**Refresh token:** 32 random bytes, opaque, stored only as SHA-256, valid 30 days, usable **once**. Each login starts a family; each refresh rotates the token within it. Presenting a rotated token again is **reuse**: the family is revoked and the revocation committed, forcing a fresh login.

```mermaid
sequenceDiagram
    participant U as User
    participant A as Auth
    participant X as Attacker
    U->>A: login
    A-->>U: access A1, refresh R1, family F
    X->>X: steals R1
    U->>A: refresh R1
    A-->>U: A2, R2, R1 rotated
    X->>A: refresh R1
    A->>A: R1 already rotated, reuse, revoke family F
    A-->>X: 401
    U->>A: refresh R2
    A-->>U: 401, revoked, log in again
```

Passwords are hashed with argon2id (64 MiB, t=3, p=4), concurrency-limited, with a dummy hash for unknown emails so timing reveals nothing.

## Consequences

**Easier**

- Verification is local and cheap; auth can be down and existing sessions keep working for up to 15 minutes.
- A compromised service can verify but never mint tokens.
- Refresh-token theft is detected on the next use by either party.
- Roles are refreshed with every access token.

**Harder**

- Access tokens can't be revoked before they expire; logout only ends the refresh family.
- Verifiers accept exactly one `kid`. Rotating the signing key needs every service updated with the new public key at once; there's no JWKS endpoint.
- The private key is a file (`AUTH_PRIVATE_KEY_FILE`) that must be protected as the root of user trust.
