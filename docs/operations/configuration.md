# Configuration Reference

Every Payments binary is configured only through **environment variables** and a handful of **command-line flags**. Nothing is read from config files except secrets (keys and certificates), which are mounted as files. This page shows how configuration is loaded and validated. It lists every variable each service reads, with its default and its validation rule, every flag, the layout of every secret file, and how development differs from production. Everything here comes from [`cmd/*/config.go`](../../cmd), [`internal/platform/config`](../../internal/platform/config/config.go) and each service's `main.go`.

## Contents

- [How configuration is loaded](#how-configuration-is-loaded)
- [Variables shared by every service](#variables-shared-by-every-service)
- [Gateway](#gateway)
- [Wallet](#wallet)
- [Auth](#auth)
- [Transfer](#transfer)
- [Notification](#notification)
- [Webhook](#webhook)
- [Command-line flags](#command-line-flags)
- [Tools: devca, chaos, eventlog, webhook-receiver](#tools-devca-chaos-eventlog-webhook-receiver)
- [Secrets and files](#secrets-and-files)
- [Database URLs and roles](#database-urls-and-roles)
- [Compose overrides](#compose-overrides)
- [Kubernetes (Helm) configuration](#kubernetes-helm-configuration)
- [Development vs production](#development-vs-production)
- [Port map](#port-map)

---

## How configuration is loaded

```mermaid
flowchart TD
    A["Process starts"] --> B["flag.Parse"]
    B --> C["loadConfig(config.New(os.LookupEnv))"]
    C --> D{"Each variable"}
    D -->|"unset or blank"| E["use the default"]
    D -->|"set"| F["parse: string, int, duration, URL, level"]
    F -->|"parse error"| G["record problem"]
    D -->|"Required and unset"| G
    C --> H["cross-field checks, env.Invalid"]
    H --> I{"any problems?"}
    I -->|"yes"| J["print ALL problems to stderr, exit code 2"]
    I -->|"no"| K{"-healthcheck?"}
    K -->|"yes"| L["GET 127.0.0.1:port/readyz, exit 0 or 1"]
    K -->|"no"| M["build logger from LOG_LEVEL and LOG_FORMAT"]
    M --> N{"-migrate?"}
    N -->|"yes"| O["apply embedded migrations, exit"]
    N -->|"no"| P["connect to dependencies and serve"]
```

The loader is [`config.Env`](../../internal/platform/config/config.go):

| Behaviour | Detail |
|---|---|
| Source | `os.LookupEnv`; tests inject a map-backed lookup. |
| Blank = unset | Values are trimmed, and a variable that is set but empty counts as **unset**, so its default applies. |
| Collects every problem | Parsing does not stop at the first error. `Env.Err()` returns one error listing every problem, one per line. |
| Typed readers | `String`, `Required`, `OneOf`, `Int` (`strconv.Atoi`), `Duration` (`time.ParseDuration`, e.g. `5s`, `1m30s`, `24h`), and the generic `config.Parse[T]` (used for URLs, log levels, and duration lists). |
| Exit code | A configuration error prints `"<service>: invalid configuration:\n  KEY: problem ..."` to stderr and exits with **code 2**. Runtime start-up failures, such as a database that is down, exit with **code 1**. |
| No logger yet | Config errors go to stderr directly, because the logger's own settings are part of the configuration. |

An example of what a misconfigured wallet prints:

```text
wallet: invalid configuration:
  WALLET_DATABASE_URL: required, but not set
  WALLET_AUTH_PUBLIC_KEY_FILE: required, but not set
  WALLET_FX_FEE_BPS: must be between 0 and 1000: ten percent
```

---

## Variables shared by every service

| Variable | Default | Allowed values | Effect |
|---|---|---|---|
| `APP_ENV` | `development` | `development`, `production` | Selects the default log format, the trace sampling ratio, gRPC reflection (wallet), webhook URL rules, and whether the built-in FX rates may be used (they are refused in production). |
| `LOG_LEVEL` | `info` | `debug`, `info`, `warn`, `error` (any case) | Minimum level of log lines (`logging.ParseLevel`). |
| `LOG_FORMAT` | `text` in development, `json` in production | `text`, `json` | `text` prints only the time of day, for humans. `json` is for log collectors. Docker Compose sets `json`. |
| `OTEL_EXPORTER_OTLP_ENDPOINT` | unset (tracing off) | URL, e.g. `http://localhost:4318` | The standard OpenTelemetry variable. When it is unset, no exporter is created. Trace context is still propagated. `make run-*` sets `http://localhost:4318`, and Compose sets `http://jaeger:4318`. Other standard `OTEL_*` variables are honoured by the OTLP HTTP exporter. |
| `GOMEMLIMIT` | unset | bytes | Set by the Helm chart from the container's `limits.memory`, so the Go GC works harder before the kernel OOM-kills the pod. |
| `<SERVICE>_DRAIN_DELAY` | `0` | duration | How long `/readyz` reports `draining` before the server stops accepting connections. Helm sets it from `drainDelay: 5s`. |
| `<SERVICE>_SHUTDOWN_TIMEOUT` | `10s` | duration | Deadline for in-flight requests to finish during graceful shutdown. |

---

## Gateway

Source: [`cmd/gateway/config.go`](../../cmd/gateway/config.go). The gateway has **no database** and no `-migrate` flag.

| Variable | Default | Required | Meaning | Validation |
|---|---|---|---|---|
| `GATEWAY_HTTP_ADDR` | `:8080` | no | Public API listener. | |
| `GATEWAY_METRICS_ADDR` | `:9080` | no | `/metrics`, `/healthz` and `/readyz` on a separate, never-public port. Docker's `-healthcheck` probes this port. | |
| `GATEWAY_INTERNAL_ADDR` | `:9088` | no | The same ops mux over mTLS. This is the only way to reach `/internal/debug/pprof/` (ops certificate only). | |
| `GATEWAY_SHUTDOWN_TIMEOUT` | `10s` | no | Graceful shutdown deadline. | duration |
| `GATEWAY_DRAIN_DELAY` | `0` | no | Readiness-fails-first delay. | duration |
| `GATEWAY_WALLET_ADDR` | `dns:///localhost:9081` | no | Wallet gRPC target. `dns:///` enables client-side round-robin over every resolved address. | |
| `GATEWAY_WALLET_URL` | `http://localhost:8081` | no | Wallet REST API, used for `statement.csv` and `/v1/fx/*`. | URL |
| `GATEWAY_AUTH_URL` | `http://localhost:8082` | no | Auth service (reverse-proxied). | URL |
| `GATEWAY_TRANSFER_URL` | `http://localhost:8083` | no | Transfer service (reverse-proxied). | URL |
| `GATEWAY_WEBHOOK_URL` | `http://localhost:8085` | no | Webhook service (reverse-proxied). | URL |
| `GATEWAY_REDIS_URL` | `redis://localhost:6379/0` | no | Token buckets for rate limiting. If Redis is down, the limiter **fails open**. | |
| `GATEWAY_AUTH_PUBLIC_KEY_FILE` | none | **yes** | Ed25519 public key (PEM, PKIX) used to verify access tokens. | |
| `GATEWAY_IP_LIMIT` | `20` | no | Requests per minute per client IP on **public** routes (register, login, refresh). | must be ≥ 1 |
| `GATEWAY_USER_LIMIT` | `120` | no | Requests per minute per authenticated user on **private** routes. | must be ≥ 1 |
| `GATEWAY_CORS_ORIGINS` | `http://localhost:5173` | no | Comma-separated browser origins allowed by CORS. | |
| `GATEWAY_TLS_DIR` | `secrets/tls/gateway` | no | Directory holding `ca.pem`, `cert.pem` and `key.pem` for mTLS. | files must load |

Fixed values that are not configurable ([`internal/gateway/gateway.go`](../../internal/gateway/gateway.go), [`cmd/gateway/main.go`](../../cmd/gateway/main.go)):

| Setting | Value |
|---|---|
| Upstream timeouts | auth 5s, wallet 3s, transfer 3s, webhook 3s, statement report 1m |
| Wallet gRPC client per-call deadline | 5s |
| Max request body | 64 KiB at the gateway (services also cap at 1 MiB) |
| `ReadHeaderTimeout` / `ReadTimeout` / `WriteTimeout` / `IdleTimeout` | 5s / 10s / 15s / 60s |
| `MaxHeaderBytes` | 16 KiB |

---

## Wallet

Source: [`cmd/wallet/config.go`](../../cmd/wallet/config.go).

| Variable | Default | Required | Meaning | Validation |
|---|---|---|---|---|
| `WALLET_HTTP_ADDR` | `:8081` | no | REST API, probes and metrics (plain HTTP). | |
| `WALLET_GRPC_ADDR` | `:9081` | no | gRPC `WalletService`, `HoldService` and `Health`, **mTLS only**. | |
| `WALLET_INTERNAL_ADDR` | `:9091` | no | The same HTTP mux over mTLS. `/internal/trial-balance.csv` and `/internal/debug/pprof/` are allowed for `ops` only. | |
| `WALLET_SHUTDOWN_TIMEOUT` | `10s` | no | | duration |
| `WALLET_DRAIN_DELAY` | `0` | no | | duration |
| `WALLET_DATABASE_URL` | none | **yes** | Postgres DSN. At runtime use `wallet_app`. For `-migrate` use `wallet_owner`. | |
| `WALLET_DB_MAX_CONNS` | `10` | no | Main pool size. | 1–100 |
| `WALLET_DB_REPORT_CONNS` | `2` | no | Separate **bulkhead** pool for statements, trial balances and reconciliation. | 1 to `WALLET_DB_MAX_CONNS` |
| `WALLET_REDIS_URL` | `redis://localhost:6379/0` | no | Idempotency response cache. Optional at runtime: if it is unreachable, Postgres alone is used. | |
| `WALLET_AUTH_PUBLIC_KEY_FILE` | none | **yes** | Verifies access tokens on `/v1/*` and on gRPC `WalletService`. | |
| `WALLET_NATS_URL` | `nats://localhost:4222` | no | Must be reachable at start-up, because the `WALLET` stream is created then. | |
| `WALLET_NATS_REPLICAS` | `1` | no | JetStream replicas of the `WALLET` stream (use 3 in production). | 1–5 |
| `WALLET_FX_QUOTE_TTL` | `30s` | no | How long an FX quote's price holds, enforced by the database clock. | duration |
| `WALLET_FX_FEE_BPS` | `50` | no | Conversion fee in basis points of the sell amount (50 = 0.5 %). | 0–1000 |
| `WALLET_RECONCILE_EVERY` | `24h` | no | Reconciliation period. Compose sets `15s`. | ≥ 1s |
| `WALLET_RECONCILE_AT` | `2h` | no | Offset into each period: with `24h`, `2h` means 02:00 UTC. | duration |
| `WALLET_TLS_DIR` | `secrets/tls/wallet` | no | mTLS files. | files must load |

Fixed behaviour: idempotency keys expire after 24h (`idempotency.TTL`), and the cleanup loop runs hourly. The Redis cache TTL is 1h. The in-progress lease is 1 minute.

---

## Auth

Source: [`cmd/auth/config.go`](../../cmd/auth/config.go).

| Variable | Default | Required | Meaning | Validation |
|---|---|---|---|---|
| `AUTH_HTTP_ADDR` | `:8082` | no | Public auth API, probes and metrics. | |
| `AUTH_INTERNAL_ADDR` | `:9082` | no | mTLS listener. `GET /internal/users/{id}` is allowed for `notification` only. | |
| `AUTH_SHUTDOWN_TIMEOUT` | `10s` | no | | duration |
| `AUTH_DRAIN_DELAY` | `0` | no | | duration |
| `AUTH_DATABASE_URL` | none | **yes** | `auth_app` at runtime, `auth_owner` for `-migrate`. | |
| `AUTH_DB_MAX_CONNS` | `10` | no | | 1–100 |
| `AUTH_PRIVATE_KEY_FILE` | none | **yes** | Ed25519 private key (PEM, PKCS #8) that signs access tokens. Only auth has it. | |
| `AUTH_ACCESS_TOKEN_TTL` | `15m` | no | Access-token (JWT) lifetime. It cannot be revoked, so it is kept short. | 1m–1h |
| `AUTH_REFRESH_TOKEN_TTL` | `720h` (30 days) | no | Refresh-token lifetime. | must be > access TTL |
| `AUTH_TLS_DIR` | `secrets/tls/auth` | no | mTLS files. | files must load |

Fixed behaviour: passwords are hashed with argon2id at 64 MiB, t=3, p=4. Concurrent hashes are capped at `GOMAXPROCS`. Passwords must be 12–128 characters.

---

## Transfer

Source: [`cmd/transfer/config.go`](../../cmd/transfer/config.go).

| Variable | Default | Required | Meaning | Validation |
|---|---|---|---|---|
| `TRANSFER_HTTP_ADDR` | `:8083` | no | Transfer API, probes and metrics. | |
| `TRANSFER_INTERNAL_ADDR` | `:9083` | no | mTLS listener. The review API `/internal/transfers/{id}/approve\|reject` needs an `ops` certificate **and** a JWT with the `reviewer` role. pprof needs `ops`. | |
| `TRANSFER_SHUTDOWN_TIMEOUT` | `10s` | no | | duration |
| `TRANSFER_DRAIN_DELAY` | `0` | no | | duration |
| `TRANSFER_DATABASE_URL` | none | **yes** | `transfer_app` at runtime, `transfer_owner` for `-migrate`. | |
| `TRANSFER_DB_MAX_CONNS` | `10` | no | | 1–100 |
| `TRANSFER_WALLET_ADDR` | `dns:///localhost:9081` | no | Wallet gRPC target for holds and `DescribeWallet` (3s per call). | |
| `TRANSFER_AUTH_PUBLIC_KEY_FILE` | none | **yes** | Verifies access tokens. | |
| `TRANSFER_NATS_URL` | `nats://localhost:4222` | no | Must be reachable at start-up (creates the `TRANSFER` stream). | |
| `TRANSFER_NATS_REPLICAS` | `1` | no | JetStream replicas of the `TRANSFER` stream. | 1–5 |
| `TRANSFER_REDIS_URL` | `redis://localhost:6379/0` | no | Velocity counters. If Redis is down, transfers go to **review**; they are not denied and not allowed. | |
| `TRANSFER_REVIEW_TIMEOUT` | `24h` | no | A transfer in `in_review` longer than this is rejected (`review_timed_out`) and its hold released. | duration |
| `TRANSFER_RISK_MAX_COUNT` | `5` | no | Transfers per count window; one more is **denied** (`velocity_count`). Compose override via env. | int |
| `TRANSFER_RISK_COUNT_WINDOW` | `10m` | no | Sliding count window. | ≤ amount window |
| `TRANSFER_RISK_MAX_AMOUNT` | `200000` (USD cents = $2,000) | no | Sum per amount window above this goes to **review** (`velocity_amount`). | int |
| `TRANSFER_RISK_AMOUNT_WINDOW` | `24h` | no | Sliding amount window. | duration |
| `TRANSFER_RISK_REVIEW_ABOVE` | `100000` ($1,000) | no | A single transfer at or above this goes to review (`large_amount`). | int |
| `TRANSFER_RISK_FIRST_TIME_ABOVE` | `25000` ($250) | no | The most a new wallet or a new recipient can receive without review (`new_wallet`, `new_recipient`). | int |
| `TRANSFER_RISK_NEW_WALLET_AGE` | `24h` | no | A receiving wallet younger than this counts as "new". | duration |
| `TRANSFER_TLS_DIR` | `secrets/tls/transfer` | no | mTLS files. | files must load |

All risk amounts are in **US cents**. Transfers in other currencies are converted to USD first, rounding up. See [services/transfer.md](../services/transfer.md).

Orchestrator constants (not configurable): batch 10, lease 10s, poll 1s, first backoff 1s (doubles to a 1-minute cap, with jitter).

---

## Notification

Source: [`cmd/notification/config.go`](../../cmd/notification/config.go).

| Variable | Default | Required | Meaning | Validation |
|---|---|---|---|---|
| `NOTIFICATION_HTTP_ADDR` | `:8084` | no | Probes and metrics only (no API). | |
| `NOTIFICATION_SHUTDOWN_TIMEOUT` | `10s` | no | | duration |
| `NOTIFICATION_DRAIN_DELAY` | `0` | no | | duration |
| `NOTIFICATION_DATABASE_URL` | none | **yes** | `notification_app` at runtime, `notification_owner` for `-migrate`. | |
| `NOTIFICATION_DB_MAX_CONNS` | `10` | no | | 1–100 |
| `NOTIFICATION_NATS_URL` | `nats://localhost:4222` | no | Consumes `TRANSFER` and `WALLET`. NATS is part of readiness. | |
| `NOTIFICATION_AUTH_URL` | `https://localhost:9082` | no | Auth's **internal mTLS** port, used to look up email addresses (cached for 1 minute, 5s timeout). | |
| `NOTIFICATION_SMTP_ADDR` | `localhost:1025` | no | SMTP server (Mailpit in development). Sender: `no-reply@payments.example`. | |
| `NOTIFICATION_TLS_DIR` | `secrets/tls/notification` | no | mTLS client certificate used to call auth. | files must load |

Consumer constants: durable `notification`, `AckWait` 30s, `MaxDeliver` 5, `MaxAckPending` 100, backoff 1s doubling to 1m with jitter.

---

## Webhook

Source: [`cmd/webhook/config.go`](../../cmd/webhook/config.go). The webhook service uses **no mTLS**: it has no TLS directory and no internal port.

| Variable | Default | Required | Meaning | Validation |
|---|---|---|---|---|
| `WEBHOOK_HTTP_ADDR` | `:8085` | no | Webhook API, probes and metrics. | |
| `WEBHOOK_SHUTDOWN_TIMEOUT` | `10s` | no | | duration |
| `WEBHOOK_DRAIN_DELAY` | `0` | no | | duration |
| `WEBHOOK_DATABASE_URL` | none | **yes** | `webhook_app` at runtime, `webhook_owner` for `-migrate`. | |
| `WEBHOOK_DB_MAX_CONNS` | `10` | no | | 1–100 |
| `WEBHOOK_NATS_URL` | `nats://localhost:4222` | no | Consumes `TRANSFER`. NATS is part of readiness. | |
| `WEBHOOK_AUTH_PUBLIC_KEY_FILE` | none | **yes** | Verifies access tokens. | |
| `WEBHOOK_RETRY_SCHEDULE` | `5s,5m,30m,2h,5h,10h,10h` | no | Comma-separated waits before each retry. After the last one fails, the delivery is `failed`. Compose passes `${WEBHOOK_RETRY_SCHEDULE:-}`, and blank means the default. | every item a duration |

Worker constants: batch 20, poll 1s, lease 1 minute, HTTP timeout 10s, dial timeout 5s, retry jitter up to +10 %.

---

## Command-line flags

| Binary | Flag | Effect |
|---|---|---|
| gateway | `-healthcheck` | `GET http://127.0.0.1:<GATEWAY_METRICS_ADDR port>/readyz`. Exits 0 when ready, 1 otherwise. Used by the Dockerfile `HEALTHCHECK`. |
| wallet, auth, transfer, notification, webhook | `-healthcheck` | Same, against `<SERVICE>_HTTP_ADDR`. |
| wallet, auth, transfer, notification, webhook | `-migrate` | Applies the embedded migrations for that service ([`db/migrations.go`](../../db/migrations.go)), logs `schema_version`, and exits. Safe to run concurrently: golang-migrate takes an advisory lock. Run it with the **owner** DSN. |
| notification | `-replay-dead-letters` | Re-processes every row in `dead_letters` with `replayed_at IS NULL` through the normal idempotent path, marks the successes, and exits. `make replay-dead-letters` wraps it. |

All flags are parsed **before** configuration loads, so `-healthcheck` still needs the required variables (for example `<SERVICE>_DATABASE_URL`) to be set. In containers they always are.

<a id="tools"></a>
## Tools: devca, chaos, eventlog, webhook-receiver

| Tool | Flag / env | Default | Meaning |
|---|---|---|---|
| [`cmd/devca`](../../cmd/devca/main.go) | `-dir` | `secrets/tls` | Output directory. Each name in the arguments gets `<dir>/<name>/{ca.pem,cert.pem,key.pem}`. |
| | `-valid` | `168h` (7 days) | Lifetime of the CA and of every certificate. |
| | args | | Service names, e.g. `gateway wallet auth transfer notification ops`. Each is the certificate's only DNS SAN. |
| [`cmd/chaos`](../../cmd/chaos/main.go) | `-gateway` | `http://localhost:8080` | API base URL. |
| | `-customers` | `20` | Customers, each with a $50 USD deposit. One extra EUR wallet is added. |
| | `-rate` | `20` | Transfers per second. |
| | `-duration` | `1m` | How long to send load. |
| | `-settle` | `3m` | Time allowed afterwards for sagas and outboxes to drain. |
| | `-faults` | none | Shell script run alongside the load (e.g. `chaos/gameday.sh`). |
| | (constants) | | Wallet DB `postgres://payments:payments@localhost:5432/wallet`, transfer DB `.../transfer`, NATS `nats.DefaultURL`. |
| [`cmd/eventlog`](../../cmd/eventlog/main.go) | `NATS_URL` | `nats://localhost:4222` | Durable consumer `eventlog` on `wallet.events.>`. Prints each event. |
| [`cmd/webhook-receiver`](../../cmd/webhook-receiver/main.go) | `WEBHOOK_SECRET` | none (**required**) | The `whsec_…` secret returned when the endpoint was created. Listens on `:8090`, path `POST /webhooks`. |

---

## Secrets and files

No secret is baked into an image or committed. `secrets/` is in [`.gitignore`](../../.gitignore) and excluded by the [`.dockerignore`](../../.dockerignore) allowlist.

```text
secrets/
├── auth_ed25519.pem          # Ed25519 private key, PKCS#8  (make keys, umask 077)
├── auth_ed25519.pub.pem      # Ed25519 public key, PKIX     (make keys)
└── tls/                      # make certs → go run ./cmd/devca
    ├── gateway/      {ca.pem, cert.pem, key.pem}
    ├── wallet/       {ca.pem, cert.pem, key.pem}
    ├── auth/         {ca.pem, cert.pem, key.pem}
    ├── transfer/     {ca.pem, cert.pem, key.pem}
    ├── notification/ {ca.pem, cert.pem, key.pem}
    └── ops/          {ca.pem, cert.pem, key.pem}   # for humans/tools: pprof, reports, reviews
```

| File | Who reads it | Format | Mounted at (Compose) | Mounted at (Helm) |
|---|---|---|---|---|
| `auth_ed25519.pem` | auth | PEM `PRIVATE KEY` (PKCS #8, Ed25519) | `/run/secrets/auth_private_key` | Secret `auth-private-key` → `/run/secrets/auth/private.pem` |
| `auth_ed25519.pub.pem` | gateway, wallet, transfer, webhook | PEM `PUBLIC KEY` (PKIX) | `/run/secrets/auth_public_key` | Secret `auth-public-key` → `/run/secrets/auth/public.pem` |
| `tls/<svc>/ca.pem` | every mTLS service | PEM CA certificate (ECDSA P-256) | `/run/secrets/<svc>_tls/` | Secret `<svc>-tls` → `/run/secrets/tls/` |
| `tls/<svc>/cert.pem` | that service | PEM leaf, SAN = `<svc>`, server+client EKU | same | same |
| `tls/<svc>/key.pem` | that service | PEM `PRIVATE KEY`, mode 0600 | same | same, `defaultMode: 0440` |

**Key ID:** every JWT carries `kid` = base64url of the first 8 bytes of SHA-256(public key) ([`authn.KeyID`](../../internal/platform/authn/authn.go)). Verifiers accept **only** their single configured key. See the key-rotation note in the [runbook](runbook.md#signing-key-rotation).

```bash
make keys    # refuses to overwrite an existing private key
make certs   # new CA every run: restart every service afterwards
```

On Linux CI the containers run as `nonroot` (uid 65532), so the files must be world-readable: `make keys certs && chmod -R a+rX secrets`.

---

## Database URLs and roles

Each service has its own database and two roles ([`deploy/postgres/00-roles.sql`](../../deploy/postgres/00-roles.sql), [`01-create-databases.sql`](../../deploy/postgres/01-create-databases.sql)):

| Service | Runtime DSN (`*_app`) | Migration DSN (`*_owner`) |
|---|---|---|
| wallet | `postgres://wallet_app:wallet_app@postgres:5432/wallet?sslmode=disable` | `postgres://wallet_owner:wallet_owner@postgres:5432/wallet?sslmode=disable` |
| auth | `postgres://auth_app:auth_app@…/auth` | `postgres://auth_owner:auth_owner@…/auth` |
| transfer | `postgres://transfer_app:transfer_app@…/transfer` | `postgres://transfer_owner:transfer_owner@…/transfer` |
| notification | `postgres://notification_app:notification_app@…/notification` | `postgres://notification_owner:notification_owner@…/notification` |
| webhook | `postgres://webhook_app:webhook_app@…/webhook` | `postgres://webhook_owner:webhook_owner@…/webhook` |

These passwords are **development only**. The `make run-*` targets on the host use the superuser `payments:payments`, which is convenient but bypasses the least-privilege roles. For a realistic local run, set the `*_DATABASE_URL` variables to the `_app` role yourself.

---

## Compose overrides

[`docker-compose.yml`](../../docker-compose.yml) reads a few variables from your shell:

| Variable | Default in Compose | Set by | Purpose |
|---|---|---|---|
| `VERSION` | `dev` | you | Build arg stamped into `main.version`. |
| `GATEWAY_IP_LIMIT` | `20` | `make loadtest-up`, `make chaos-up`, CI = `1000` | k6 and chaos sign up many users from one IP. |
| `TRANSFER_RISK_MAX_COUNT` | `5` | same = `1000` | Load tests send far more than 5 transfers per 10 minutes per user. |
| `GATEWAY_TRANSFER_URL` | `http://transfer:8083` | `make chaos-up` = `http://toxiproxy:18083` | Route gateway → transfer through Toxiproxy. |
| `TRANSFER_WALLET_ADDR` | `dns:///wallet:9081` | `make chaos-up` = `dns:///toxiproxy:19081` | Route transfer → wallet gRPC through Toxiproxy. |
| `WEBHOOK_RETRY_SCHEDULE` | blank (= default) | you | Shorten retries for demos, e.g. `1s,2s,4s`. |
| `WALLET_RECONCILE_EVERY` | hard-coded `15s` | – | Reconciliation every 15 seconds, to watch it work. |

```bash
GATEWAY_IP_LIMIT=1000 TRANSFER_RISK_MAX_COUNT=1000 docker compose --profile app up -d --build --wait
WEBHOOK_RETRY_SCHEDULE=1s,2s,4s docker compose --profile app up -d webhook
```

---

## Kubernetes (Helm) configuration

Each service's ConfigMap is rendered by the `payments.env` helper ([`_helpers.tpl`](../../deploy/helm/payments/templates/_helpers.tpl)):

```mermaid
flowchart LR
    A["values.yaml env, APP_ENV=production, LOG_FORMAT=json"] --> M["merge: service env wins"]
    B["services.NAME.env"] --> M
    C["drainDelay: 5s"] --> D["NAME_DRAIN_DELAY"]
    K["values-kind.yaml, APP_ENV=development, GATEWAY_IP_LIMIT=1000, TRANSFER_RISK_MAX_COUNT=1000"] --> A
    K --> B
    M --> CM["ConfigMap NAME"]
    D --> CM
    S["Secret NAME-db, url / owner-url"] --> P["Pod env NAME_DATABASE_URL"]
    CM --> P
    L["limits.memory"] --> G["GOMEMLIMIT"]
    G --> P
```

`values-kind.yaml` sets `APP_ENV: development`, because the built-in FX rates are refused in production and no production rate provider exists yet. See [deployment.md](deployment.md).

---

## Development vs production

| Concern | `APP_ENV=development` | `APP_ENV=production` | Source |
|---|---|---|---|
| Default log format | `text`, time of day only | `json` | `cmd/*/config.go`, [`logging`](../../internal/platform/logging/logging.go) |
| Trace sampling | 100 % of traces | 10 %, parent-based | [`telemetry.Setup`](../../internal/platform/telemetry/telemetry.go) |
| gRPC server reflection (wallet) | on (grpcurl works) | off | [`cmd/wallet/main.go`](../../cmd/wallet/main.go) |
| Webhook endpoint URLs | `http` or `https`. Loopback and private IPs allowed. Link-local, unspecified and multicast **always** refused. | `https` only. Loopback and private (RFC 1918) addresses also refused, at URL check **and** at dial time. | [`webhook/client.go`](../../internal/webhook/client.go) |
| FX rates | Built-in [`devrates.json`](../../internal/fx/devrates.json) | `fx.DevRates` returns an error, so **wallet and transfer refuse to start** until a real `fx.Provider` is wired in | [`fx/provider.go`](../../internal/fx/provider.go) |
| JetStream replicas | 1 | set `*_NATS_REPLICAS=3` | configs |

---

## Port map

| Service | Port | Protocol | Exposure | What |
|---|---|---|---|---|
| gateway | 8080 | HTTP | **public** | Public REST API |
| gateway | 9080 | HTTP | cluster | `/metrics`, `/healthz`, `/readyz` |
| gateway | 9088 | HTTPS mTLS | ops | pprof |
| wallet | 8081 | HTTP | cluster | REST `/v1/*` (behind gateway), probes, metrics |
| wallet | 9081 | gRPC mTLS | cluster | `WalletService` (gateway), `HoldService` (transfer), `Health` |
| wallet | 9091 | HTTPS mTLS | ops | trial balance CSV, pprof |
| auth | 8082 | HTTP | cluster | `/v1/auth/*`, probes, metrics |
| auth | 9082 | HTTPS mTLS | notification | `/internal/users/{id}` |
| transfer | 8083 | HTTP | cluster | `/v1/transfers*`, probes, metrics |
| transfer | 9083 | HTTPS mTLS | ops + reviewer | review API, pprof |
| notification | 8084 | HTTP | cluster | probes, metrics |
| webhook | 8085 | HTTP | cluster | `/v1/webhooks/*`, probes, metrics |
| webhook-receiver | 8090 | HTTP | local demo | `POST /webhooks` |
| postgres / redis / nats | 5432 / 6379 / 4222 (+8222 monitor) | | infra | |
| jaeger / prometheus / grafana / mailpit | 16686, 4317, 4318 / 9090 / 3000 / 8025, 1025 | | dev tools | |
| toxiproxy | 8474 (API), 18083, 19081 | TCP | chaos profile | |

Related: [deployment.md](deployment.md) · [observability.md](observability.md) · [runbook.md](runbook.md) · [security model](../security/security-model.md)
