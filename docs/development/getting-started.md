# Getting Started (Developer Guide)

This guide takes you from a fresh clone to a running Payments system: keys, certificates, infrastructure, migrations, and six services. It then walks through a first money movement with `curl`. It also covers the API playbooks in `api/*.http`, the webhook receiver and event-log demos, code generation, how to add a migration or an endpoint, the project's coding conventions, and a troubleshooting FAQ.

## Contents

- [Prerequisites](#prerequisites)
- [Repository layout](#repository-layout)
- [First run in five commands](#first-run-in-five-commands)
- [Option 1: whole system in containers](#option-1-whole-system-in-containers)
- [Option 2: services on your machine](#option-2-services-on-your-machine)
- [Your first transfer with curl](#your-first-transfer-with-curl)
- [The API playbooks (`api/*.http`)](#the-api-playbooks-apihttp)
- [Demo: receiving webhooks](#demo-receiving-webhooks)
- [Demo: watching wallet events](#demo-watching-wallet-events)
- [Code generation](#code-generation)
- [Adding a migration](#adding-a-migration)
- [Adding an endpoint, end to end](#adding-an-endpoint-end-to-end)
- [Conventions](#conventions)
- [Makefile reference](#makefile-reference)
- [Troubleshooting FAQ](#troubleshooting-faq)

---

## Prerequisites

| Tool | Version | Needed for | Install |
|---|---|---|---|
| Go | **1.26.11** (from `go.mod`) | everything | https://go.dev/dl |
| Docker + Compose v2 | recent | infrastructure, images, Testcontainers | Docker Desktop or Engine |
| make, sh | any | the Makefile (POSIX shell) | Linux/macOS built in. On Windows use WSL2 or Git Bash. |
| openssl | 1.1.1+ / 3.x | `make keys` (Ed25519) | system package |
| jq | any | `scripts/traffic.sh`, examples here | system package |
| migrate CLI | v4 | `make migrate-*` (optional: services also have `-migrate`) | `go install -tags 'postgres' github.com/golang-migrate/migrate/v4/cmd/migrate@latest` |
| sqlc | v2 config | `make generate` | `go install github.com/sqlc-dev/sqlc/cmd/sqlc@latest` |
| buf | 1.72 in CI | `make generate`, proto lint | `go install github.com/bufbuild/buf/cmd/buf@latest` |
| protoc-gen-go, protoc-gen-go-grpc | – | `buf generate` (local plugins) | `go install google.golang.org/protobuf/cmd/protoc-gen-go@latest` and `go install google.golang.org/grpc/cmd/protoc-gen-go-grpc@latest` |
| k6 | – | `make loadtest` | none: runs from the `grafana/k6` image |
| kind, kubectl, helm | – | Kubernetes only | see [deployment.md](../operations/deployment.md) |
| VS Code REST Client | – | `api/*.http` | extension `humao.rest-client` |

`staticcheck`, `govulncheck` and `benchstat` are Go **tool dependencies** in `go.mod`, so `go tool staticcheck ./...` works with nothing else installed.

The Makefile's `migrate-*` targets pass a `postgres://` URL, so build the CLI with the `postgres` tag as shown above. (The services themselves migrate through the `pgx5` driver, which is compiled in.)

---

## Repository layout

```text
.
├── cmd/                    # one main package per binary
│   ├── gateway auth wallet transfer notification webhook   # the six services
│   ├── devca               # development CA for mTLS
│   ├── eventlog            # prints WALLET events (durable consumer)
│   ├── webhook-receiver    # example merchant webhook receiver
│   └── chaos               # game-day harness
├── internal/
│   ├── <service>/          # each service's domain: service, store, http, grpc
│   ├── <service>/<svc>db/  # sqlc-generated query code (do not edit)
│   ├── fx/                 # exact-decimal currency arithmetic
│   └── platform/           # shared plumbing: httpx, grpcx, authn, mtls, outbox,
│                           # idempotency, jobs, postgres, natsx, telemetry, ...
├── db/<service>/migrations # SQL migrations, embedded into each binary
├── db/<service>/queries    # SQL for sqlc
├── proto/wallet/v1         # gRPC contract;  gen/ = generated Go
├── api/                    # REST Client playbooks
├── deploy/                 # postgres init, prometheus, grafana, helm, kind, chaos
├── loadtest/ chaos/ scripts/
└── docs/
```

Read the service pages under [docs/services](../services/README.md) for each package's design.

---

## First run in five commands

```bash
git clone https://github.com/RISHII7/payments.git && cd payments
make keys                                             # secrets/auth_ed25519{,.pub}.pem
make certs                                            # secrets/tls/<svc>/{ca,cert,key}.pem, 7 days
docker compose --profile app up -d --build --wait     # infra + migrations + 6 services
curl -s localhost:9080/readyz                         # {"status":"ready"}
```

```mermaid
flowchart LR
    A["make keys"] --> B["make certs"]
    B --> C["docker compose --profile app, up -d --build --wait"]
    C --> D["postgres runs deploy/postgres/*.sql, roles, 5 databases, extensions"]
    D --> E["svc-migrate containers, as owner roles"]
    E --> F["services start as app roles, streams created"]
    F --> G["gateway on :8080"]
```

On Linux, the containers run as uid 65532. If a container can't read its secrets, run `chmod -R a+rX secrets` (this is what CI does).

---

## Option 1: whole system in containers

```bash
docker compose --profile app up -d --build --wait
docker compose --profile app ps
docker compose --profile app logs -f gateway transfer
docker compose --profile app up -d --build wallet     # rebuild one service after a change
docker compose --profile app down                     # stop (keep data)
docker compose --profile app down -v                  # stop and wipe the database volume
```

The developer UIs are Grafana http://localhost:3000, Jaeger http://localhost:16686, Prometheus http://localhost:9090 and Mailpit http://localhost:8025.

## Option 2: services on your machine

Faster for iterating on one service, and you can attach a debugger.

```bash
docker compose up -d       # infrastructure only (the services are in the "app" profile)

# Migrate each database as its owner role
for s in wallet auth transfer notification webhook; do
  make migrate-up SERVICE=$s DB_URL="postgres://${s}_owner:${s}_owner@localhost:5432/$s?sslmode=disable"
done
# ...or without the migrate CLI, through the binaries themselves:
for s in wallet auth transfer notification webhook; do
  U=$(echo $s | tr a-z A-Z)
  env ${U}_DATABASE_URL="postgres://${s}_owner:${s}_owner@localhost:5432/$s?sslmode=disable" \
      ${U}_AUTH_PUBLIC_KEY_FILE=secrets/auth_ed25519.pub.pem AUTH_PRIVATE_KEY_FILE=secrets/auth_ed25519.pem \
      go run ./cmd/$s -migrate
done

# Then one terminal per service
make run-auth
make run-wallet
make run-transfer
make run-notification
make run-webhook
make run-gateway
```

The `run-*` targets connect as the superuser `payments` for convenience. Pass flags with `ARGS`, e.g. `make run-wallet ARGS=-migrate`. Override variables inline, e.g. `LOG_LEVEL=debug make run-transfer`. All variables are listed in [configuration.md](../operations/configuration.md).

---

## Your first transfer with curl

```mermaid
sequenceDiagram
    participant You
    participant G as gateway :8080
    You->>G: POST /v1/auth/register x2, alice and bob
    You->>G: POST /v1/auth/login, get access_token
    You->>G: POST /v1/wallets, currency USD
    You->>G: POST /v1/wallets/ID/deposits with Idempotency-Key
    You->>G: POST /v1/transfers with Idempotency-Key
    G-->>You: 202 Accepted, state pending, Location header
    You->>G: GET /v1/transfers/ID
    G-->>You: state completed
```

```bash
API=localhost:8080
PW='correct horse battery staple'      # 12 to 128 characters

# Alice and Bob
for who in alice bob; do
  curl -s $API/v1/auth/register -H 'Content-Type: application/json' \
    -d "{\"email\":\"$who@example.com\",\"password\":\"$PW\"}"; echo
done
ALICE=$(curl -s $API/v1/auth/login -d "{\"email\":\"alice@example.com\",\"password\":\"$PW\"}" | jq -r .access_token)
BOB=$(curl -s $API/v1/auth/login -d "{\"email\":\"bob@example.com\",\"password\":\"$PW\"}" | jq -r .access_token)

# A USD wallet each
AW=$(curl -s $API/v1/wallets -H "Authorization: Bearer $ALICE" -d '{"currency":"USD"}' | jq -r .id)
BW=$(curl -s $API/v1/wallets -H "Authorization: Bearer $BOB"   -d '{"currency":"USD"}' | jq -r .id)

# Alice deposits $50.00: amounts are integers in minor units (cents)
curl -s $API/v1/wallets/$AW/deposits -H "Authorization: Bearer $ALICE" \
  -H "Idempotency-Key: $(uuidgen)" -d '{"amount":5000,"currency":"USD"}' | jq

# Alice pays Bob $15.00: asynchronous, answered 202 with a Location to follow
T=$(curl -s $API/v1/transfers -H "Authorization: Bearer $ALICE" -H "Idempotency-Key: $(uuidgen)" \
  -d "{\"from\":\"$AW\",\"to\":\"$BW\",\"amount\":1500,\"currency\":\"USD\"}" | tee /dev/stderr | jq -r .id)

sleep 1
curl -s $API/v1/transfers/$T -H "Authorization: Bearer $ALICE" | jq '.state'     # "completed"
curl -s $API/v1/wallets/$AW/balance -H "Authorization: Bearer $ALICE" | jq      # 3500
curl -s $API/v1/wallets/$BW/balance -H "Authorization: Bearer $BOB"   | jq      # 1500
curl -s "$API/v1/wallets/$AW/statement.csv?from=$(date -u +%F)&to=$(date -u +%F)" -H "Authorization: Bearer $ALICE"
```

Then look at:

- **Mailpit** (http://localhost:8025): "You sent 15.00 USD" for Alice, and "You received 15.00 USD" for Bob.
- **Jaeger**: service `gateway`, operation `POST /v1/transfers`. The trace includes the `saga hold`/`saga capture` spans and the `publish` and `process` spans.

Send the transfer again with the **same** `Idempotency-Key`: you get the same transfer back with `Idempotent-Replayed: true`, and no money moves twice. If `uuidgen` is missing, use `cat /proc/sys/kernel/random/uuid` or any unique string.

---

## The API playbooks (`api/*.http`)

Open them in VS Code with the REST Client extension and send the requests in order ("Send Request" above each `###`). Variables such as `{{login.response.body.access_token}}` chain the responses.

| File | Walks through |
|---|---|
| [`gateway.http`](../../api/gateway.http) | Register, login, wallet, deposit, transfer with `X-Request-ID`, missing token (401), someone else's wallet (404), CORS preflight from a known and an unknown origin |
| [`transfers.http`](../../api/transfers.http) | A transfer saga followed via its `Location` header, an insufficient-funds transfer, balances |
| [`fx.http`](../../api/fx.http) | Quote USD→EUR by sell amount and by buy amount, convert once, re-using a used quote (`quote_used`) |
| [`risk.http`](../../api/risk.http) | A small transfer, a velocity burst (denied after 5 in 10 minutes), a large transfer (review), an attempt to reach `/internal` through the gateway (404) |
| [`reports.http`](../../api/reports.http) | CSV statements, and another user's statement (404) |
| [`webhooks.http`](../../api/webhooks.http) | Register an endpoint, the delivery log, replay, a forged webhook rejected by the receiver, the SSRF guard (`169.254.169.254` refused) |

Most playbooks assume a **fresh database** (`docker compose --profile app down -v`), because they register fixed emails.

---

## Demo: receiving webhooks

```bash
# 1. Register an endpoint (webhooks.http does this), and keep the secret from the 201 response
curl -s localhost:8080/v1/webhooks/endpoints -H "Authorization: Bearer $ALICE" \
  -d '{"url":"http://host.docker.internal:8090/webhooks","event_types":["transfer.completed.v1","transfer.failed.v1"]}' | jq
# 2. Run the example receiver with that secret
WEBHOOK_SECRET='whsec_...' go run ./cmd/webhook-receiver
# 3. Make a transfer. The receiver prints:  verified <id>: transfer.completed.v1, 1500 USD
```

`host.docker.internal` reaches your machine from the webhook container. Compose adds the `host-gateway` mapping for Linux. Loopback and private addresses are allowed only in development.

## Demo: watching wallet events

```bash
go run ./cmd/eventlog      # durable consumer "eventlog" on wallet.events.>
# #12 14:03:22 wallet.transfer.completed.v1 about 0193... (delivery 1)
```

Stop it and start it again: it resumes where it left off. A new consumer starts from the first event in the stream (30-day retention).

---

## Code generation

```bash
make generate     # sqlc generate, then buf lint, then buf generate
```

| Generator | Input | Output | Config |
|---|---|---|---|
| sqlc | `db/<svc>/migrations` (schema) + `db/<svc>/queries/*.sql` | `internal/<svc>/<svc>db/*.go` | [`sqlc.yaml`](../../sqlc.yaml): pgx/v5, `uuid.UUID`, `time.Time`, `trace_context` as `propagation.MapCarrier`, `fx_quotes.rate` as `fx.Rate` |
| buf | `proto/wallet/v1/wallet.proto` | `gen/wallet/v1/*.pb.go`, `*_grpc.pb.go` | [`buf.yaml`](../../buf.yaml) (STANDARD lint, FILE breaking), [`buf.gen.yaml`](../../buf.gen.yaml) (`clean: true`) |

Commit the generated code. CI does not regenerate it, but `buf` checks lint and breaking changes against the base branch.

---

## Adding a migration

```bash
make migrate-new SERVICE=transfer name=add_transfer_memo
# creates db/transfer/migrations/000006_add_transfer_memo.{up,down}.sql
```

Rules the existing migrations follow:

- Wrap multi-statement migrations in `BEGIN; … COMMIT;`, except `CREATE INDEX CONCURRENTLY`, which must be alone in its file (see wallet `000010`).
- Always write the `.down.sql`.
- Grants: tables created by the owner automatically grant `SELECT, INSERT, UPDATE, DELETE` to the `_app` role (default privileges in [`01-create-databases.sql`](../../deploy/postgres/01-create-databases.sql)). Revoke what the app must not do, as `000009_append_only` and `000005_audit_log` do.
- Prefer `CHECK` constraints over enums for states that will grow (see `transfers.state`).
- Constant defaults on new columns avoid a table rewrite.
- Run `make generate` if the queries use the new schema.

Migrations are embedded (`//go:embed */migrations/*.sql`), so a rebuilt binary or image carries them. They are applied by `-migrate`, which is what Compose and Helm run before the service starts.

---

## Adding an endpoint, end to end

Example: "GET /v1/transfers" listing the caller's transfers.

```mermaid
flowchart LR
    Q["1. SQL query, db/transfer/queries"] --> S["2. make generate, transferdb"]
    S --> ST["3. Store method, internal/transfer/store.go"]
    ST --> H["4. Handler + route, internal/transfer/http.go"]
    H --> G["5. Gateway route, internal/gateway/gateway.go"]
    G --> T["6. Tests, unit + testkit integration"]
    T --> D["7. api/*.http + docs"]
```

1. **Query** in `db/transfer/queries/transfers.sql`:
   ```sql
   -- name: ListTransfersByUser :many
   SELECT * FROM transfers WHERE user_id = $1 ORDER BY created_at DESC LIMIT $2;
   ```
2. `make generate`.
3. **Store:** a method that calls `s.q.ListTransfersByUser` and maps rows with `fromRow`. Wrap errors with context: `fmt.Errorf("list transfers: %w", err)`.
4. **Handler:** register `mux.Handle("GET /v1/transfers", httpx.HandlerFunc(h.list))`. Read the caller with `authn.UserID(r.Context())`. Validate with `apperr.ValidationError`, return errors rather than writing them, and respond with `httpx.WriteJSON`.
5. **Gateway:** add `mux.Handle("GET /v1/transfers", private(transferTimeout, transfers))`. The gateway holds no business rules.
6. **Tests:** pure validation as a unit test; anything touching SQL as an integration test using the package's `TestMain` testkit. See [testing.md](testing.md).
7. Add a request to an `api/*.http` file and document it in [docs/api/rest.md](../api/rest.md).

If the endpoint **moves money**, require an `Idempotency-Key` and run the work through `idempotency.Store.Run` (wallet), or rely on a unique key in the domain table (transfer: `UNIQUE (user_id, idempotency_key)`).

---

## Conventions

| Area | Convention | Where to see it |
|---|---|---|
| Money | `int64` **minor units** with a currency, never floats. Rates are `fx.Rate` (int64 ten-billionths), and division goes through `math/big`. | `wallet.Money`, `internal/fx` |
| Errors | Domain errors wrap `apperr.ErrNotFound`/`ErrConflict`/`ErrUnauthenticated`/`ErrForbidden`, or are `*apperr.ValidationError` / `*apperr.RuleError`. **Only** `httpx.classify` and `grpcx.ToStatus` map them to status codes. | `internal/platform/apperr` |
| Handlers | `httpx.HandlerFunc` returns an `error`. Write nothing before returning one. | `internal/*/http.go` |
| Validation | Collect every field problem with `ValidationError.Add`, then `return v.Err()` (never `v` itself). | `wallet.Service` |
| Layers | handler (transport only) → service (rules) → store (SQL, transactions) → sqlc queries. No ORM. | wallet, transfer |
| Authorisation by visibility | `Service.As(user)` only sees that user's wallets. Other people's resources are a **404**, not a 403. | `wallet/service.go` |
| Transactions | `READ COMMITTED` with explicit row locks (`FOR UPDATE`), locked in a stable order. `postgres.Retry` handles serialization failures and deadlocks. | `wallet/transfer.go` |
| Events | Written to `outbox` in the **same transaction** as the change. Never publish directly. | `wallet/events.go`, `transfer/store.go` |
| Config | Env vars only, through `config.Env`, which reports every problem at once. | `cmd/*/config.go` |
| Comments | Plain, full sentences that explain *why*. Every exported identifier is documented. | everywhere |
| Logging | `slog` with context (`InfoContext`) so request, user and trace IDs attach automatically. | `internal/platform/logging` |
| JSON | Strict decoding: unknown fields rejected, one value, 1 MiB max. API types are separate from DB models. | `httpx.DecodeJSON` |
| Lint | `go vet` + `staticcheck` (S1016 off) + `govulncheck` | CI |

---

## Makefile reference

| Target | Does |
|---|---|
| `make keys` | New Ed25519 key pair in `secrets/` (refuses to overwrite) |
| `make certs` | New dev CA + certificates for gateway, wallet, auth, transfer, notification, ops |
| `make migrate-up / migrate-down / migrate-version` | golang-migrate on `SERVICE` (default wallet) at `DB_URL` |
| `make migrate-new name=x [SERVICE=s]` | New numbered migration pair |
| `make generate` | sqlc + buf lint + buf generate |
| `make test` | Unit tests (`-short`, no Docker) |
| `make test-integration` | All tests with Testcontainers, `-p 4` |
| `make test-race` | All tests with the race detector (CI) |
| `make cover` | Coverage of tested packages, then the total |
| `make run-<svc>` | Build and run a service on the host |
| `make loadtest-up` / `make loadtest` / `make sagas` | Load-test stack, k6 run, saga latency |
| `make chaos-up` | Load-test stack + Toxiproxy |
| `make dead-letters` / `make replay-dead-letters` | Inspect and replay failed notifications |
| `make reconciliation` | Discrepancies of the last reconciliation |
| `make slow-queries` | Top queries by mean time |
| `make k8s-secrets` / `make images` / `make deploy` | Kubernetes (kind) workflow |

Variables: `SERVICE`, `DB_URL`, `PKGS`, `TESTFLAGS`, `ARGS`, `VERSION`, `TAG`.

---

## Troubleshooting FAQ

| Problem | Cause and fix |
|---|---|
| `wallet: invalid configuration: WALLET_DATABASE_URL: required, but not set` (exit 2) | Running the binary directly: set the required variables, or use `make run-wallet`. |
| `read auth public key: open secrets/auth_ed25519.pub.pem` | Run `make keys`. |
| `load certificates: mtls: open secrets/tls/wallet/cert.pem` | Run `make certs`. |
| Gateway 502 on wallet routes; `tls: certificate has expired` | Dev certificates last 7 days: `make certs`, then restart every service. |
| Containers exit with `permission denied` on `/run/secrets/...` (Linux) | `chmod -R a+rX secrets`: containers run as uid 65532. |
| `role "wallet_app" does not exist` / `database "wallet" does not exist` | The init scripts only run when the Postgres volume is **created**. Reset with `docker compose down -v`, then start again. |
| `bind: address already in use` on 5432, 6379, 8080, … | Another local Postgres, Redis or app is using the port. Stop it or change the port mapping in Compose. |
| `make` fails on Windows (`umask`, `test -n`, `mkdir -p`) | The Makefile is POSIX shell. Use WSL2 or Git Bash. Under PowerShell, run the equivalent commands by hand. |
| Transfer stays `in_review` | Over a risk threshold, or Redis is down (`velocity_unknown`). Approve it as a reviewer: see the [runbook](../operations/runbook.md#transfers-piling-up-in-review). |
| Transfer `failed` with `risk_declined` after a few transfers | Velocity limit: more than 5 in 10 minutes. Raise `TRANSFER_RISK_MAX_COUNT` for testing. |
| 429 `rate_limited` while testing | 20/min per IP on login and register. Raise `GATEWAY_IP_LIMIT` (`make loadtest-up` uses 1000). |
| `idempotency_key_required` | Deposits, transfers and conversions need an `Idempotency-Key` header (1–255 chars). |
| `idempotency_key_reused` | Same key, different body. Use a new key per distinct request. |
| `wallet and transfer won't start with APP_ENV=production` | By design: no production FX provider is configured. Keep `development` locally. |
| Integration tests hang or fail to start containers | Docker must be running. Run `make test` (with `-short`) to skip them. |
| No traces in Jaeger for host-run services | `make run-*` sets `OTEL_EXPORTER_OTLP_ENDPOINT=http://localhost:4318`. Running with `go run` needs that set yourself. |
| Prometheus targets DOWN | Prometheus scrapes `host.docker.internal`. On Linux, Compose adds `host-gateway`. Check the service is actually listening. |

Related: [testing.md](testing.md) · [configuration.md](../operations/configuration.md) · [deployment.md](../operations/deployment.md) · [architecture](../architecture/overview.md)
