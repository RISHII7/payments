# Auth service

The auth service owns users and their credentials. It registers users with an email and a password, stores only an argon2id hash of the password, and on login issues two tokens: a short-lived **access token** (a JWT signed with the service's Ed25519 private key, which every other service verifies with the public key alone) and a long-lived, single-use, opaque **refresh token** that rotates on every use and revokes its whole session family if it is ever replayed. It also tells the notification service, over mutual TLS, where to email a user. No other service ever holds the signing key.

Source: [`cmd/auth`](../../cmd/auth), [`internal/auth`](../../internal/auth), [`internal/platform/authn`](../../internal/platform/authn).

## Contents

- [Responsibilities and boundaries](#responsibilities-and-boundaries)
- [Component diagram](#component-diagram)
- [Listeners and ports](#listeners-and-ports)
- [Routes](#routes)
- [Registration](#registration)
- [Password hashing](#password-hashing)
- [Login and the timing defense](#login-and-the-timing-defense)
- [Access tokens](#access-tokens)
- [Refresh tokens: rotation and reuse detection](#refresh-tokens-rotation-and-reuse-detection)
- [Logout](#logout)
- [Roles](#roles)
- [Internal user lookup](#internal-user-lookup)
- [Database](#database)
- [Startup and shutdown](#startup-and-shutdown)
- [Configuration](#configuration)
- [Metrics](#metrics)
- [Failure behaviour](#failure-behaviour)
- [Limitations and known gaps](#limitations-and-known-gaps)

## Responsibilities and boundaries

| Owns | Never does |
|---|---|
| The `users` table: ID, email (case-insensitive unique), password hash, roles | Store a plaintext password, or a refresh token in plaintext |
| Signing access tokens with the Ed25519 private key | Share the private key with any other service |
| Refresh token families: rotation, reuse detection, revocation | Verify access tokens for other services (they verify locally) |
| Answering "what is this user's email?" for the notification service | Grant roles through an API: `auth_app` cannot `UPDATE users` |

It uses Postgres only: no Redis, no NATS.

## Component diagram

```mermaid
flowchart TB
    subgraph process["auth process"]
        main["cmd/auth/main.go"]
        subgraph srv["http.Server, one handler on two listeners"]
            mw["Observe, RequestID, AccessLog, Recover"]
            mux["ServeMux"]
            pub["/v1/auth/* Handler"]
            me["GET /v1/auth/me, verifier.Require"]
            internal["/internal/users/{id}, mtls.Allow notification"]
            probes["/healthz /readyz /metrics"]
        end
        svc["auth.Service, Register, Login, Refresh, Logout, User"]
        signer["Signer, Ed25519 private key, TTL"]
        verifier["authn.Verifier, signer public key"]
        hash["HashPassword / VerifyPassword, argon2id, hashSlots"]
    end
    main --> mw
    mw --> mux
    mux --> pub
    mux --> me
    mux --> internal
    mux --> probes
    pub --> svc
    me --> verifier
    me --> svc
    internal --> svc
    svc --> signer
    svc --> hash
    svc --> db[("auth DB, users, refresh_tokens")]
    l1["listener :8082 HTTP"] --> mw
    l2["listener :9082 TLS 1.3 mTLS"] --> mw
```

## Listeners and ports

| Port | Env | Protocol | Reachable routes | Auth |
|---|---|---|---|---|
| `8082` | `AUTH_HTTP_ADDR` | HTTP | `/v1/auth/*`, probes, `/metrics` | public, except `/v1/auth/me` (Bearer JWT) |
| `9082` | `AUTH_INTERNAL_ADDR` | HTTPS mTLS, client cert required | the same handler; `/internal/users/{id}` only works here | client certificate named `notification` |

Both listeners serve the **same** `http.Server`. `mtls.Allow("notification")` inspects `r.TLS`; a request to `/internal/...` on the plain port has no verified peer and gets `403 forbidden`. The gateway reaches auth on `8082`; only the notification service uses `9082`.

## Routes

| Method and path | Auth | Request | Response | Notes |
|---|---|---|---|---|
| `POST /v1/auth/register` | none | `{"email","password"}` | `201 {"id","email","created_at"}` | `409 conflict` if email taken; `422 invalid_input` |
| `POST /v1/auth/login` | none | `{"email","password"}` | `200 {"access_token","token_type":"Bearer","expires_in","refresh_token"}` | `401 unauthenticated` "invalid email or password" |
| `POST /v1/auth/refresh` | none | `{"refresh_token"}` | `200` token response | `401` "invalid refresh token" for unknown, expired, revoked or reused |
| `POST /v1/auth/logout` | none at auth (gateway requires a token) | `{"refresh_token"}` | `204` | Unknown token is not an error |
| `GET /v1/auth/me` | Bearer JWT | — | `200 {"id","email","created_at"}` | |
| `GET /internal/users/{id}` | mTLS `notification` | — | `200 {"id","email","created_at"}` | `404` for unknown or malformed IDs |

Token responses carry `Cache-Control: no-store` and have the shape of an OAuth 2.0 token response so client libraries can read them. Full detail: [api/rest.md](../api/rest.md).

## Registration

[`Service.Register`](../../internal/auth/service.go):

1. Trim spaces from the email.
2. Validate, collecting every problem:
   - email: `net/mail.ParseAddress` must succeed, the parsed address must equal the input exactly (no `"Alice" <a@b>` display names), and length ≤ 254.
   - password: 12 to 128 **characters** (runes, not bytes). No composition rules: "length is what makes a password strong".
3. Hash with argon2id.
4. `INSERT INTO users (email, password_hash)`. A unique violation (`23505`) becomes `ErrEmailTaken` → `409 conflict` "email already registered".

Emails are `citext`, so `Alice@Example.com` and `alice@example.com` are the same account.

## Password hashing

[`password.go`](../../internal/auth/password.go):

| Parameter | Value | Source |
|---|---|---|
| Algorithm | argon2id (`golang.org/x/crypto/argon2`) | |
| Memory | 64 MiB (`64 * 1024` KiB) | RFC 9106's second recommendation |
| Passes (`t`) | 3 | |
| Lanes (`p`) | 4 | |
| Salt | 16 random bytes per hash | `crypto/rand` |
| Key length | 32 bytes | |
| Encoding | PHC string: `$argon2id$v=19$m=65536,t=3,p=4$<salt>$<hash>`, unpadded standard base64 | |

Each stored hash records its own parameters, so the defaults can be raised later and old hashes still verify. Verification re-derives with the stored salt and parameters and compares with `subtle.ConstantTimeCompare`.

**`hashSlots` (memory bulkhead).** A buffered channel of size `runtime.GOMAXPROCS(0)` limits concurrent hashes. Each hash holds 64 MiB, so a burst of logins queues here instead of exhausting memory. Waiting respects the request context: a client that gives up stops waiting.

## Login and the timing defense

```mermaid
flowchart TD
    a["Login email, password"] --> b["GetUserByEmail trimmed email"]
    b -->|no such user| c["VerifyPassword against dummyHash, same cost as a real check"]
    c --> e["401 invalid email or password"]
    b -->|found| d["VerifyPassword against stored hash"]
    d -->|mismatch| e
    d -->|match| f["issue: new family UUID, parent nil"]
    f --> g["200 access + refresh"]
```

At startup `NewService` hashes a random throwaway password (`rand.Text()`) into `dummyHash`. When the email is unknown, login still runs a full argon2id verification against it, so an unknown email and a wrong password take the same time and return the same error. Nobody can discover who has an account.

## Access tokens

Issued by [`Signer.Issue`](../../internal/auth/tokens.go), verified by [`authn.Verifier`](../../internal/platform/authn/authn.go) in every other service.

| Part | Value |
|---|---|
| Algorithm | `EdDSA` (Ed25519) |
| Header `kid` | `KeyID(pub)`: base64url of the first 8 bytes of SHA-256 of the public key; logged at startup as `signing key loaded kid=...` |
| `iss` | `payments-auth` |
| `aud` | `["payments-api"]` |
| `sub` | the user's UUID |
| `iat`, `exp` | now, now + `AUTH_ACCESS_TOKEN_TTL` (15 min default) |
| `jti` | a new UUID per token, for logs and audits |
| `roles` | the user's roles, omitted when empty, e.g. `["reviewer"]` |

Example decoded payload:

```json
{
  "iss": "payments-auth",
  "sub": "0193f0c1-4c5e-7b2a-9d1e-2f3a4b5c6d7e",
  "aud": ["payments-api"],
  "exp": 1765028700,
  "iat": 1765027800,
  "jti": "5b0a1f3e-8c2d-4e6f-9a7b-1c2d3e4f5a6b",
  "roles": ["reviewer"]
}
```

The access TTL is validated to be between 1 minute and 1 hour, because "nothing can take an access token back before it expires, so it must be short-lived".

Keys: `AUTH_PRIVATE_KEY_FILE` is a PEM `PRIVATE KEY` (PKCS #8, as `openssl genpkey -algorithm ed25519` writes). `make keys` creates `secrets/auth_ed25519.pem` (mode 600 via `umask 077`) and `secrets/auth_ed25519.pub.pem`, and refuses to overwrite an existing key.

## Refresh tokens: rotation and reuse detection

A refresh token is 32 bytes from `crypto/rand`, sent as 43 URL-safe base64 characters. The database stores only its SHA-256 (`token_hash`): a fast hash is enough because the token is random and unguessable, so a leaked table holds no working tokens.

Each login starts a **family** (`family_id`, a new UUID). Every refresh adds the next token to the family (`parent_id` pointing at the one it replaced) and marks the old one `rotated_at`.

```mermaid
sequenceDiagram
    autonumber
    participant C as Client
    participant A as auth
    participant DB as refresh_tokens
    C->>A: POST /v1/auth/refresh {R1}
    A->>DB: BEGIN, then SELECT ... WHERE token_hash = sha256(R1) FOR UPDATE
    alt unknown
        A-->>C: 401 invalid refresh token
    else revoked or expired
        A-->>C: 401 invalid refresh token
    else already rotated: REUSE
        A->>DB: UPDATE revoked_at = now() WHERE family_id = F
        A->>DB: COMMIT (the revocation sticks)
        A->>A: WARN refresh token reused, family revoked
        A-->>C: 401 invalid refresh token
    else valid
        A->>DB: UPDATE rotated_at = now() WHERE id = R1
        A->>DB: SELECT user (fresh roles)
        A->>DB: INSERT R2 (family F, parent R1)
        A->>DB: COMMIT
        A-->>C: 200 access token + R2
    end
```

Why revoke the whole family on reuse: if a rotated token comes back, two parties hold copies of it and the server cannot tell which is the thief. Revoking the family logs both out; the legitimate user logs in again.

The `FOR UPDATE` row lock makes two concurrent refreshes with the same token take turns: the second sees `rotated_at` set and is treated as reuse.

```mermaid
stateDiagram-v2
    [*] --> Active: issued by login or refresh
    Active --> Rotated: used once by refresh
    Active --> Revoked: logout or reuse in family
    Active --> Expired: expires_at passes
    Rotated --> Revoked: reuse detected, family revoked
    Revoked --> [*]
    Expired --> [*]
```

## Logout

`POST /v1/auth/logout {"refresh_token"}` runs `RevokeFamilyOf`: it revokes every unrevoked token in the family of the token with that hash. An unknown token is not an error ("the session is over either way"). Access tokens already issued keep working until they expire, at most `AUTH_ACCESS_TOKEN_TTL` later.

## Roles

Migration [`000003_roles`](../../db/auth/migrations/000003_roles.up.sql) adds `users.roles text[] NOT NULL DEFAULT '{}' CHECK (roles <@ ARRAY['reviewer'])`: the only role today is `reviewer`, and the check catches typos like `reveiwer`. The same migration runs `REVOKE UPDATE ON users FROM auth_app`: the running service can read roles and put them in tokens but cannot grant one. An administrator grants it by hand, as a database owner, for example:

```sql
-- as auth_owner or a superuser, in the auth database
UPDATE users SET roles = '{reviewer}' WHERE email = 'dana@example.com';
```

Roles are re-read every time a token is issued (`issue` calls `GetUser`), so a removed role disappears from the next access token: within 15 minutes at most. The transfer service's review API requires the `reviewer` role (`authn.RequireRole`).

## Internal user lookup

`GET /internal/users/{id}` returns `{"id","email","created_at"}` for any user. It is for services that only know user IDs, today only the notification service, which reaches it on `https://auth:9082` with its own client certificate. Events carry user IDs, never addresses, because "an address can change, and events stay in the stream for a month".

## Database

Database `auth`, owned by `auth_owner`; the service runs as `auth_app`. Tables (details in [data/data-model.md](../data/data-model.md)):

| Table | Purpose |
|---|---|
| `users` | `id`, `email citext UNIQUE` (≤ 254), `password_hash`, `roles text[]`, `created_at` |
| `refresh_tokens` | `id`, `user_id → users ON DELETE CASCADE`, `token_hash bytea UNIQUE`, `family_id`, `parent_id`, `rotated_at`, `revoked_at`, `expires_at`, `created_at`; indexes on `family_id` and `user_id` |

Queries: [`db/auth/queries`](../../db/auth/queries), generated into [`internal/auth/authdb`](../../internal/auth/authdb) by sqlc.

## Startup and shutdown

Startup ([`cmd/auth/main.go`](../../cmd/auth/main.go)):

1. Parse `-healthcheck` and `-migrate`; load config (exit 2 on problems). `-healthcheck` probes `/readyz` on `AUTH_HTTP_ADDR` and exits.
2. Logger (`service=auth`).
3. With `-migrate`: apply the embedded migrations in [`db/auth/migrations`](../../db/auth/migrations) (run as `auth_owner`), log `schema_version`, exit.
4. `telemetry.Setup`.
5. Postgres pool (`AUTH_DB_MAX_CONNS`), pinged at startup.
6. Read the private key, build the `Signer`, log its `kid`.
7. Load mTLS certificates from `AUTH_TLS_DIR`.
8. Probes (check: `postgres`), `/metrics`, the public routes, the internal routes behind `mtls.Allow("notification")`, a JSON 404.
9. `NewService` (this hashes the dummy password once).
10. Listen on `:8082`, and the same server over TLS on `:9082`.

Shutdown:

1. `probes.Drain(AUTH_DRAIN_DELAY)`.
2. `srv.Shutdown` within `AUTH_SHUTDOWN_TIMEOUT` (both listeners).
3. Close the pool.
4. Flush traces.

## Configuration

From [`cmd/auth/config.go`](../../cmd/auth/config.go):

| Variable | Default | Meaning | Validation |
|---|---|---|---|
| `APP_ENV` | `development` | | `development` or `production` |
| `AUTH_HTTP_ADDR` | `:8082` | Public listener | |
| `AUTH_INTERNAL_ADDR` | `:9082` | mTLS listener | |
| `AUTH_SHUTDOWN_TIMEOUT` | `10s` | | duration |
| `AUTH_DRAIN_DELAY` | `0` | | duration |
| `LOG_LEVEL` / `LOG_FORMAT` | `info` / `text` (`json` in production) | | |
| `AUTH_DATABASE_URL` | **required** | `auth_app` connection string (owner URL for `-migrate`) | set |
| `AUTH_DB_MAX_CONNS` | `10` | Pool size | 1–100 |
| `AUTH_PRIVATE_KEY_FILE` | **required** | Ed25519 PKCS #8 PEM | set |
| `AUTH_ACCESS_TOKEN_TTL` | `15m` | Access token lifetime | 1m–1h |
| `AUTH_REFRESH_TOKEN_TTL` | `720h` (30 days) | Refresh token lifetime | longer than the access TTL |
| `AUTH_TLS_DIR` | `secrets/tls/auth` | mTLS files | |

## Metrics

Only the shared `http_request_duration_seconds{method,route,code}` plus Go runtime metrics. Useful signals: the rate of `401`s on `/v1/auth/login` (credential stuffing), latency of login (argon2id queueing behind `hashSlots`), and the log line `refresh token reused, family revoked`.

## Failure behaviour

| Failure | Effect |
|---|---|
| Postgres down | `/readyz` fails; register, login, refresh fail with `500`. Existing access tokens still work in every other service |
| Burst of logins | Requests queue on `hashSlots`; memory stays bounded; the gateway's 5 s timeout and the IP limit (20/min) apply |
| Signing key missing | Exit 1 at startup |
| Notification without a certificate | `403 forbidden` on `/internal/users/{id}` |

## Limitations and known gaps

- No email verification, password reset, account deletion, or MFA.
- No API to grant or revoke roles; it is a manual SQL step by design.
- No key rotation support: one signing key and one `kid`, and verifiers accept exactly one key (no JWKS endpoint).
- No rate limiting inside the auth service itself; it relies on the gateway's per-IP limit.
- Expired and revoked refresh tokens are never deleted from `refresh_tokens`.
- Logout does not invalidate access tokens (by design: they are stateless and short-lived).
