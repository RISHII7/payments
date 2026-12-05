# Gateway service

The gateway is the front door of Payments and the only service that faces the internet. It terminates every client request on port `8080`, gives it a request ID and a trace, applies security headers, CORS and a 64 KiB body cap, checks the caller's access token on private routes, rate-limits per IP address or per user with a token bucket in Redis, and then forwards the request: as a reverse proxy to the auth, transfer, webhook and wallet REST services, or translated into a gRPC call to the wallet over mutual TLS. It holds **no business rules** and **no database**: every decision about money is made by the service behind it, which re-checks the caller's token itself.

Source: [`cmd/gateway`](../../cmd/gateway), [`internal/gateway`](../../internal/gateway).

## Contents

- [Responsibilities and boundaries](#responsibilities-and-boundaries)
- [Component diagram](#component-diagram)
- [Listeners and ports](#listeners-and-ports)
- [Middleware chain](#middleware-chain)
- [Route table](#route-table)
- [Request path, end to end](#request-path-end-to-end)
- [Authentication at the edge](#authentication-at-the-edge)
- [Rate limiting](#rate-limiting)
- [CORS](#cors)
- [Security headers and request limits](#security-headers-and-request-limits)
- [Reverse proxy](#reverse-proxy)
- [REST to gRPC translation](#rest-to-grpc-translation)
- [Error mapping](#error-mapping)
- [Startup and shutdown](#startup-and-shutdown)
- [Readiness](#readiness)
- [Configuration](#configuration)
- [Metrics and traces](#metrics-and-traces)
- [Failure behaviour](#failure-behaviour)
- [Limitations and known gaps](#limitations-and-known-gaps)

## Responsibilities and boundaries

| The gateway does | The gateway never does |
|---|---|
| Accept public HTTP on `:8080` with strict server timeouts | Talk to any database |
| Verify access tokens (Ed25519 JWT, public key only) on private routes | Issue tokens: only the auth service holds the private key |
| Rate-limit: 20 requests/minute per IP on public routes, 120/minute per user on private routes (defaults) | Decide whether a transfer, deposit or wallet is allowed |
| Give each route its own upstream timeout | Retry a client's request on its behalf |
| Translate wallet REST calls into gRPC (`WalletService`) | Expose `/internal/*`, `/metrics` or `/healthz` of other services |
| Map upstream errors to the platform's JSON error format | Cache responses |
| Start a **new** trace for every request (client trace context is only linked) | Trust `X-Forwarded-*` headers sent by clients |

Defense in depth: the gateway's token check is the first of two. The wallet re-verifies the same token in its gRPC interceptor and REST middleware, and the transfer and webhook services re-verify it in `verifier.Require`. A request that somehow bypassed the gateway still has to present a valid token.

## Component diagram

```mermaid
flowchart TB
    subgraph process["gateway process"]
        main["cmd/gateway/main.go, wiring"]
        subgraph public["Public server :8080"]
            chain["Global middleware chain, Observe, RequestID, AccessLog, Recover, secureHeaders, cors, limitBody"]
            mux["ServeMux routes"]
            pubmw["public routes, byIP limiter, timeout"]
            privmw["private routes, Verifier.Require, byUser limiter, timeout"]
            proxies["Reverse proxies, auth, transfer, webhook, wallet REST"]
            walletapi["walletAPI, REST to gRPC translator"]
        end
        subgraph ops["Ops server :9080 plain and :9088 mTLS"]
            probes["/healthz and /readyz"]
            metrics["/metrics"]
            pprof["/internal/debug/pprof, mtls.Allow ops"]
        end
        limiter["Limiter, token bucket Lua"]
        verifier["authn.Verifier, Ed25519 public key"]
        wclient["walletclient.Client, gRPC, round robin, retries"]
    end
    main --> chain
    main --> probes
    chain --> mux
    mux --> pubmw
    mux --> privmw
    pubmw --> proxies
    privmw --> proxies
    privmw --> walletapi
    pubmw -.-> limiter
    privmw -.-> limiter
    privmw -.-> verifier
    walletapi --> wclient
    limiter --> redis[("Redis")]
    proxies --> auth["auth :8082"]
    proxies --> transfer["transfer :8083"]
    proxies --> webhook["webhook :8085"]
    proxies --> walletrest["wallet REST :8081"]
    wclient -->|"mTLS, ServerName wallet"| walletgrpc["wallet gRPC :9081"]
```

## Listeners and ports

| Port | Default env | Protocol | Serves | Who may call | Auth |
|---|---|---|---|---|---|
| `8080` | `GATEWAY_HTTP_ADDR=:8080` | HTTP | The public API, `/v1/...` | Anyone on the internet | Bearer JWT on private routes |
| `9080` | `GATEWAY_METRICS_ADDR=:9080` | HTTP | `/metrics`, `/healthz`, `/readyz` (and `/internal/debug/` which refuses non-TLS callers) | Prometheus, the kubelet, Docker's health check | none; must never be exposed publicly |
| `9088` | `GATEWAY_INTERNAL_ADDR=:9088` | HTTPS, mTLS (TLS 1.3, client cert required) | Same mux as `9080` | Ops tools | Client certificate whose only DNS name is `ops` for `/internal/debug/` |

The ops mux is served on two listeners: once in plain HTTP on `9080`, and once through `tls.Listen` with [`certs.Server()`](../../internal/platform/mtls/mtls.go) on `9088`. `mtls.Allow("ops")` reads `r.TLS`, so a request to `/internal/debug/` that arrives over the plain port has no verified peer and is refused with `403 forbidden`.

The public server has these hard limits, because it faces the internet ([`cmd/gateway/main.go`](../../cmd/gateway/main.go)):

| Setting | Value | Why |
|---|---|---|
| `ReadHeaderTimeout` | 5 s | Slowloris: headers sent a byte at a time |
| `ReadTimeout` | 10 s | The whole request, body included |
| `WriteTimeout` | 15 s | Longer than any upstream timeout except reports |
| `IdleTimeout` | 60 s | Keep-alive connections between requests |
| `MaxHeaderBytes` | 16 KiB | Oversized headers are refused |

> Note: `WriteTimeout` (15 s) is shorter than the statement route's 1-minute upstream timeout, so a statement download that takes longer than 15 s is cut by the server, not by the route timeout. See [Limitations](#limitations-and-known-gaps).

## Middleware chain

Global middleware is built in [`gateway.New`](../../internal/gateway/gateway.go) with `httpx.Chain`, whose **first** argument is the **outermost** layer. Per-route middleware wraps the route's handler.

```mermaid
flowchart LR
    req(["request"]) --> observe["httpx.Observe, new trace, RED metric"]
    observe --> rid["httpx.RequestID, X-Request-ID"]
    rid --> log["httpx.AccessLog"]
    log --> rec["httpx.Recover, panic to 500"]
    rec --> sec["secureHeaders"]
    sec --> cors["cors, preflights end here"]
    cors --> body["limitBody 64 KiB"]
    body --> routes["httpx.Routes ServeMux"]
    routes -->|public| ip["byIP limiter"] --> to1["timeout d"] --> h1["proxy"]
    routes -->|private| req2["Verifier.Require"] --> user["byUser limiter"] --> to2["timeout d"] --> h2["proxy or walletAPI"]
```

| Order | Layer | What it does | Source |
|---|---|---|---|
| 1 | `httpx.Observe(edge)` | Starts a server span. `otelhttp.WithPublicEndpointFn(true)` means a client's `traceparent` is only *linked*, never continued: nobody outside decides what we sample. Records `http_request_duration_seconds{method,route,code}`. Skips `/healthz`, `/readyz`, `/metrics`. | [`observe.go`](../../internal/platform/httpx/observe.go) |
| 2 | `httpx.RequestID` | Keeps a valid `X-Request-ID` from the client (1–64 chars of `[A-Za-z0-9_-]`) or makes a new one with `crypto/rand.Text()`. Puts it on the context, every log line, and the response header. | [`requestid.go`](../../internal/platform/httpx/requestid.go) |
| 3 | `httpx.AccessLog` | One log line per request: method, path, status, duration, bytes. 5xx logged at `ERROR`. | [`middleware.go`](../../internal/platform/httpx/middleware.go) |
| 4 | `httpx.Recover` | A panic becomes a JSON `500 internal`, logged with its stack. `http.ErrAbortHandler` is re-panicked deliberately. | same |
| 5 | `secureHeaders` | Browser hardening headers (below). | [`gateway.go`](../../internal/gateway/gateway.go) |
| 6 | `cors(origins)` | CORS for allow-listed origins; answers preflights with `204` before routing or auth. | [`cors.go`](../../internal/gateway/cors.go) |
| 7 | `limitBody(64 << 10)` | Wraps the body in `http.MaxBytesReader` at 64 KiB, so proxied bodies are capped too. | `gateway.go` |
| 8 | `httpx.Routes(mux)` | Dispatches, and records the matched pattern (like `/v1/wallets/{id}`) as the metric's `route` label. | `observe.go` |

Per-route wrappers:

| Kind | Chain | Rate-limit key |
|---|---|---|
| `public(d, h)` | `byIP` → `timeout(d)` → `h` | `ratelimit:ip:<RemoteAddr host>` |
| `private(d, h)` | `Verifier.Require` → `byUser` → `timeout(d)` → `h` | `ratelimit:user:<user UUID>` |

The `timeout(d)` middleware puts a deadline on the request's context; the reverse proxy and the gRPC client both carry that context upstream, so a slow service is cut off at exactly `d`.

## Route table

| Method and path | Kind | Upstream timeout | Forwarded to | How |
|---|---|---|---|---|
| `POST /v1/auth/register` | public | 5 s (`authTimeout`) | auth `:8082` | reverse proxy |
| `POST /v1/auth/login` | public | 5 s | auth | reverse proxy |
| `POST /v1/auth/refresh` | public | 5 s | auth | reverse proxy |
| `/v1/auth/` (everything else: `POST /v1/auth/logout`, `GET /v1/auth/me`) | private | 5 s | auth | reverse proxy |
| `POST /v1/wallets` | private | 3 s (`walletTimeout`) | wallet gRPC `CreateWallet` | translated |
| `GET /v1/wallets/{id}` | private | 3 s | wallet gRPC `GetWallet` | translated |
| `GET /v1/wallets/{id}/balance` | private | 3 s | wallet gRPC `GetBalance` | translated |
| `POST /v1/wallets/{id}/deposits` | private | 3 s | wallet gRPC `Deposit` | translated |
| `GET /v1/wallets/{id}/statement.csv` | private | 1 min (`reportTimeout`) | wallet REST `:8081` | reverse proxy (streamed CSV) |
| `/v1/fx/` (`POST /v1/fx/quotes`, `POST /v1/fx/conversions`) | private | 3 s | wallet REST `:8081` | reverse proxy |
| `POST /v1/transfers` | private | 3 s (`transferTimeout`) | transfer `:8083` | reverse proxy |
| `GET /v1/transfers/{id}` | private | 3 s | transfer | reverse proxy |
| `/v1/webhooks/` (all endpoint and delivery routes) | private | 3 s (`webhookTimeout`) | webhook `:8085` | reverse proxy |
| anything else | — | — | — | JSON `404 not_found` |

Auth gets the longest ordinary timeout because it hashes passwords with argon2id, deliberately slowly. The full request and response shapes are in [api/rest.md](../api/rest.md).

Routes the gateway deliberately does **not** expose: every `/internal/...` route, every `/metrics`, `/healthz`, `/readyz` of the services behind it, and the wallet's own `POST /v1/transfers` (single-step transfer) and `GET /v1/wallets/{id}/entries`. `POST /v1/transfers` at the gateway goes to the transfer service's saga instead.

## Request path, end to end

A private translated call, `GET /v1/wallets/{id}/balance`:

```mermaid
sequenceDiagram
    autonumber
    participant C as Client
    participant G as gateway :8080
    participant R as Redis
    participant W as wallet gRPC :9081
    participant DB as wallet DB
    C->>G: GET /v1/wallets/{id}/balance, Authorization: Bearer JWT
    G->>G: Observe, RequestID, headers, CORS, body cap
    G->>G: Verifier.Require: EdDSA signature, iss, aud, exp, kid
    G->>R: EVALSHA token bucket ratelimit:user:<id>
    R-->>G: allowed, remaining, wait
    G->>G: timeout 3s on the context
    G->>W: GetBalance over mTLS, metadata: authorization, x-request-id, traceparent
    W->>W: mtls.Authorize: peer is gateway, UnaryInterceptor re-verifies the JWT
    W->>DB: SELECT ... FROM account_balances
    DB-->>W: balance
    W-->>G: GetBalanceResponse
    G-->>C: 200 {"wallet_id", "balance": {"amount","currency"}}, X-Request-ID, X-RateLimit-*
```

A private proxied call, `POST /v1/transfers`:

```mermaid
sequenceDiagram
    autonumber
    participant C as Client
    participant G as gateway
    participant T as transfer :8083
    C->>G: POST /v1/transfers, Idempotency-Key, Bearer JWT
    G->>G: Require, byUser limiter, timeout 3s
    G->>T: same request, X-Forwarded-For/Host/Proto set, X-Request-ID set, traceparent injected
    T->>T: verifier.Require again, validate, insert pending row
    T-->>G: 202 Accepted, Location: /v1/transfers/{id}
    G->>G: drop upstream X-Request-ID header
    G-->>C: 202 Accepted
```

## Authentication at the edge

`authn.Verifier` ([`authn.go`](../../internal/platform/authn/authn.go)) is built from the auth service's **public** key (`GATEWAY_AUTH_PUBLIC_KEY_FILE`, PEM PKIX). It accepts a token only if all of these hold:

| Check | Rule |
|---|---|
| Header | `Authorization: Bearer <token>` (scheme case-insensitive) |
| Algorithm | `EdDSA` only (`jwt.WithValidMethods`); `none` and HMAC are refused |
| Key ID | header `kid` equals `KeyID(publicKey)` = base64url of the first 8 bytes of SHA-256 of the key |
| Issuer | `payments-auth` |
| Audience | `payments-api` |
| Expiry | `exp` required; `iat` validated; 30 s leeway for clock drift |
| Subject | must parse as a UUID: the user ID |

Missing token: `401 unauthenticated` with `WWW-Authenticate: Bearer`. Bad token: `401` with `WWW-Authenticate: Bearer error="invalid_token"`; the reason is logged at `INFO` but never sent to the client. The verified user is stored on the context and added to every log line as `user_id`.

The gateway forwards the caller's original `Authorization` header: to proxied services as-is, and to the wallet's gRPC API as `authorization` metadata (`asCaller` in [`wallet.go`](../../internal/gateway/wallet.go)). Every service checks the token again.

## Rate limiting

Two limiters share one implementation, [`Limiter`](../../internal/gateway/ratelimit.go), whose buckets live in Redis so every gateway replica shares them.

| Limiter | Applies to | Default | Key |
|---|---|---|---|
| `byIP` | public routes: register, login, refresh | `GATEWAY_IP_LIMIT=20` per minute | `ratelimit:ip:<client IP>` |
| `byUser` | private routes, after token verification | `GATEWAY_USER_LIMIT=120` per minute | `ratelimit:user:<user UUID>` |

### The token bucket script

[`ratelimit.lua`](../../internal/gateway/ratelimit.lua) runs atomically inside Redis via `EVALSHA` (`redis.NewScript`), so two gateways can never both take the last token.

```mermaid
flowchart TD
    a["now = Redis TIME in ms"] --> b["HMGET key tokens, at"]
    b --> c{"bucket exists?"}
    c -->|no| d["tokens = limit, at = now"]
    c -->|yes| e["tokens = min(limit, tokens + elapsed * limit / period)"]
    d --> f{"tokens >= 1?"}
    e --> f
    f -->|yes| g["tokens = tokens - 1, allowed = 1"]
    f -->|no| h["allowed = 0"]
    g --> i["HSET tokens, at; PEXPIRE period"]
    h --> i
    i --> j["wait = ceil(max(0, 1 - tokens) * period / limit)"]
    j --> k["return allowed, floor(tokens), wait"]
```

Design points from the code:

- **Redis's clock, not ours.** `redis.call('TIME')` means every gateway agrees on time.
- **Smooth refill.** Tokens trickle back evenly: with the IP limit of 20/minute, one token every 3 s.
- **Self-cleaning.** `PEXPIRE period`: after a full period without requests the bucket would be full anyway, so it is forgotten.

Worked example, `GATEWAY_IP_LIMIT=20`, period 60 000 ms: a new client gets 20 immediate requests. The 21st finds `tokens = 0`, is refused, and `wait = ceil(1 * 60000 / 20) = 3000` ms, so the response carries `Retry-After: 3`.

### Response headers

| Header | When | Value |
|---|---|---|
| `X-RateLimit-Limit` | every limited request | the limit per minute |
| `X-RateLimit-Remaining` | every limited request | whole tokens left |
| `Retry-After` | on `429` | seconds until the next token, rounded **up** |

A refused request gets `429 rate_limited` ("too many requests, try again after Retry-After seconds").

### Fail open

If Redis errors (down, timeout: the client has a 500 ms dial and 200 ms read/write timeout and no retries, see [`redis.go`](../../internal/platform/redis/redis.go)), the middleware logs `rate limiter unavailable, request allowed` and **lets the request through**. Redis being down costs the limits, never the API.

## CORS

[`cors.go`](../../internal/gateway/cors.go), configured with `GATEWAY_CORS_ORIGINS` (comma-separated, default `http://localhost:5173`):

| Situation | Response |
|---|---|
| Any request | `Vary: Origin` |
| `Origin` in the allow-list | `Access-Control-Allow-Origin: <origin>`; `Access-Control-Expose-Headers: X-Request-ID, Retry-After, X-RateLimit-Limit, X-RateLimit-Remaining, Idempotent-Replayed` |
| Preflight (`OPTIONS` + `Access-Control-Request-Method`) from an allowed origin | `204` with `Access-Control-Allow-Methods: GET, POST`, `Access-Control-Allow-Headers: Authorization, Content-Type, Idempotency-Key, X-Request-ID`, `Access-Control-Max-Age: 600` |
| Preflight from an unknown origin | `204` with no allow headers: the browser blocks the real request |

Preflights never reach routing, rate limiting or `Require`. No `Access-Control-Allow-Credentials` is sent: the API uses bearer tokens, not cookies.

## Security headers and request limits

Set on every response by `secureHeaders`:

| Header | Value | Purpose |
|---|---|---|
| `X-Content-Type-Options` | `nosniff` | Never sniff JSON into HTML |
| `X-Frame-Options` | `DENY` | Never framed |
| `Content-Security-Policy` | `default-src 'none'; frame-ancestors 'none'` | Nothing runs in a response |
| `Referrer-Policy` | `no-referrer` | URLs stay private |
| `Strict-Transport-Security` | `max-age=63072000; includeSubDomains` | Two years of HTTPS-only (honoured once served over HTTPS by the load balancer) |

Body limits: 64 KiB at the gateway (`limitBody`), and 1 MiB inside each service (`httpx.DecodeJSON`). An oversized JSON body is `413 body_too_large`.

## Reverse proxy

[`newProxy`](../../internal/gateway/proxy.go) builds an `httputil.ReverseProxy` per upstream:

| Setting | Value | Why |
|---|---|---|
| `Rewrite` | `SetURL(target)`, `SetXForwarded()`, sets `X-Request-ID` | `Rewrite` (unlike `Director`) drops `X-Forwarded-*` headers a client made up |
| Transport | `otelhttp.NewTransport(...)` | A client span per upstream call, `traceparent` injected |
| Dial timeout / keep-alive | 2 s / 30 s | |
| `MaxIdleConns`, `MaxIdleConnsPerHost` | 100, 100 | The default keeps only 2 idle connections per host |
| `IdleConnTimeout` | 90 s | |
| `ResponseHeaderTimeout` | 10 s | |
| `ModifyResponse` | deletes the upstream's `X-Request-ID` | the gateway already set it; never sent twice |
| `BufferPool` | `sync.Pool` of 32 KiB buffers (pointers to slices) | avoids allocating a copy buffer per response |
| `ErrorHandler` | `proxyError` | JSON errors in the platform format |

`proxyError`:

| Upstream error | Client sees |
|---|---|
| `context.DeadlineExceeded` (route timeout hit) | `504 upstream_timeout` "the service took too long to answer" |
| `context.Canceled` (client hung up) | nothing: nobody to answer |
| anything else (refused, reset, DNS) | `502 upstream_unavailable` "the service is unavailable, try again later"; details logged at `WARN` only |

A benchmark, [`BenchmarkProxy`](../../internal/gateway/proxy_test.go), measures the proxy path.

## REST to gRPC translation

[`walletAPI`](../../internal/gateway/wallet.go) keeps the wallet's original public JSON while the gateway talks gRPC behind it.

| REST | gRPC request | Response JSON | Status |
|---|---|---|---|
| `POST /v1/wallets` `{"currency"}` | `CreateWalletRequest{currency}` | `{"id","owner_id","currency","created_at"}` + `Location: /v1/wallets/{id}` | 201 |
| `GET /v1/wallets/{id}` | `GetWalletRequest{wallet_id}` | `{"id","owner_id","currency","created_at"}` | 200 |
| `GET /v1/wallets/{id}/balance` | `GetBalanceRequest{wallet_id}` | `{"wallet_id","balance":{"amount","currency"}}` | 200 |
| `POST /v1/wallets/{id}/deposits` `{"amount","currency"}` | `DepositRequest{idempotency_key from Idempotency-Key header, wallet_id, amount}` | `{"transaction_id","wallet_id","amount","created_at"}` | 201 |

For deposits, the gateway reads the wallet's `idempotent-replayed` response header metadata (`grpc.Header`) and copies it into `Idempotent-Replayed: true`, so a REST client sees the same replay signal either way.

The single shared [`walletclient.Client`](../../internal/wallet/walletclient/client.go) (timeout 5 s at the gateway) uses `round_robin` over every address DNS returns (`dns:///wallet:9081` locally, the headless `wallet-grpc` Service in Kubernetes), retries reads up to 3 times on `UNAVAILABLE`, retries `Deposit`/`Transfer` up to 3 times on `UNAVAILABLE` or `ABORTED` (safe because the retry carries the same idempotency key), with retry throttling `maxTokens 10, tokenRatio 0.1`. Every call gets a deadline of at most 5 s, propagates `x-request-id`, and gets an OpenTelemetry client span.

## Error mapping

[`fromRPC`](../../internal/gateway/errors.go) is the mirror image of the wallet's [`grpcx.ToStatus`](../../internal/platform/grpcx/errors.go):

| gRPC code | HTTP status | Error code |
|---|---|---|
| `InvalidArgument` | 422 | `invalid_input`, with `fields` rebuilt from the `BadRequest` detail |
| `FailedPrecondition` | 422 | the `ErrorInfo.reason`, like `insufficient_funds`, else `failed_precondition` |
| `NotFound` | 404 | `not_found` |
| `AlreadyExists` | 409 | `conflict` |
| `Aborted` | 409 | `request_in_progress` |
| `Unauthenticated` | 401 | `unauthenticated` |
| `PermissionDenied` | 403 | `forbidden` |
| `DeadlineExceeded` | 504 | `upstream_timeout` |
| `Unavailable` | 502 | `upstream_unavailable` (message logged only: it names addresses and TLS errors) |
| anything else | 500 | `internal` |

Gateway-originated errors: `429 rate_limited`, `504 upstream_timeout`, `502 upstream_unavailable`, plus `401` from `Require` and `404` for unknown routes. Full catalogue: [api/errors.md](../api/errors.md).

## Startup and shutdown

```mermaid
sequenceDiagram
    autonumber
    participant OS
    participant M as main
    participant Pub as public server :8080
    participant Ops as ops servers :9080 and :9088
    OS->>M: start
    M->>M: flags: -healthcheck only, no -migrate
    M->>M: loadConfig, exit 2 on any problem
    M->>M: logger, telemetry.Setup
    M->>M: read auth public key
    M->>M: redis.NewClient (lazy, no ping)
    M->>M: mtls.Load, walletclient.New (lazy connect, 5s)
    M->>M: build public server with timeouts
    M->>Ops: probes with no checks, /metrics, pprof, ListenAndServe 9080, TLS 9088
    M->>Pub: ListenAndServe 8080
    OS->>M: SIGTERM
    M->>M: probes.Drain(GATEWAY_DRAIN_DELAY): /readyz returns 503 draining
    M->>Pub: Shutdown within GATEWAY_SHUTDOWN_TIMEOUT
    M->>Ops: Shutdown
    M->>M: wallet client Close, redis Close
    M->>M: flush traces
```

Startup, step by step ([`main.go`](../../cmd/gateway/main.go)):

1. Parse flags. The gateway has only `-healthcheck` (no database, so no `-migrate`). With `-healthcheck`, it probes `GATEWAY_METRICS_ADDR`'s `/readyz` and exits 0 or 1.
2. Load configuration; exit 2 listing every problem.
3. Create the logger (`service=gateway`) and set it as the `slog` default.
4. `telemetry.Setup` (no-op without `OTEL_EXPORTER_OTLP_ENDPOINT`).
5. Read the auth public key; exit 1 if missing or not Ed25519.
6. Create the Redis client (lazy: no connection yet, never a reason to fail startup).
7. Load mTLS certificates from `GATEWAY_TLS_DIR`; create one shared wallet gRPC client with `credentials.NewTLS(certs.Client("wallet"))`.
8. Build the public `http.Server` with `gateway.New(...)` and the timeouts above.
9. Register signal handling for SIGINT and SIGTERM.
10. Start the ops server on `:9080`, and the same mux over mTLS on `:9088`.
11. Start the public server on `:8080`.

Shutdown, in order:

1. `probes.Drain(GATEWAY_DRAIN_DELAY)`: `/readyz` returns `503 {"status":"draining"}`, then sleep the delay (0 by default, `5s` in Helm), so load balancers stop sending traffic.
2. `srv.Shutdown(ctx)` with `GATEWAY_SHUTDOWN_TIMEOUT` (10 s): stop accepting, wait for in-flight requests.
3. `metrics.Shutdown(ctx)`: closes both ops listeners (one `http.Server`).
4. Close the wallet client and Redis client.
5. Flush buffered trace spans.

## Readiness

`health.New(logger, nil)`: **no checks**. `/readyz` is `200 ready` unless draining. This is deliberate ([`main.go`](../../cmd/gateway/main.go)): if the gateway's readiness checked the services behind it, one of them being down would take every gateway out of rotation with it, turning a partial outage into a total one. The Docker `HEALTHCHECK` and the Kubernetes probes hit the metrics port (`probePort: metrics` in [`values.yaml`](../../deploy/helm/payments/values.yaml)).

## Configuration

From [`cmd/gateway/config.go`](../../cmd/gateway/config.go). Every variable has a default except the public key.

| Variable | Default | Meaning | Validation |
|---|---|---|---|
| `APP_ENV` | `development` | `development` or `production`: log format default, trace sampling | one of the two |
| `GATEWAY_HTTP_ADDR` | `:8080` | Public listener | |
| `GATEWAY_METRICS_ADDR` | `:9080` | Metrics and probes listener (internal only) | |
| `GATEWAY_INTERNAL_ADDR` | `:9088` | mTLS listener for the profiler | |
| `GATEWAY_SHUTDOWN_TIMEOUT` | `10s` | Drain deadline for servers | duration |
| `GATEWAY_DRAIN_DELAY` | `0` | How long readiness fails before shutdown | duration |
| `LOG_LEVEL` | `info` | `debug`, `info`, `warn`, `error` | parseable level |
| `LOG_FORMAT` | `text` (`json` in production) | | `text` or `json` |
| `GATEWAY_WALLET_ADDR` | `dns:///localhost:9081` | Wallet gRPC target | |
| `GATEWAY_WALLET_URL` | `http://localhost:8081` | Wallet REST, for statements and FX | URL |
| `GATEWAY_AUTH_URL` | `http://localhost:8082` | Auth service | URL |
| `GATEWAY_TRANSFER_URL` | `http://localhost:8083` | Transfer service (Toxiproxy `http://toxiproxy:18083` under `make chaos-up`) | URL |
| `GATEWAY_WEBHOOK_URL` | `http://localhost:8085` | Webhook service | URL |
| `GATEWAY_REDIS_URL` | `redis://localhost:6379/0` | Rate-limit buckets | |
| `GATEWAY_AUTH_PUBLIC_KEY_FILE` | **required** | PEM Ed25519 public key | must be set |
| `GATEWAY_IP_LIMIT` | `20` | Requests/minute per IP on public routes | ≥ 1 |
| `GATEWAY_USER_LIMIT` | `120` | Requests/minute per user on private routes | ≥ 1 |
| `GATEWAY_CORS_ORIGINS` | `http://localhost:5173` | Comma-separated browser origins | |
| `GATEWAY_TLS_DIR` | `secrets/tls/gateway` | `ca.pem`, `cert.pem`, `key.pem` | files must load |
| `OTEL_EXPORTER_OTLP_ENDPOINT` | unset | Tracing on when set | |

Compose raises `GATEWAY_IP_LIMIT` to 1000 for load tests (`make loadtest-up`, `make chaos-up`), and so does [`values-kind.yaml`](../../deploy/helm/payments/values-kind.yaml).

## Metrics and traces

| Metric | Type | Labels | Meaning |
|---|---|---|---|
| `http_request_duration_seconds` | histogram | `method`, `route`, `code` | RED metrics for the public API; buckets 1 ms to 10 s; `route` is the mux pattern, never the raw path |

Plus the Go runtime and process collectors of the default Prometheus registry. Traces: one server span per request named `<METHOD> <route>`, a client span per proxied call (`otelhttp`) and per gRPC call (`otelgrpc`), all exported to `OTEL_EXPORTER_OTLP_ENDPOINT`. See [operations/observability.md](../operations/observability.md).

## Failure behaviour

| Failure | What happens |
|---|---|
| Redis down or slow | Rate limiting fails open; requests pass; `WARN rate limiter unavailable` logged per request |
| Auth down | Register, login, refresh return `502 upstream_unavailable`. Already-issued tokens keep working everywhere: verification needs only the public key |
| Wallet gRPC down | Wallet routes return `502 upstream_unavailable` after the client's retries; transfers still get `202` (the saga waits) |
| Wallet slow | `504 upstream_timeout` after 3 s |
| Transfer or webhook service down | `502` on their routes; everything else unaffected |
| A backend returns 5xx | Passed through as-is by the proxy |
| Gateway replica stopped | Readiness fails first (drain delay), in-flight requests finish |

## Limitations and known gaps

- **Client IP is `RemoteAddr`.** `clientIP` ignores `X-Forwarded-For`, so behind a load balancer or NodePort every client may share the balancer's address and one IP bucket. A trusted-proxy configuration would be needed in production.
- **CORS allows only `GET, POST`.** `DELETE /v1/webhooks/endpoints/{id}` cannot be called from a browser app.
- **Statement downloads vs `WriteTimeout`.** The route allows 1 minute, the server's `WriteTimeout` is 15 s.
- **Single public key.** The verifier accepts exactly one `kid`; rotating the auth signing key needs a coordinated restart (no JWKS).
- **No caching** and **no request retries** at the edge (by design: retries belong to clients with idempotency keys).
- `GET /v1/wallets/{id}/entries` exists on the wallet's REST API but is not routed by the gateway.
