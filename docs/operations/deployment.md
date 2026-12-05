# Deployment Guide

Payments ships as **six Go services** (gateway, wallet, auth, transfer, notification, webhook). All six are built from one Dockerfile into six distroless images, and they depend on Postgres, Redis, NATS JetStream and an SMTP server. This guide covers the three supported ways to run the system: **host processes** against Compose infrastructure, the **full Compose stack**, and **Kubernetes** (a kind cluster plus the Helm chart). It also describes the container image, the CI/CD pipeline, the image tagging policy, and a production-readiness checklist with every known gap stated plainly.

## Contents

- [Deployment topologies at a glance](#deployment-topologies-at-a-glance)
- [A. Host processes + Compose infrastructure](#a-host-processes--compose-infrastructure)
- [B. Full stack with Docker Compose](#b-full-stack-with-docker-compose)
- [C. Kubernetes with kind and Helm](#c-kubernetes-with-kind-and-helm)
- [The container image](#the-container-image)
- [CI/CD pipeline](#cicd-pipeline)
- [Image tagging and versioning](#image-tagging-and-versioning)
- [Start-up, shutdown and zero-downtime rollouts](#start-up-shutdown-and-zero-downtime-rollouts)
- [Production readiness checklist and known gaps](#production-readiness-checklist-and-known-gaps)

---

## Deployment topologies at a glance

| | A. Host processes | B. Compose `--profile app` | C. kind + Helm |
|---|---|---|---|
| Services run as | Go binaries in `bin/`, built by `make run-*` | Containers `payments/<svc>` | Pods, 2 replicas each (wallet autoscales 2–4) |
| Infrastructure | `docker compose up -d` | Same Compose file | [`deploy/kind/infra.yaml`](../../deploy/kind/infra.yaml) |
| Migrations | `make migrate-up` or `./bin/<svc> -migrate` | `<svc>-migrate` one-shot containers | `migrate` initContainer per pod |
| DB role at runtime | superuser `payments` (Makefile default) | `<svc>_app` | `<svc>_app` |
| Secrets | `secrets/` files on disk | Compose `secrets:` under `/run/secrets` | Kubernetes Secrets mounted under `/run/secrets` |
| Prometheus scraping | Works (`host.docker.internal`) | Works (ports published to host) | Not set up (no ServiceMonitor) |
| Best for | Debugging one service | Demos, load tests, chaos, CI | Rehearsing production behaviour |

```mermaid
flowchart TB
    subgraph A["A. Host processes"]
        HA["bin/gateway, bin/wallet, ..., on localhost"] --> IA["Compose infra containers"]
    end
    subgraph B["B. Compose app profile"]
        HB["service containers, read_only, cap_drop ALL"] --> IB["infra containers, same network"]
    end
    subgraph C["C. kind cluster"]
        HC["Deployments from Helm chart"] --> IC["infra.yaml, StatefulSets and Deployments"]
    end
```

---

## A. Host processes + Compose infrastructure

Use this when you are changing one service and want fast rebuilds and a debugger. The [Makefile](../../Makefile) builds each binary with `-ldflags "-X main.version=$(git describe --always --dirty)"` and sets `OTEL_EXPORTER_OTLP_ENDPOINT=http://localhost:4318` for every `run-*` target.

```bash
make keys certs                    # once: signing keys and mTLS certificates
docker compose up -d               # postgres, redis, nats, mailpit, jaeger, prometheus, grafana

# migrations: each service's owner role owns its schema
for s in wallet auth transfer notification webhook; do
  make migrate-up SERVICE=$s DB_URL="postgres://${s}_owner:${s}_owner@localhost:5432/$s?sslmode=disable"
done

# one terminal each
make run-wallet
make run-auth
make run-transfer
make run-notification
make run-webhook
make run-gateway
```

`make migrate-up` requires the [`migrate` CLI](https://github.com/golang-migrate/migrate). If you don't have it, use the binary itself: `make run-wallet ARGS=-migrate`. Note that the `run-*` targets connect as the superuser `payments`, so migrations created that way are owned by `payments`, not by `wallet_owner`, and the default privileges for `wallet_app` will not apply. Prefer the owner DSN shown above.

| Target | Binary | Database URL it uses | Key file |
|---|---|---|---|
| `make run-wallet` | `bin/wallet` | `$(DB_URL)` = `postgres://payments:payments@localhost:5432/wallet` | `secrets/auth_ed25519.pub.pem` |
| `make run-auth` | `bin/auth` | `.../auth` as `payments` | `secrets/auth_ed25519.pem` |
| `make run-transfer` | `bin/transfer` | `.../transfer` as `payments` | public key |
| `make run-notification` | `bin/notification` | `.../notification` as `payments` | – (mTLS to auth) |
| `make run-webhook` | `bin/webhook` | `.../webhook` as `payments` | public key |
| `make run-gateway` | `bin/gateway` | – | public key |

Prometheus ([`deploy/prometheus/prometheus.yml`](../../deploy/prometheus/prometheus.yml)) scrapes `host.docker.internal:{9080,8081,8082,8083,8084,8085}`, which is exactly where these processes listen.

---

## B. Full stack with Docker Compose

```bash
make keys certs
docker compose --profile app up -d --build --wait     # everything, healthy
docker compose --profile app ps
docker compose --profile app logs -f transfer
docker compose --profile app down                     # keep data
docker compose --profile app down -v                  # wipe Postgres volume (re-runs init scripts)
```

Plain `docker compose up` starts **only the infrastructure**, because the services live in the `app` profile.

### Hardening applied to every service container

The `x-service` anchor in [`docker-compose.yml`](../../docker-compose.yml):

| Setting | Value | Why |
|---|---|---|
| `profiles` | `[app]` | Infra-only by default |
| `restart` | `unless-stopped` | Survive crashes |
| `read_only` | `true` | The binaries write nothing to disk |
| `cap_drop` | `[ALL]` | No Linux capabilities needed |
| `security_opt` | `no-new-privileges:true` | No setuid escalation |

The `x-env` anchor adds `APP_ENV=development`, `LOG_FORMAT=json` and `OTEL_EXPORTER_OTLP_ENDPOINT=http://jaeger:4318`.

### Migrations as one-shot containers

Each stateful service has a sibling `<svc>-migrate` container (anchor `x-migrate`). It runs the **same image** with `command: ["-migrate"]`, connects as the **owner** role (`wallet_owner`, …), waits for Postgres to be healthy, and exits. The service itself starts only after `service_completed_successfully` and connects as the `_app` role, which can read and write data but cannot change the schema.

### Start-up dependency graph

```mermaid
flowchart TD
    PG["postgres, healthy: pg_isready over TCP"]
    NATS["nats, healthy: /healthz?js-enabled-only=true"]
    RD["redis"]
    MP["mailpit"]
    WM["wallet-migrate"] --> W["wallet"]
    AM["auth-migrate"] --> A["auth"]
    TM["transfer-migrate"] --> T["transfer"]
    NM["notification-migrate"] --> N["notification"]
    HM["webhook-migrate"] --> H["webhook"]
    PG --> WM
    PG --> AM
    PG --> TM
    PG --> NM
    PG --> HM
    NATS --> W
    NATS --> T
    W -->|"healthy"| N
    T -->|"healthy"| N
    T -->|"healthy"| H
    G["gateway, no depends_on"]
    RD -.->|"used, not awaited"| G
    RD -.-> W
    RD -.-> T
    MP -.-> N
```

Notification and webhook wait for the services that **create** the streams they consume (`WALLET` and `TRANSFER`). Even without that ordering, `natsx.WaitForStream` would block until the stream exists. The gateway has no `depends_on`: its readiness checks nothing upstream, so one service being down never takes the gateway out.

### Secrets in Compose

Secrets are mounted as files under `/run/secrets/` and never copied into an image:

| Compose secret | Source file | Used by |
|---|---|---|
| `auth_private_key` | `secrets/auth_ed25519.pem` | auth |
| `auth_public_key` | `secrets/auth_ed25519.pub.pem` | gateway, wallet, transfer, webhook |
| `<svc>_tls` | `secrets/tls/<svc>` (directory) | gateway, wallet, auth, transfer, notification |

### Health checks

The image contains no shell and no curl, so the Dockerfile `HEALTHCHECK` runs the binary itself: `/service -healthcheck`. That flag performs `GET /readyz` on 127.0.0.1. It runs every second during the 30s start period, then every 10s.

### Published ports

`8080, 9080, 9088` gateway · `8081, 9081, 9091` wallet · `8082` auth · `8083, 9083` transfer · `8084` notification · `8085` webhook · `5432` postgres · `6379` redis · `4222, 8222` nats · `1025, 8025` mailpit · `4317, 4318, 16686` jaeger · `9090` prometheus · `3000` grafana · `8474` toxiproxy (chaos profile).

Auth's internal port 9082 is **not published** in Compose. Only the notification container reaches it, on the Compose network.

### Profiles for testing

| Command | Effect |
|---|---|
| `make loadtest-up` | `GATEWAY_IP_LIMIT=1000 TRANSFER_RISK_MAX_COUNT=1000 docker compose --profile app up -d --build --wait` |
| `make chaos-up` | The same, plus the `chaos` profile (Toxiproxy), with the gateway → transfer and transfer → wallet hops routed through Toxiproxy |

```mermaid
flowchart LR
    GW["gateway"] -->|"GATEWAY_TRANSFER_URL, toxiproxy:18083"| TP1["toxiproxy, proxy transfer"]
    TP1 --> TR["transfer:8083"]
    TR -->|"TRANSFER_WALLET_ADDR, toxiproxy:19081"| TP2["toxiproxy, proxy wallet"]
    TP2 --> WG["wallet:9081 gRPC mTLS"]
    API["Toxiproxy API :8474"] -.->|"add or remove toxics"| TP1
    API -.-> TP2
```

TLS passes through Toxiproxy untouched, because it is a TCP proxy. The transfer service still verifies the wallet's certificate name `wallet`.

---

## C. Kubernetes with kind and Helm

### Cluster topology

[`deploy/kind/cluster.yaml`](../../deploy/kind/cluster.yaml) creates a cluster named `payments` with one control-plane node and two workers. The gateway's NodePort `30080` is mapped to `127.0.0.1:8080` on your machine.

```mermaid
flowchart TB
    U["You: http://localhost:8080"] --> CP
    subgraph K["kind cluster: payments"]
        CP["control-plane node, hostPort 8080 to containerPort 30080"]
        subgraph W1["worker 1"]
            g1["gateway"]
            w1["wallet"]
            a1["auth"]
            t1["transfer"]
            n1["notification"]
            h1["webhook"]
        end
        subgraph W2["worker 2"]
            g2["gateway"]
            w2["wallet"]
            a2["auth"]
            t2["transfer"]
            n2["notification"]
            h2["webhook"]
        end
        subgraph INF["infra.yaml"]
            pg["postgres StatefulSet, 2Gi PVC"]
            nt["nats StatefulSet, JetStream 1Gi PVC"]
            rd["redis"]
            ml["mailpit"]
        end
        CP -->|"Service gateway-public, NodePort 30080"| g1
        CP --> g2
    end
```

`topologySpreadConstraints` (`maxSkew: 1` across `kubernetes.io/hostname`, `ScheduleAnyway`) spreads each service's replicas across both workers whenever there is room.

### Infrastructure manifest ([`deploy/kind/infra.yaml`](../../deploy/kind/infra.yaml))

| Object | Kind | Notes |
|---|---|---|
| `postgres` | StatefulSet + Service | `postgres:17-alpine`, `max_connections=200` (room for every pool plus surge pods), `pg_stat_statements` preloaded, password from Secret `postgres`, init scripts from ConfigMap **`postgres-init`**, 2Gi PVC, `pg_isready` readiness |
| `redis` | Deployment + Service | `redis:8-alpine`, no persistence |
| `nats` | StatefulSet + Service | `nats:2.11-alpine -js -sd /data -m 8222`, 1Gi PVC, readiness `/healthz?js-enabled-only=true` |
| `mailpit` | Deployment + Service | SMTP 1025, web 8025 |
| `infra` | NetworkPolicy | Ingress to postgres, redis and nats **only** from pods labelled `app.kubernetes.io/part-of: payments` |

> **Gap:** `infra.yaml` mounts a ConfigMap named `postgres-init`, but no Makefile target creates it. Create it yourself from `deploy/postgres` (step 3 below). Without it the Postgres pod cannot start.
>
> **Note:** NetworkPolicy is only enforced if the cluster's CNI supports it. kind's default CNI (kindnet) does not enforce NetworkPolicy.

### Step by step

```bash
# 0. Tools: kind, kubectl, helm, docker, openssl, go
# 1. The cluster
kind create cluster --config deploy/kind/cluster.yaml

# 2. Keys and certificates on disk
make keys certs

# 3. Postgres init scripts (roles, databases, extensions) as a ConfigMap
kubectl create configmap postgres-init --from-file=deploy/postgres \
  --dry-run=client -o yaml | kubectl apply -f -

# 4. Secrets: postgres password, auth keys, per-service TLS and DB URLs
make k8s-secrets

# 5. Infrastructure
kubectl apply -f deploy/kind/infra.yaml
for r in statefulset/postgres statefulset/nats deployment/redis deployment/mailpit; do
  kubectl rollout status "$r" --timeout=3m
done

# 6. Images, tagged with git describe, loaded straight into the kind nodes
make images

# 7. The chart (install or upgrade), waits up to 5 minutes for readiness
make deploy

# 8. Try it
curl -s localhost:8080/v1/auth/register -d '{"email":"a@example.com","password":"correct horse battery staple"}'
```

`make k8s-secrets` creates or updates these Secrets (create, then apply, so it is idempotent):

| Secret | Keys | Consumed as |
|---|---|---|
| `postgres` | `password=payments` | Postgres superuser password |
| `auth-private-key` | `private.pem` | auth: `/run/secrets/auth/private.pem` |
| `auth-public-key` | `public.pem` | gateway, wallet, transfer, webhook |
| `<svc>-tls` for gateway, wallet, auth, transfer, notification | `ca.pem`, `cert.pem`, `key.pem` | `/run/secrets/tls` |
| `<svc>-db` for wallet, auth, transfer, notification, webhook | `url` (`<svc>_app`), `owner-url` (`<svc>_owner`) | `<SVC>_DATABASE_URL` in the container and the init container |

### What the chart renders

For each entry in `services:` of [`values.yaml`](../../deploy/helm/payments/values.yaml):

```mermaid
flowchart LR
    V["values.yaml, services.NAME"] --> CM["ConfigMap NAME, env"]
    V --> D["Deployment NAME"]
    V --> S["Service NAME, every named port"]
    V -->|"if ports.grpc"| HS["Service NAME-grpc, clusterIP None"]
    V -->|"if public"| PS["Service NAME-public, LoadBalancer or NodePort"]
    V -->|"if autoscaling"| HPA["HorizontalPodAutoscaler"]
    V --> PDB["PodDisruptionBudget, maxUnavailable 1"]
    D --> IC["initContainer migrate, if database"]
    D --> C["container NAME"]
```

| Service | Replicas | Ports | Probe port | DB Secret | Mounted files | CPU req | Mem req / limit | Extra |
|---|---|---|---|---|---|---|---|---|
| gateway | 2 | http 8080, metrics 9080, internal 9088 | `metrics` | – | tls, auth (public) | 25m | 32Mi / 256Mi | `gateway-public` LoadBalancer (NodePort 30080 on kind) |
| wallet | HPA 2–4 @ 70 % CPU | http 8081, grpc 9081, internal 9091 | http | `wallet-db` | tls, auth (public) | 50m | 32Mi / 256Mi | headless `wallet-grpc` |
| auth | 2 | http 8082, internal 9082 | http | `auth-db` | tls, auth (private) | 50m | 128Mi / 256Mi | argon2 needs 64 MiB per hash |
| transfer | 2 | http 8083, internal 9083 | http | `transfer-db` | tls, auth (public) | 50m | 32Mi / 256Mi | |
| notification | 2 | http 8084 | http | `notification-db` | tls | 25m | 32Mi / 256Mi | |
| webhook | 2 | http 8085 | http | `webhook-db` | auth (public) | 25m | 32Mi / 256Mi | |

**Why a headless gRPC Service?** gRPC keeps long-lived HTTP/2 connections, so a ClusterIP would pin each client to one wallet pod. `wallet-grpc` has `clusterIP: None`, so DNS returns every ready pod. The client uses `dns:///wallet-grpc:9081` with `round_robin`, and the server's `MaxConnectionAge: 30s` (grace 10s) makes clients re-resolve and find new pods.

### Pod spec details ([`deployment.yaml`](../../deploy/helm/payments/templates/deployment.yaml))

| Feature | Setting |
|---|---|
| Rolling update | `maxSurge: 1, maxUnavailable: 0`: a new pod must be ready before an old one goes |
| Config rollouts | Annotation `checksum/env` = sha256 of the rendered env, so a ConfigMap change restarts pods |
| Migrations | initContainer `migrate`, same image, `args: [-migrate]`, `<SVC>_DATABASE_URL` from `owner-url` |
| Startup probe | `GET /healthz`, every 2s, 30 failures (60s) allowed |
| Liveness probe | `GET /healthz` every 10s: process only, never dependencies |
| Readiness probe | `GET /readyz` every 5s: dependencies (Postgres, and NATS where it is the work source) |
| Termination | `terminationGracePeriodSeconds: 30` = drain 5s + shutdown 10s, with headroom |
| Pod security | `runAsNonRoot`, uid/gid/fsGroup 65532, `seccompProfile: RuntimeDefault`, `automountServiceAccountToken: false` |
| Container security | `allowPrivilegeEscalation: false`, `readOnlyRootFilesystem: true`, `capabilities.drop: [ALL]` |
| Secret files | `defaultMode: 0440` |
| Memory | `GOMEMLIMIT` from `limits.memory` |
| Images | `<repository>/<name>:<tag>`. `image.tag` is **required** (`required "set image.tag"`) and there is no `latest` |

---

## The container image

[`Dockerfile`](../../Dockerfile): one file for all services, selected with `--build-arg SERVICE=<name>`.

```mermaid
flowchart LR
    subgraph S1["Stage 1: golang:1.26.11-alpine"]
        A["COPY go.mod go.sum"] --> B["go mod download, cache mount"]
        B --> C["COPY . ."]
        C --> D["CGO_ENABLED=0 go build, -trimpath -s -w, -X main.version=VERSION, ./cmd/SERVICE"]
    end
    subgraph S2["Stage 2: distroless/static-debian12:nonroot"]
        E["/service"] --> F["USER nonroot, ENTRYPOINT /service, HEALTHCHECK /service -healthcheck"]
    end
    D --> E
```

| Property | Detail |
|---|---|
| Layer caching | Modules are downloaded in their own layer. BuildKit cache mounts cover `/go/pkg/mod` and `/root/.cache/go-build`. |
| Binary | Static, no cgo, `-trimpath` (no local paths), stripped (`-s -w`), version-stamped |
| Runtime image | Distroless static: CA certs, tzdata, user `nonroot`. No shell, no package manager. |
| Build context | [`.dockerignore`](../../.dockerignore) is an allowlist: only `go.mod`, `go.sum`, `cmd/`, `db/`, `gen/`, `internal/`. `*_test.go` and `testdata/` are excluded. |
| Migrations | Embedded with `//go:embed */migrations/*.sql` ([`db/migrations.go`](../../db/migrations.go)), so an image always carries exactly its schema. |

```bash
docker build --build-arg SERVICE=wallet --build-arg VERSION=$(git describe --always --dirty) -t payments/wallet:dev .
```

The Dockerfile's header comment says "all five services", but there are **six** (the webhook service was added later). The build itself works for all six.

---

## CI/CD pipeline

[`.github/workflows/ci.yml`](../../.github/workflows/ci.yml) runs on every pull request, every push to `main`, and daily at 06:00 UTC.

```mermaid
flowchart LR
    T1["pull_request"] --> L
    T2["push to main"] --> L
    T3["schedule 06:00 UTC"] --> L
    T1 --> UT
    T2 --> UT
    T3 --> UT
    T1 --> IT
    T2 --> IT
    T3 --> IT
    L["lint, go vet, staticcheck, go mod verify, govulncheck, buf lint + breaking"]
    UT["test, make test"]
    IT["integration, make test-race, 15 min"]
    L --> IMG
    UT --> IMG
    IT --> IMG
    UT --> LT
    IMG["images: matrix of 6, buildx, GHA cache, push to GHCR on main only, skipped on schedule"]
    LT["loadtest, make keys certs, compose app profile, make loadtest k6, 20 min"]
```

| Job | Needs | Steps | Fails when |
|---|---|---|---|
| `lint` | – | checkout → setup-go (version from `go.mod`) → `go vet ./...` → `go tool staticcheck ./...` (config [`staticcheck.conf`](../../staticcheck.conf), S1016 disabled) → `go mod verify` → `go tool govulncheck ./...` → `buf-action` lint + breaking-change check against the base branch (no push) | vet/staticcheck findings, tampered modules, a known vulnerability in called code, proto lint or a breaking API change |
| `test` | – | `make test` (`go test -short -count=1 ./...`) | a unit test fails |
| `integration` | – | `make test-race` (`go test -race -count=1 -p 4 ./...`, Testcontainers on the runner's Docker) | an integration test or data race |
| `images` | lint, test, integration | buildx; GHCR login on `main`; repository name lowercased; build each service with `VERSION=${{ github.sha }}`; tag `ghcr.io/<owner>/<repo>/<svc>:<sha>`; push on `main`; GHA layer cache per service | build failure |
| `loadtest` | test | `make keys certs && chmod -R a+rX secrets`; `docker compose --profile app up -d --build --wait` with `GATEWAY_IP_LIMIT=1000` and `TRANSFER_RISK_MAX_COUNT=1000`; `make loadtest`; on failure, dump `docker compose --profile app logs` | k6 thresholds: transfer error rate ≥ 1 %, p95 ≥ 200 ms, p99 ≥ 500 ms, checks < 99 % |

Supply-chain controls in the workflow:

- Every action is pinned to a **commit SHA**, with the version in a comment.
- `permissions: contents: read` by default. Only `images` gets `packages: write`.
- `concurrency` cancels superseded PR runs but never cancels runs on `main`.
- The daily schedule re-runs `govulncheck` against unchanged code.
- Go tools (`staticcheck`, `govulncheck`) are pinned as `tool` directives in [`go.mod`](../../go.mod).

There is **no automated deploy job**. Images are published to GHCR, and deploying them (for example `helm upgrade --set image.tag=<sha>`) is a manual step.

---

## Image tagging and versioning

| Where | Tag | Version stamped in binary |
|---|---|---|
| Local `make images` | `payments/<svc>:$(git describe --always --dirty)` | same |
| Compose | `payments/<svc>` (latest local build) | `${VERSION:-dev}` |
| CI | `ghcr.io/<owner>/<repo>/<svc>:<commit sha>` | commit sha |
| Helm | `image.tag` is **required**. The chart refuses to render without it. | – |

The rule is **never `latest`**: a tag says exactly what is inside. Every log line carries `version`, and every trace resource carries `service.version`.

---

## Start-up, shutdown and zero-downtime rollouts

```mermaid
sequenceDiagram
    participant K as Kubernetes
    participant P as Pod
    participant LB as Endpoints and kube-proxy
    K->>P: SIGTERM
    P->>P: health.Drain: readyz returns 503 draining
    P->>P: wallet: gRPC health server Shutdown
    LB-->>P: readiness fails, removed from endpoints
    Note over P: DRAIN_DELAY 5s
    P->>P: http.Server.Shutdown and grpc GracefulStop, 10s deadline
    P->>P: stop background loops in order
    Note over P: transfer: orchestrator, then outbox relay, wallet: relay and leader jobs, notification and webhook: consumers drain, worker stops
    P->>P: close NATS, Postgres pools, Redis
    P->>P: flush trace batch
    P-->>K: exit 0
```

Key properties:

- **Liveness never checks dependencies**, so a database outage does not cause a restart storm.
- **The gateway's readiness checks nothing upstream**, so one service being down cannot take every gateway out.
- **Background workers have their own contexts.** The outbox relay keeps publishing while HTTP drains. A saga step that has started finishes (`context.WithoutCancel`). A claimed webhook batch is sent and recorded.
- **Leader-elected jobs stop first**, then the advisory-lock session closes, so another replica takes over while this one drains.
- **The rolling update** (`maxSurge 1 / maxUnavailable 0`) together with the **PDB** (`maxUnavailable 1`) keeps capacity during upgrades and node drains.

---

## Production readiness checklist and known gaps

| # | Item | Status in this repo | What to do |
|---|---|---|---|
| 1 | **FX rate provider** | Only `fx.DevRates`, which errors when `APP_ENV=production`. **Wallet and transfer refuse to start in production.** | Implement `fx.Provider` (bank or market feed) and wire it in `cmd/wallet/main.go` and `cmd/transfer/main.go`. |
| 2 | Postgres | Single StatefulSet / container, dev passwords | Managed Postgres with HA, backups, PITR. Raise `max_connections` or add PgBouncer. Credentials from a secret manager. |
| 3 | NATS | 1 replica, streams `Replicas: 1` | 3-node JetStream cluster. Set `WALLET_NATS_REPLICAS=3` and `TRANSFER_NATS_REPLICAS=3`. |
| 4 | Redis | Single instance, no persistence | Managed Redis. Losing it only disables caching and rate limits, and sends transfers to review. |
| 5 | SMTP | Mailpit catches everything | A real email provider behind the `Sender` interface. |
| 6 | Secrets | Files from `make keys`/`make certs`, dev DB passwords in `00-roles.sql` and the Makefile | External secret manager; rotate DB passwords. |
| 7 | mTLS CA | `devca`: in-memory CA, 7-day certificates | Real PKI (cert-manager, Vault, SPIRE) with automatic rotation. Services read certs only at start-up, so rotation needs a restart. |
| 8 | JWT key rotation | Verifiers accept exactly one key (`kid` must match) | Support a key set so old and new keys overlap during rotation. See the [runbook](runbook.md#signing-key-rotation). |
| 9 | Edge TLS | Gateway serves plain HTTP. HSTS assumes a TLS load balancer in front. | Terminate TLS at the LB or ingress. |
| 10 | Internal plain-HTTP hops | gateway → auth/transfer/webhook/wallet-REST use plain HTTP. Only gRPC to the wallet and the `/internal` routes use mTLS. Webhook has no mTLS. | Add mTLS or a service mesh on the remaining hops if the network is not trusted. |
| 11 | Monitoring in Kubernetes | Prometheus config targets `host.docker.internal` only. No ServiceMonitor or alert rules in the repo. | Add scrape configs and the [suggested alerts](observability.md#suggested-alerting-rules). |
| 12 | NetworkPolicy | Only for infra; kind does not enforce it | Use a policy-enforcing CNI and add per-service policies. |
| 13 | Data growth | `outbox` rows are marked published but never deleted. `transfer_steps`, `risk_decisions` and `audit_log` are append-only. | Add archival or partitioning jobs. |
| 14 | Deploy automation | CI builds and pushes images, but does not deploy | Add a CD step or GitOps. |
| 15 | Docs nit | Dockerfile comment says "five services" | There are six. |

Related: [configuration.md](configuration.md) · [observability.md](observability.md) · [runbook.md](runbook.md) · [architecture overview](../architecture/overview.md)
