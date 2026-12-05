# Security Model and Threat Model

This document describes how Payments protects money, identities and data: what is worth attacking, who might attack it, where the trust boundaries are, which threats each boundary faces, and which control in the code answers each threat. It is written for security reviewers and for engineers changing anything near authentication, authorization, money movement or the network edge. Every control links to its implementation; known gaps are listed plainly at the end, with a suggested remedy. For how to report a vulnerability, see [SECURITY.md](../../SECURITY.md).

## Contents

1. [Assets](#1-assets)
2. [Actors](#2-actors)
3. [Trust boundaries](#3-trust-boundaries)
4. [Threat model (STRIDE)](#4-threat-model-stride)
5. [Authentication](#5-authentication)
6. [Password storage](#6-password-storage)
7. [Authorization](#7-authorization)
8. [Service-to-service mTLS](#8-service-to-service-mtls)
9. [Database least privilege](#9-database-least-privilege)
10. [Audit logging](#10-audit-logging)
11. [Edge hardening](#11-edge-hardening)
12. [Input validation](#12-input-validation)
13. [Money integrity controls](#13-money-integrity-controls)
14. [Webhook security](#14-webhook-security)
15. [Output safety: CSV, errors, logs, traces](#15-output-safety-csv-errors-logs-traces)
16. [Secrets management](#16-secrets-management)
17. [Container and cluster hardening](#17-container-and-cluster-hardening)
18. [Supply chain and CI](#18-supply-chain-and-ci)
19. [Development-only conveniences](#19-development-only-conveniences)
20. [Known gaps and hardening backlog](#20-known-gaps-and-hardening-backlog)

---

## 1. Assets

| Asset | Where it lives | Why it matters |
|---|---|---|
| Customer balances | Derived from `entries` in the `wallet` database | Theft, fabrication or double-spend is direct financial loss |
| Ledger history | `transactions`, `entries`, `holds`, `fx_quotes` | Must be complete and immutable for audits and reconciliation |
| Transfer state and risk decisions | `transfers`, `transfer_steps`, `risk_decisions` | Drives whether money moves; evidence for disputes |
| Audit trail | `audit_log` in the `transfer` database | Who approved/rejected what |
| User credentials | `users.password_hash` (argon2id) | Account takeover |
| Refresh tokens | `refresh_tokens.token_hash` (SHA-256) | Long-lived sessions (30 days) |
| Access-token signing key | `secrets/auth_ed25519.pem`, mounted into **auth only** | Forging any user's identity |
| mTLS CA and service keys | `secrets/tls/<service>/` | Impersonating a service, reaching internal APIs |
| Webhook secrets | `webhook_endpoints.secret` | Forging webhooks to merchants |
| Personal data | `users.email`, `notifications.recipient` | Privacy |
| Idempotency responses | `idempotency_keys.response_body`, Redis `idempotency:*` | Contain transaction details |
| Availability | All services | Payments that can't be made |

## 2. Actors

| Actor | Capability | Reaches |
|---|---|---|
| Anonymous internet client | Any HTTP request | Gateway `:8080` public routes only |
| Authenticated user | Valid access token for **their own** ID | Gateway private routes, their own wallets/transfers/webhooks |
| Reviewer | User with role `reviewer` **and** an ops tool holding the `ops` certificate | Transfer review API on `:9083` |
| Ops / finance tooling | `ops` client certificate | Wallet trial balance and pprof, transfer review and pprof, gateway pprof |
| Internal service | Its own certificate (`gateway`, `wallet`, `auth`, `transfer`, `notification`) | Only the internal routes/RPCs it is allowed |
| Merchant receiver | Receives our webhooks | Nothing inbound |
| Compromised internal workload | Network access inside the cluster | Limited by mTLS, JWT re-verification, NetworkPolicy, DB roles |
| Malicious webhook URL owner | Chooses the URL we POST to | Attempts SSRF |
| Database administrator | Superuser | Out of scope for application controls; detected by reconciliation |

## 3. Trust boundaries

```mermaid
flowchart LR
    subgraph Internet["Internet: untrusted"]
        U["Users, browsers, merchant backends"]
        MR["Merchant webhook receivers"]
    end
    subgraph Edge["Boundary 1: the edge"]
        GW["Gateway :8080, JWT, rate limits, CORS, limits"]
    end
    subgraph Services["Boundary 2: service mesh, every hop authenticated"]
        AU["Auth :8082 and mTLS :9082"]
        WA["Wallet REST :8081, gRPC mTLS :9081, mTLS :9091"]
        TR["Transfer :8083 and mTLS :9083"]
        NO["Notification :8084"]
        WH["Webhook :8085"]
    end
    subgraph Ops["Boundary 3: back office"]
        OPS["Ops and finance tools, cert ops"]
    end
    subgraph Data["Boundary 4: data stores, one database and two roles per service"]
        PG[("Postgres")]
        RD[("Redis")]
        NT[("NATS JetStream")]
    end
    U -- "HTTPS via load balancer" --> GW
    GW -- "gRPC mTLS + user JWT" --> WA
    GW -- "HTTP + user JWT" --> AU
    GW -- "HTTP + user JWT" --> TR
    GW -- "HTTP + user JWT" --> WH
    GW -- "HTTP + user JWT, fx and statements" --> WA
    TR -- "gRPC mTLS as transfer" --> WA
    NO -- "HTTPS mTLS as notification" --> AU
    OPS -- "mTLS as ops" --> WA
    OPS -- "mTLS as ops + reviewer JWT" --> TR
    WH -- "signed POST, SSRF-checked dialer" --> MR
    AU --> PG
    WA --> PG
    TR --> PG
    NO --> PG
    WH --> PG
    WA --> RD
    TR --> RD
    GW --> RD
    WA --> NT
    TR --> NT
    NO --> NT
    WH --> NT
```

Design principle, stated in [mtls.go](../../internal/platform/mtls/mtls.go): **being inside our network proves nothing.** Every service re-verifies the user's JWT itself, and internal APIs check the caller's certificate.

---

## 4. Threat model (STRIDE)

| # | Category | Threat | Mitigation | Code |
|---|---|---|---|---|
| S1 | Spoofing | Forged access token | EdDSA signature with a key only auth holds; `kid` must match; `iss`, `aud`, `exp`, `iat` required; only `EdDSA` accepted (no `alg: none` downgrade) | [authn.go](../../internal/platform/authn/authn.go) |
| S2 | Spoofing | Stolen refresh token replayed | One-time use with rotation; reuse revokes the whole family | [auth/service.go](../../internal/auth/service.go) |
| S3 | Spoofing | Internal service impersonation | mTLS with TLS 1.3, CA-signed cert whose single DNS SAN is the service name; per-route allowlists | [mtls](../../internal/platform/mtls) |
| S4 | Spoofing | Reviewer identity typed into a request body | Reviewer taken from the verified JWT only | [transfer/http.go](../../internal/transfer/http.go) |
| S5 | Spoofing | Forged webhook to a merchant | HMAC-SHA256 Standard Webhooks signature with per-endpoint secret, 5 min timestamp tolerance | [signature.go](../../internal/webhook/signature/signature.go) |
| S6 | Spoofing | Client-supplied `X-Forwarded-*` | `httputil.ReverseProxy.Rewrite` with `SetXForwarded` drops incoming forwarding headers | [proxy.go](../../internal/gateway/proxy.go) |
| T1 | Tampering | Rewriting ledger history | Append-only triggers **and** `REVOKE UPDATE, DELETE` from `wallet_app` | migrations 000001, 000009 |
| T2 | Tampering | Unbalanced posting via a bug | Deferred balance triggers reject at `COMMIT`; nightly reconciliation | [ledger](../../db/wallet/migrations/000001_init_ledger.up.sql), [reconcile.go](../../internal/wallet/reconcile.go) |
| T3 | Tampering | Retried request with altered body under the same key | Request fingerprint; mismatch → `422 idempotency_key_reused` | [idempotency.go](../../internal/platform/idempotency/idempotency.go) |
| T4 | Tampering | Changing FX terms after quoting | Client sends only the quote ID; terms are read from the locked row | [wallet/fx.go](../../internal/wallet/fx.go) |
| T5 | Tampering | Altering audit trail or step history | `audit_log`: `transfer_app` may only `INSERT`; `transfer_steps`, `risk_decisions`: `UPDATE`, `DELETE` revoked | [000005_audit_log.up.sql](../../db/transfer/migrations/000005_audit_log.up.sql) |
| T6 | Tampering | Granting oneself the reviewer role | `auth_app` has no `UPDATE` on `users`; roles are granted by an admin by hand; `CHECK (roles <@ ARRAY['reviewer'])` | [000003_roles.up.sql](../../db/auth/migrations/000003_roles.up.sql) |
| R1 | Repudiation | "I didn't approve that transfer" | `audit_log` row with actor, action, target, details, mTLS client, request ID, trace ID, in the same transaction as the decision | [audit.go](../../internal/platform/audit/audit.go) |
| R2 | Repudiation | Disputed saga outcome | `transfer_steps` keeps every try; `risk_decisions` every decision with reasons | [transfer/store.go](../../internal/transfer/store.go) |
| I1 | Info disclosure | Reading other users' wallets/transfers/webhooks | Ownership scoping; other people's resources are `404`, not `403` | [wallet/service.go](../../internal/wallet/service.go) |
| I2 | Info disclosure | Account enumeration via login | Same error and same timing for unknown email and wrong password (dummy hash) | [auth/service.go](../../internal/auth/service.go) |
| I3 | Info disclosure | Credential database leak | argon2id passwords; refresh tokens stored as SHA-256 only | [password.go](../../internal/auth/password.go), [tokens.go](../../internal/auth/tokens.go) |
| I4 | Info disclosure | Internal details in errors | 5xx return `internal server error`; upstream addresses and TLS errors only logged | [httpx/errors.go](../../internal/platform/httpx/errors.go), [gateway/errors.go](../../internal/gateway/errors.go) |
| I5 | Info disclosure | Sensitive values in traces | Query spans record SQL text but never arguments | [postgres/tracing.go](../../internal/platform/postgres/tracing.go) |
| I6 | Info disclosure | Caching tokens or statements | `Cache-Control: no-store` on token responses and CSV downloads | [auth/http.go](../../internal/auth/http.go), [wallet/http.go](../../internal/wallet/http.go) |
| I7 | Info disclosure | Webhook secret re-exposure | Secret returned once on creation; `ListEndpoints` never selects it | [webhooks.sql](../../db/webhook/queries/webhooks.sql) |
| I8 | Info disclosure | SSRF reading cloud metadata | Link-local always blocked at dial time; private/loopback blocked in production | [webhook/client.go](../../internal/webhook/client.go) |
| D1 | Denial of service | Credential stuffing / brute force | Per-IP token bucket on public routes (20/min default) | [ratelimit.go](../../internal/gateway/ratelimit.go) |
| D2 | Denial of service | API abuse by a user | Per-user token bucket (120/min) | same |
| D3 | Denial of service | Slowloris, huge headers or bodies | Server timeouts, 16 KiB headers, 64 KiB body at gateway, 1 MiB in services | [cmd/gateway/main.go](../../cmd/gateway/main.go), [httpx/json.go](../../internal/platform/httpx/json.go) |
| D4 | Denial of service | Memory exhaustion via argon2 | Hash concurrency limited to `GOMAXPROCS` slots; waits respect cancellation | [password.go](../../internal/auth/password.go) |
| D5 | Denial of service | Reports starving payments | Separate reports pool (`WALLET_DB_REPORT_CONNS`) | [cmd/wallet/main.go](../../cmd/wallet/main.go) |
| D6 | Denial of service | Slow webhook receiver tying up workers | 10 s client timeout, at most 64 KiB of response read, batch of 20 | [worker.go](../../internal/webhook/worker.go) |
| E1 | Elevation | Calling internal APIs from the internet | Gateway never routes `/internal/`; internal routes require mTLS peer allowlist even on plain ports | [mtls/authz.go](../../internal/platform/mtls/authz.go) |
| E2 | Elevation | A service using more DB power than it needs | Separate owner (migrations) and app (runtime) roles | [deploy/postgres](../../deploy/postgres) |
| E3 | Elevation | Container escape primitives | Distroless nonroot, read-only rootfs, all capabilities dropped, no-new-privileges, seccomp | [Dockerfile](../../Dockerfile), [deployment.yaml](../../deploy/helm/payments/templates/deployment.yaml) |
| E4 | Elevation | Fraudulent large or rapid transfers | Risk engine: deny or manual review, fails *safe* (review) when Redis is down | [risk](../../internal/transfer/risk) |

---

## 5. Authentication

### Access tokens

| Property | Value | Code |
|---|---|---|
| Format | JWT | [tokens.go](../../internal/auth/tokens.go) |
| Algorithm | EdDSA (Ed25519); the parser accepts **only** `EdDSA` | `jwt.WithValidMethods` in [authn.go](../../internal/platform/authn/authn.go) |
| Signing key | Ed25519 private key, PKCS#8 PEM, **only** in the auth service (`AUTH_PRIVATE_KEY_FILE`) | |
| Verification key | Public key (PKIX PEM) in gateway, wallet, transfer, webhook (`*_AUTH_PUBLIC_KEY_FILE`) — verification needs no call to auth | |
| `kid` header | First 8 bytes of SHA-256 of the public key, base64url; must equal the verifier's | `authn.KeyID` |
| `iss` / `aud` | `payments-auth` / `payments-api`, both required | `authn.Issuer`, `authn.Audience` |
| `sub` | User UUID; non-UUID subject is rejected | `Verifier.Verify` |
| `jti` | Random UUID per token, for logs and audits | `Signer.Issue` |
| `roles` | e.g. `["reviewer"]`; re-read from `users` at every issue | `Service.issue` |
| Lifetime | `AUTH_ACCESS_TOKEN_TTL`, default 15 min, **must be 1 min–1 h** (config refuses otherwise) | [cmd/auth/config.go](../../cmd/auth/config.go) |
| Clock skew | 30 s leeway | `jwt.WithLeeway` |
| Transport | `Authorization: Bearer <token>`; gRPC metadata `authorization` | `bearer()`, `UnaryInterceptor` |
| Failure response | `401` + `WWW-Authenticate: Bearer error="invalid_token"`; the reason is logged, not returned | `Verifier.Require` |

### Refresh tokens

| Property | Value |
|---|---|
| Entropy | 32 bytes from `crypto/rand` (256 bits), base64url (43 chars) |
| Storage | SHA-256 hash only (`token_hash bytea UNIQUE`) — a fast hash suffices because the token is unguessable |
| Lifetime | `AUTH_REFRESH_TOKEN_TTL`, default 30 days, must exceed the access TTL |
| Rotation | Each refresh retires the old token (`rotated_at`) and issues a child in the same `family_id` |
| Reuse | Presenting a rotated token revokes the **entire family** and is committed even though the request fails |
| Logout | Revokes the family; unknown tokens are not an error |
| Concurrency | `FOR UPDATE` row lock so parallel refreshes serialize |

```mermaid
stateDiagram-v2
    [*] --> active: login, new family
    active --> rotated: refresh, child issued in same family
    rotated --> revoked_family: presented again, reuse detected
    active --> revoked_family: logout, or reuse elsewhere in the family
    active --> expired: expires_at passes
    revoked_family --> [*]
    expired --> [*]
```

### Where tokens are verified

| Component | Verifies JWT | How |
|---|---|---|
| Gateway | every private route | `Verifier.Require` before the per-user limiter |
| Wallet REST `/v1/` | yes | `verifier.Require(httpx.Routes(api))` |
| Wallet gRPC `WalletService` | yes | `verifier.UnaryInterceptor`, gateway forwards the user's header |
| Wallet gRPC `HoldService`, `Health` | **no** — trusted via mTLS (`transfer` only) | listed in `noToken`; sagas act for users who may be long gone |
| Auth `/v1/auth/me` | yes | `h.verifier.Require` with its own public key |
| Transfer `/v1/` and `/internal/` | yes; internal also needs role `reviewer` | [cmd/transfer/main.go](../../cmd/transfer/main.go) |
| Webhook `/v1/` | yes | [cmd/webhook/main.go](../../cmd/webhook/main.go) |

---

## 6. Password storage

| Aspect | Choice | Code |
|---|---|---|
| Algorithm | argon2id (`golang.org/x/crypto/argon2`) | [password.go](../../internal/auth/password.go) |
| Parameters | RFC 9106 second recommendation: `m = 64 MiB`, `t = 3`, `p = 4`; ~50 ms per hash | `DefaultParams` |
| Salt / key | 16-byte random salt / 32-byte key | `saltLen`, `keyLen` |
| Encoding | PHC string `$argon2id$v=19$m=65536,t=3,p=4$<salt>$<hash>` — params travel with the hash, so they can be raised later and old hashes still verify | `HashPassword` |
| Comparison | `subtle.ConstantTimeCompare` | `VerifyPassword` |
| Memory protection | `hashSlots` channel sized `GOMAXPROCS`: a login burst queues instead of allocating 64 MiB each | `derive` |
| Unknown email | Verifies against a dummy hash, so timing matches a wrong password | `Service.Login` |
| Policy | 12–128 Unicode characters; **no composition rules** ("length is what makes a password strong") | `Service.Register` |
| Email | `citext` (case-insensitive unique), ≤ 254 chars, must round-trip `net/mail` parsing exactly | migration 000001, `Register` |

---

## 7. Authorization

### Ownership (row-level, in code)

```mermaid
flowchart TD
    REQ["Request with user U"] --> AS["Service.As U"]
    AS --> GET["store.Account id"]
    GET --> K{"kind = wallet?"}
    K -- no, system account --> NF["404 wallet not found"]
    K -- yes --> O{"owner_id = U?"}
    O -- no --> NF
    O -- yes --> OK["proceed"]
```

| Resource | Rule | Not owned ⇒ |
|---|---|---|
| Wallet read, balance, entries, statement, deposit, send | `Service.As(user)` sees only the user's wallets ([service.go](../../internal/wallet/service.go)); system accounts are invisible to everyone | `404 not_found` |
| Transfer receiver | Money can go to **anyone's** wallet: looked up without a user | — |
| Hold capture destination | Any wallet | — |
| Transfer status | `GET /v1/transfers/{id}` compares `t.UserID` with the caller | `404` |
| FX quote | `LockQuote WHERE id = $1 AND owner_id = $2`; conversion uses only the owner's wallets | `404` / `wallet_required` |
| Webhook endpoints, deliveries, replay | Every query filters by `user_id` | `404` |
| A route that forgot `Require` | `caller()` returns `uuid.Nil`, who owns nothing — **fails closed** | `404` |

Returning `404` rather than `403` means an attacker cannot even confirm a resource exists.

### Roles (RBAC)

| Role | Grants | Enforced | Granted by |
|---|---|---|---|
| *(none)* | Move one's own money | ownership checks | registration |
| `reviewer` | Approve/reject transfers in review | `authn.RequireRole("reviewer")` behind `mtls.Allow("ops")` and `Verifier.Require` | An administrator, by hand, in SQL: `auth_app` has **no `UPDATE` on `users`** |

Roles are embedded in access tokens at issue time, so removing a role takes effect at the next token, at most `AUTH_ACCESS_TOKEN_TTL` later. The `CHECK (roles <@ ARRAY['reviewer'])` constraint rejects typos (e.g. `reveiwer`) before they lock someone out.

---

## 8. Service-to-service mTLS

### Certificates

| Aspect | Detail | Code |
|---|---|---|
| CA | ECDSA P-256, created by `make certs` → `go run ./cmd/devca`; **its private key exists only in memory** and is gone when devca exits | [devca.go](../../internal/platform/mtls/devca/devca.go) |
| Per-service cert | ECDSA P-256, CN and the **single** DNS SAN = service name, `ServerAuth` + `ClientAuth` EKUs, valid 7 days by default | `CA.Write` |
| Files | `secrets/tls/<name>/{ca.pem, cert.pem, key.pem}`, directory `0700`, key `0600` | |
| Issued for | `gateway wallet auth transfer notification ops` (Makefile `certs`) | [Makefile](../../Makefile) |
| TLS | **TLS 1.3 only**; servers `RequireAndVerifyClientCert`; clients verify the server name | [mtls.go](../../internal/platform/mtls/mtls.go) |
| Identity | `mtls.Peer` = the one DNS name of the verified leaf; anything else is `""` | [authz.go](../../internal/platform/mtls/authz.go) |
| Renewal | Run `make certs` again and restart services | |

### Who may call what

**gRPC (wallet `:9081`)** — `mtls.Authorize` in [cmd/wallet/main.go](../../cmd/wallet/main.go). A service not listed cannot be called at all.

| gRPC service | Allowed peers | JWT also required |
|---|---|---|
| `wallet.v1.WalletService` | `gateway` | yes |
| `wallet.v1.HoldService` | `transfer` | no |
| `grpc.health.v1.Health` | `gateway`, `transfer` | no |

**Internal HTTP** — `mtls.Allow`. These routes are mounted on the same mux as the plain-HTTP port, but `Allow` refuses any request without a verified certificate (`r.TLS == nil` → peer `""` → `403`), so only the mTLS listener is a usable way in.

| Service | Listener | Route | Allowed peers | Extra |
|---|---|---|---|---|
| wallet | `:9091` | `GET /internal/trial-balance.csv` | `ops` | |
| wallet | `:9091` | `/internal/debug/pprof/…` | `ops` | |
| auth | `:9082` | `GET /internal/users/{id}` | `notification` | |
| transfer | `:9083` | `POST /internal/transfers/{id}/approve`, `/reject` | `ops` | JWT + role `reviewer` |
| transfer | `:9083` | `/internal/debug/pprof/…` | `ops` | |
| gateway | `:9088` | `/internal/debug/pprof/…` | `ops` | |

Refusals are logged as `caller refused` with the peer and path — "misconfigured, or someone probing: either way, worth an alert".

```mermaid
flowchart LR
    gateway -- "WalletService, Health" --> wallet
    transfer -- "HoldService, Health" --> wallet
    notification -- "/internal/users" --> auth
    ops -- "trial balance, pprof" --> wallet
    ops -- "review API, pprof" --> transfer
    ops -- "pprof" --> gw2["gateway :9088"]
```

---

## 9. Database least privilege

Every service has **its own database** and **two roles** ([deploy/postgres](../../deploy/postgres)):

| Role | Used by | Privileges |
|---|---|---|
| `<svc>_owner` | The one-shot `-migrate` step only (Compose `*-migrate`, Kubernetes `initContainer`, `owner-url` secret key) | Owns the database and schema |
| `<svc>_app` | The running service | `CONNECT` to its own database only; default privileges `SELECT, INSERT, UPDATE, DELETE` on tables — **data, never schema** |

`CONNECT` is revoked from `PUBLIC` on all five databases, so no service can connect to another's database.

Tightened further by migrations:

| Table(s) | Restriction | Migration |
|---|---|---|
| `transactions`, `entries` | `UPDATE`, `DELETE` revoked from `wallet_app` (plus append-only triggers) | wallet 000009, 000001 |
| `users` | `UPDATE` revoked from `auth_app` | auth 000003 |
| `audit_log` | `ALL` revoked, then only `INSERT` granted to `transfer_app` (not even `SELECT`) | transfer 000005 |
| `transfer_steps`, `risk_decisions` | `UPDATE`, `DELETE` revoked from `transfer_app` | transfer 000005 |

`TestRuntimeRole` ([role_test.go](../../internal/wallet/role_test.go)) connects as `wallet_app` and proves it cannot rewrite history.

---

## 10. Audit logging

[`audit.Record`](../../internal/platform/audit/audit.go) writes to `audit_log` **in the caller's transaction**, so the action and its record commit together or not at all.

| Column | Source |
|---|---|
| `at` | `now()` |
| `actor` | Reviewer's user ID (from the JWT) |
| `action` | `transfer.approve` / `transfer.reject` |
| `target` | Transfer ID |
| `details` | `{note, amount, currency, user_id}` |
| `client` | mTLS peer name (`ops`) |
| `request_id` | `X-Request-ID` |
| `trace_id` | OpenTelemetry trace ID |

`TestReviewAudited` verifies the row. Currently only review verdicts are audited; logins, role changes (done by hand in SQL) and webhook endpoint changes are not.

---

## 11. Edge hardening

All in [internal/gateway](../../internal/gateway) and [cmd/gateway](../../cmd/gateway).

| Control | Detail |
|---|---|
| Security headers | `X-Content-Type-Options: nosniff`, `X-Frame-Options: DENY`, `Content-Security-Policy: default-src 'none'; frame-ancestors 'none'`, `Referrer-Policy: no-referrer`, `Strict-Transport-Security: max-age=63072000; includeSubDomains` |
| CORS | Exact-match allowlist `GATEWAY_CORS_ORIGINS` (default `http://localhost:5173`); methods `GET, POST`; headers `Authorization, Content-Type, Idempotency-Key, X-Request-ID`; exposes `X-Request-ID, Retry-After, X-RateLimit-Limit, X-RateLimit-Remaining, Idempotent-Replayed`; `Vary: Origin`; preflight cached 600 s; preflights never reach routes |
| Rate limiting | Redis token bucket (Lua, atomic, Redis clock). Public routes per IP `GATEWAY_IP_LIMIT` = 20/min; private per user `GATEWAY_USER_LIMIT` = 120/min. `429 rate_limited` + `Retry-After`. **Fails open** if Redis is down |
| Body size | 64 KiB at the gateway (`limitBody`), 1 MiB in services (`DecodeJSON`) → `413 body_too_large` |
| Strict JSON | `DisallowUnknownFields`, exactly one JSON value |
| Server timeouts | `ReadHeaderTimeout` 5 s, `ReadTimeout` 10 s, `WriteTimeout` 15 s, `IdleTimeout` 60 s, `MaxHeaderBytes` 16 KiB |
| Per-route timeouts | 3–5 s (1 min for statements), propagated upstream via context |
| Trace context | Public endpoint: the client's `traceparent` is only *linked*; we start our own trace and choose sampling |
| Forwarding headers | Client-supplied `X-Forwarded-*` dropped by `Rewrite` + `SetXForwarded` |
| Request IDs | Accepted only if ≤ 64 chars of `[A-Za-z0-9_-]`, otherwise replaced — it is copied into logs and responses |
| Internal routes | Not routed: `/internal/...` on `:8080` → `404` |
| Metrics/probes | On a separate port `:9080`, never exposed through the public Service |
| Proxy errors | Upstream addresses/TLS errors logged, client gets `502 upstream_unavailable` / `504 upstream_timeout` |
| Kubernetes exposure | Only `gateway-public` (one port, 80 → http) |

---

## 12. Input validation

| Input | Rule | Code |
|---|---|---|
| Money amounts | Integer minor units, `> 0`, `≤ 100,000,000` (`MaxAmount`, a million dollars) | [wallet/service.go](../../internal/wallet/service.go), [transfer/http.go](../../internal/transfer/http.go) |
| Currency | `^[A-Z]{3}$` and must have a `settlement` (wallets) or `fx` (quotes) system account; must match the wallet's currency explicitly ("500 can never quietly become 500 yen") | same |
| IDs | UUID parse; a malformed ID in a URL is `404`, in a body `422` | |
| Email | `net/mail` round-trip, ≤ 254 | [auth/service.go](../../internal/auth/service.go) |
| Password | 12–128 runes | same |
| Pagination cursor | Base64url of a positive int64, must re-encode identically; fuzzed by `FuzzDecodeCursor` | [service.go](../../internal/wallet/service.go), [cursor_test.go](../../internal/wallet/cursor_test.go) |
| Page size | 1–100 | |
| Statement period | Dates `YYYY-MM-DD`, `to ≥ from`, at most a year | [wallet/http.go](../../internal/wallet/http.go) |
| FX quote | Exactly one of `sell_amount`/`buy_amount`, different currencies | [wallet/fx.go](../../internal/wallet/fx.go) |
| Idempotency key | 1–255 chars | |
| Review note | Required | [transfer/http.go](../../internal/transfer/http.go) |
| Webhook URL / event types | See §14; event types from a fixed allowlist | [webhook/api.go](../../internal/webhook/api.go) |
| Configuration | Typed, range-checked, all errors reported together | [config.go](../../internal/platform/config/config.go) |
| Database | `CHECK` constraints mirror the rules (currency regex, positive amounts, state lists) | migrations |

Validation errors return `422 invalid_input` with a `fields` map, all problems at once.

---

## 13. Money integrity controls

| Control | Purpose |
|---|---|
| Integers in minor units, never floats; FX rates are exact decimals (`fx.Rate`, 10 decimal places) and arithmetic uses `math/big` | No rounding drift, no silent overflow |
| Rounding direction: payouts down, charges up | "The fraction of a cent in between is never ours to give away" |
| Double-entry with deferred per-currency balance triggers | Money is never created or destroyed by a bug |
| Row locks in a global order; balance re-checked under lock | No overdraft through races |
| Idempotency keys / hold IDs / unique transfer keys | No double moves |
| Holds account for in-flight money; reconciliation checks it equals open holds | Money in transit is accounted for |
| Nightly reconciliation (5 checks) and `reconciliation_discrepancies` gauge | Detects anything that got past the above, including tampering by a superuser (`TestReconcileFindsTampering`) |
| Frozen wallets cannot send or receive (release back is still allowed) | Containment |
| Development FX rates refused when `APP_ENV=production` | Made-up prices can never price real money ([provider.go](../../internal/fx/provider.go)) |

---

## 14. Webhook security

### Signing

| Aspect | Detail |
|---|---|
| Scheme | Standard Webhooks: `v1,` + base64 HMAC-SHA256 over `"{id}.{timestamp}.{body}"` |
| Headers | `Webhook-Id` (event ID, stable across retries/replays), `Webhook-Timestamp` (Unix seconds), `Webhook-Signature` (space-separated list to allow secret rotation) |
| Secret | `whsec_` + base64 of 32 random bytes; returned **once** on creation |
| Verification | Raw body before decoding; ±5 min tolerance; constant-time `hmac.Equal` — see [signature.go](../../internal/webhook/signature/signature.go) and the reference receiver [cmd/webhook-receiver](../../cmd/webhook-receiver/main.go) |

### SSRF defences

```mermaid
flowchart TD
    URL["Endpoint URL from the user"] --> P{"absolute http or https?"}
    P -- no --> X1["422"]
    P -- yes --> HS{"production and not https?"}
    HS -- yes --> X2["422 must be https"]
    HS -- no --> UI{"userinfo in URL?"}
    UI -- yes --> X3["422"]
    UI -- no --> IP{"host is a literal IP?"}
    IP -- yes --> CA["checkAddr at registration"]
    IP -- no --> SAVE["saved: a name is checked at every dial"]
    CA --> SAVE
    SAVE --> DIAL["Each delivery: DNS resolves, dialer Control hook gets the real IP"]
    DIAL --> CHK{"unspecified, link-local, multicast?"}
    CHK -- yes --> BLK["connection refused"]
    CHK -- no --> PROD{"production and loopback or private?"}
    PROD -- yes --> BLK
    PROD -- no --> SEND["POST, no proxy, no redirects, 10s, read at most 64 KiB"]
```

| Defence | Why |
|---|---|
| Check at **dial time** via `net.Dialer.Control` | Defeats DNS names that resolve to internal IPs, and DNS rebinding after registration |
| Link-local always blocked (`169.254.169.254`) | Cloud metadata service, even in development |
| Loopback and RFC 1918 private blocked in production | Our own network |
| No proxy from the environment | A proxy would connect on our behalf, unchecked |
| Redirects not followed (`ErrUseLastResponse`) | A redirect is treated as a failure, not a hop to somewhere else |
| `User-Agent: payments-webhooks/1` | Identifiable traffic |

[api/webhooks.http](../../api/webhooks.http) includes an attempt to register `http://169.254.169.254/latest/meta-data/`, which is refused.

---

## 15. Output safety: CSV, errors, logs, traces

| Concern | Control |
|---|---|
| CSV formula injection | Statement descriptions starting with `=`, `+`, `-`, `@`, tab or CR are prefixed with `'` ([report.go](../../internal/wallet/report.go)) |
| Truncated downloads | Mid-stream errors abort the connection (`http.ErrAbortHandler`) so a partial file never looks complete |
| Error bodies | Stable `code`, human `message`, `request_id`; 5xx messages replaced with `internal server error`; gRPC internals become `Internal: internal error` |
| Logs | Structured `slog`; user ID, request ID, peer, trace/span IDs attached from context; token refusal reasons logged server-side only |
| Traces | SQL text without arguments; no request bodies recorded |
| Existence leaks | Other users' resources and system accounts return `404` |

---

## 16. Secrets management

| Secret | Created by | Stored | Delivered to | Never |
|---|---|---|---|---|
| Ed25519 signing key | `make keys` (`openssl genpkey`, `umask 077`, refuses to overwrite) | `secrets/auth_ed25519.pem` | auth only: Compose secret `auth_private_key`, k8s Secret `auth-private-key` | in images or git |
| Ed25519 public key | `make keys` | `secrets/auth_ed25519.pub.pem` | gateway, wallet, transfer, webhook | — |
| mTLS material | `make certs` | `secrets/tls/<svc>/` | Compose secrets `<svc>_tls`, k8s Secrets `<svc>-tls` | — |
| DB URLs | `make k8s-secrets` | k8s Secrets `<svc>-db` keys `url`, `owner-url` | env via `secretKeyRef` | in the Helm chart or ConfigMaps |
| Webhook secrets | `signature.NewSecret()` | `webhook_endpoints.secret` | the user, once | in list responses |

- `.gitignore` excludes `secrets/` and `.env`.
- `.dockerignore` is an **allowlist** (`go.mod`, `go.sum`, `cmd/`, `db/`, `gen/`, `internal/` only), so a new secret file can't slip into a build context.
- Files are mounted read-only under `/run/secrets` (Kubernetes `defaultMode: 0440`).

---

## 17. Container and cluster hardening

| Layer | Control | File |
|---|---|---|
| Image | Multi-stage; final `gcr.io/distroless/static-debian12:nonroot`: no shell, no package manager; static binary (`CGO_ENABLED=0`), `-trimpath`, stripped | [Dockerfile](../../Dockerfile) |
| Compose | `read_only: true`, `cap_drop: [ALL]`, `security_opt: [no-new-privileges:true]` | [docker-compose.yml](../../docker-compose.yml) |
| Pod | `runAsNonRoot`, UID/GID 65532, `seccompProfile: RuntimeDefault`, `automountServiceAccountToken: false` | [deployment.yaml](../../deploy/helm/payments/templates/deployment.yaml) |
| Container | `allowPrivilegeEscalation: false`, `readOnlyRootFilesystem: true`, `capabilities.drop: [ALL]` (also for the migrate init container) | same |
| Resources | Memory limits; `GOMEMLIMIT` from the limit so the GC works harder before the OOM killer | same |
| Network | `NetworkPolicy infra`: Postgres, Redis, NATS accept ingress only from pods labelled `app.kubernetes.io/part-of: payments` | [deploy/kind/infra.yaml](../../deploy/kind/infra.yaml) |
| Exposure | Only the gateway has a public Service | [service.yaml](../../deploy/helm/payments/templates/service.yaml) |
| Image tags | Git SHA / `git describe`, never `latest`; chart `required` on `image.tag` | [Makefile](../../Makefile), [deployment.yaml](../../deploy/helm/payments/templates/deployment.yaml) |
| gRPC reflection | Only when `APP_ENV=development` | [cmd/wallet/main.go](../../cmd/wallet/main.go) |

---

## 18. Supply chain and CI

[.github/workflows/ci.yml](../../.github/workflows/ci.yml):

| Control | Detail |
|---|---|
| Pinned actions | Every `uses:` pinned to a commit SHA ("a tag can be moved, a commit can't") |
| Least-privilege token | Workflow `permissions: contents: read`; only the `images` job gets `packages: write` |
| Dependency integrity | `go mod verify` |
| Known vulnerabilities | `go tool govulncheck ./...` on every PR, every push to main, and **daily at 06:00** (cron) because new CVEs appear in unchanged code |
| Static analysis | `go vet`, `staticcheck` (config: [staticcheck.conf](../../staticcheck.conf)) |
| Contract safety | `buf lint` and, on PRs, `buf breaking` against the base branch |
| Tests | Unit, then the full suite under `-race` with real Postgres/NATS/Redis containers |
| Images | Built for every service; pushed to GHCR only from `main`, tagged with the commit SHA |
| Load regression | k6 against the full Compose stack; thresholds fail the job |
| Toolchain | Go version taken from `go.mod` only; tools (`staticcheck`, `govulncheck`) pinned via the `tool` directive in `go.mod` |

---

## 19. Development-only conveniences

These are deliberate for local use and **must not** reach production:

| Item | Where |
|---|---|
| Database role passwords equal to role names (`wallet_app`/`wallet_app`, …) and superuser `payments`/`payments` | [00-roles.sql](../../deploy/postgres/00-roles.sql), [docker-compose.yml](../../docker-compose.yml), `make k8s-secrets` |
| `sslmode=disable` on every Postgres DSN | Compose, Makefile |
| Grafana anonymous access as **Admin**, login form disabled | [docker-compose.yml](../../docker-compose.yml) |
| Mailpit catches all email | Compose, kind |
| Every port published on the host (8080–8085, 9080–9091, 5432, 6379, 4222, …) | Compose |
| Development FX rates (refused in production by code) | [devrates.json](../../internal/fx/devrates.json) |
| gRPC reflection (off in production by code) | wallet |
| Plain-HTTP webhook URLs and private addresses allowed (refused in production by code) | [webhook/client.go](../../internal/webhook/client.go) |
| 7-day development CA | `make certs` |

---

## 20. Known gaps and hardening backlog

Honest list of what the code does **not** do today, roughly by priority.

| # | Gap | Risk | Suggested remedy |
|---|---|---|---|
| G1 | Gateway → auth, transfer, webhook and wallet REST (`:8081`) is **plain HTTP** inside the network. Safety relies on every service re-verifying the user's JWT. | A network attacker inside the cluster can observe tokens and data in transit | Serve these APIs over mTLS too (the gateway already holds a client cert) or put a mesh in front |
| G2 | The wallet REST API on `:8081` accepts JWT-authenticated requests from anywhere that can reach it, bypassing the gateway's rate limits | Abuse from inside the network | NetworkPolicy so only the gateway may reach service ports; or mTLS `Allow("gateway")` on `/v1/` |
| G3 | The webhook service has **no mTLS** (no TLS dir, no cert issued) | Same as G1 | Issue a `webhook` cert, serve over mTLS |
| G4 | Single Ed25519 signing key; verifiers accept exactly one `kid` — no JWKS, no overlap during rotation | Key rotation requires a coordinated restart; tokens signed with the old key fail immediately | Accept a set of public keys by `kid` |
| G5 | No access-token revocation: logout and role removal take up to the token TTL to bite | Up to 15 min of continued access | Short TTL (already), or a revocation list keyed by `jti` |
| G6 | Registration returns `409 email already registered`, so emails can be enumerated through `/v1/auth/register` (login is enumeration-safe) | Privacy, targeted phishing | Return a uniform response and send a "you already have an account" email |
| G7 | No account lockout, CAPTCHA or per-account login throttling — only per-IP rate limits | Distributed credential stuffing | Per-email throttling / lockout with backoff |
| G8 | Per-IP rate limiting keys on `RemoteAddr`. Behind a load balancer that doesn't preserve client IPs, all clients share one bucket | Either global throttling or ineffective limits | Trust a configured proxy's `X-Forwarded-For`, or use PROXY protocol |
| G9 | Rate limiter fails open when Redis is down | Brute force window during a Redis outage | Local in-memory fallback limiter |
| G10 | Postgres (`sslmode=disable`), Redis and NATS connections are unauthenticated/unencrypted in the provided environments | Data in transit, rogue clients | TLS + auth on all three; managed services in production |
| G11 | Webhook secrets stored in plaintext in `webhook_endpoints.secret` (they must be recoverable to sign) | DB read access ⇒ ability to forge webhooks | Envelope-encrypt with a KMS key |
| G12 | Idempotency response bodies (transaction details) stored in Postgres for 24 h and Redis for 1 h, unencrypted | Data exposure on store compromise | Accept, or encrypt at rest |
| G13 | `HoldService` RPCs carry no user token — trust is entirely the `transfer` certificate | A stolen `transfer` key could move any user's money | Short-lived certs from a real CA, cert-bound sagas, or signed saga commands |
| G14 | Audit log covers review verdicts only | Incomplete trail for logins, role grants, webhook changes | Extend `audit.Record` to those actions; role grants via an audited admin API |
| G15 | NetworkPolicy exists only for infrastructure pods; service-to-service traffic is not restricted at L3/L4 | Lateral movement | Default-deny policies per service |
| G16 | Development CA's 7-day certs and manual renewal | Operational outage when certs expire | cert-manager / SPIFFE with automatic rotation |
| G17 | Grafana anonymous admin, Mailpit, default passwords (see §19) | Only if copied to production | Separate production values; secret manager |
