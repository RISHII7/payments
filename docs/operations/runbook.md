# Operations Runbook

This is the on-call guide for Payments. It maps each service and its dependencies, explains what "healthy" means, and gives a playbook for every alert or symptom you are likely to see: symptom, impact, a decision tree, diagnosis commands to copy, and the fix. Commands assume the Docker Compose deployment from [deployment.md](deployment.md), with the repository root as the working directory. For Kubernetes, replace `docker compose exec -T postgres psql -U payments` with `kubectl exec -i statefulset/postgres -- psql -U payments`.

## Contents

- [Service map and blast radius](#service-map-and-blast-radius)
- [Health checks](#health-checks)
- [Handy aliases](#handy-aliases)
- Playbooks
  - [Reconciliation discrepancies](#reconciliation-discrepancies)
  - [Outbox lag growing](#outbox-lag-growing)
  - [Dead letters](#dead-letters)
  - [Transfers stuck in a saga state](#transfers-stuck-in-a-saga-state)
  - [Transfers piling up in review](#transfers-piling-up-in-review)
  - [Granting or revoking the reviewer role](#granting-or-revoking-the-reviewer-role)
  - [Webhook deliveries failing](#webhook-deliveries-failing)
  - [Rate-limit complaints (429)](#rate-limit-complaints-429)
  - [5xx spike](#5xx-spike)
  - [Database pool waits and slow queries](#database-pool-waits-and-slow-queries)
  - [Redis down](#redis-down)
  - [NATS down](#nats-down)
  - [Postgres down or restarting](#postgres-down-or-restarting)
  - [Leader election problems](#leader-election-problems)
  - [Certificate expiry](#certificate-expiry)
  - [Signing key rotation](#signing-key-rotation)
  - [Suspected refresh-token theft](#suspected-refresh-token-theft)
  - [Month-end report load](#month-end-report-load)
  - [Performance regression checks](#performance-regression-checks)
- [Routine maintenance](#routine-maintenance)
- [Reading the audit log](#reading-the-audit-log)

---

## Service map and blast radius

```mermaid
flowchart LR
    C["Clients"] --> GW["gateway"]
    GW -->|"HTTP"| AU["auth"]
    GW -->|"gRPC mTLS"| WA["wallet"]
    GW -->|"HTTP: statements, fx"| WA
    GW -->|"HTTP"| TR["transfer"]
    GW -->|"HTTP"| WH["webhook"]
    TR -->|"gRPC mTLS HoldService"| WA
    NO["notification"] -->|"HTTPS mTLS users"| AU
    WA --> PGW[("wallet DB")]
    AU --> PGA[("auth DB")]
    TR --> PGT[("transfer DB")]
    NO --> PGN[("notification DB")]
    WH --> PGH[("webhook DB")]
    GW --> RD[("Redis")]
    WA --> RD
    TR --> RD
    WA -->|"outbox relay"| NA[("NATS JetStream")]
    TR -->|"outbox relay"| NA
    NA -->|"WALLET, TRANSFER"| NO
    NA -->|"TRANSFER"| WH
    NO --> SM["SMTP"]
    WH --> EXT["Merchant endpoints"]
```

| Dependency down | Gateway | Wallet | Auth | Transfer | Notification | Webhook |
|---|---|---|---|---|---|---|
| **Postgres** | up (502s on routes) | not ready | not ready | not ready, sagas stop | not ready | not ready |
| **Redis** | **no rate limits** (fails open) | idempotency via Postgres only | – | **every new transfer goes to review** (`velocity_unknown`) | – | – |
| **NATS** | – | ready; events wait in outbox; **cannot start** | – | ready; events wait in outbox; **cannot start** | not ready, no emails | not ready, no new deliveries |
| **wallet** | 502/504 on wallet routes | – | – | saga steps retry with backoff | – | – |
| **auth** | login/register 502; tokens still verify (public key) | – | – | – | lookups fail, retried, then dead-lettered | – |
| **transfer** | 502 on transfers | – | – | – | – | – |
| **SMTP** | – | – | – | – | retried, then dead-lettered | – |

Access tokens are verified with the **public key only**, so all authenticated traffic keeps working while auth is down, until tokens expire (15 minutes by default).

---

## Health checks

| Endpoint | Meaning | Checks |
|---|---|---|
| `GET /healthz` | Liveness: the process is up | nothing else, by design |
| `GET /readyz` | Readiness: can do its job now | wallet, auth, transfer: `postgres`. Notification, webhook: `postgres` + `nats`. Gateway: nothing. Returns `503 {"status":"draining"}` during shutdown. |

```bash
for p in 9080 8081 8082 8083 8084 8085; do
  printf '%s ' $p; curl -s localhost:$p/readyz; done
# 503 example: {"failed":["nats"],"status":"unavailable"}

docker compose --profile app ps          # container health (from /service -healthcheck)
curl -s localhost:8222/healthz?js-enabled-only=true
curl -s 'localhost:8222/jsz?streams=true' | jq '.account_details[0].stream_detail[] | {name, state}'
```

---

## Handy aliases

```bash
alias psqlw='docker compose exec -T postgres psql -U payments -d wallet'
alias psqlt='docker compose exec -T postgres psql -U payments -d transfer'
alias psqla='docker compose exec -T postgres psql -U payments -d auth'
alias psqln='docker compose exec -T postgres psql -U payments -d notification'
alias psqlh='docker compose exec -T postgres psql -U payments -d webhook'
export OPS="--cacert secrets/tls/ops/ca.pem --cert secrets/tls/ops/cert.pem --key secrets/tls/ops/key.pem"
```

---

## Reconciliation discrepancies

**Alert:** `reconciliation_discrepancies > 0`, a `ledger discrepancy` ERROR log, or the Grafana "Discrepancies" panel is not 0.
**Impact:** potentially money created, lost, or misattributed. **Highest severity.**

The wallet's leader runs five checks in one read-only REPEATABLE READ snapshot ([`reconcile.go`](../../internal/wallet/reconcile.go)): every 24h at 02:00 UTC by default, and every 15s in Compose.

| Check | Means | Likely cause |
|---|---|---|
| `trial_balance` | Sum of debits ≠ credits in a currency across all entries | Rows changed behind the triggers (manual SQL with triggers disabled) |
| `unbalanced_transaction` | One transaction (`ref`) doesn't balance in a currency | Same; `ref` names the transaction |
| `overdrawn_wallet` | A customer wallet below zero (`ref` = account) | Bug in locking, or manual change |
| `holds_account` | The `holds` system account ≠ sum of open holds | Hold row and ledger out of sync |
| `outbox_lag` | Oldest unpublished event > 300s | Not a ledger problem: see [outbox lag](#outbox-lag-growing) |

```mermaid
flowchart TD
    A["Discrepancies above 0"] --> B["make reconciliation"]
    B --> C{"check name"}
    C -->|"outbox_lag"| D["Go to Outbox lag playbook"]
    C -->|"ledger checks"| E["Freeze manual DB access, preserve evidence"]
    E --> F["Inspect ref: transaction or account"]
    F --> G["Who changed it? audit, pg logs, roles that can bypass triggers"]
    G --> H["Correct with a NEW balancing transaction, never UPDATE or DELETE entries"]
    H --> I["Wait for next run, discrepancies back to 0"]
```

```bash
make reconciliation        # discrepancies of the last successful run

psqlw -c "SELECT id, slot, status, summary->'checks' AS checks,
          jsonb_array_length(summary->'discrepancies') AS found, finished_at
          FROM job_runs WHERE job='reconcile' ORDER BY id DESC LIMIT 5"

# Inspect a transaction named in ref
psqlw -c "SELECT e.id, a.kind, a.name, e.direction, e.amount, e.currency, e.created_at
          FROM entries e JOIN accounts a ON a.id=e.account_id
          WHERE e.transaction_id='<ref>' ORDER BY e.id"

# Inspect an account named in ref
psqlw -c "SELECT * FROM account_balances WHERE account_id='<ref>'"
```

**Fix rules:**

- The ledger is append-only. Triggers reject `UPDATE`/`DELETE` on `transactions` and `entries`, and `wallet_app` has no `UPDATE`/`DELETE` grant. Corrections are **new, balanced transactions**, posted by a human with an owner/superuser role, in one SQL transaction (the deferred trigger checks balance at `COMMIT`).
- No admin API for adjustments exists. Write the correction as SQL, have it reviewed, and run it:

```sql
BEGIN;
INSERT INTO transactions (id, description) VALUES (gen_random_uuid(), 'adjustment: <ticket>') RETURNING id;
-- use the returned id:
INSERT INTO entries (transaction_id, account_id, direction, amount, currency) VALUES
  ('<tx>', '<account to debit>',  'debit',  <amount>, 'USD'),
  ('<tx>', '<account to credit>', 'credit', <amount>, 'USD');
COMMIT;  -- refused if not balanced per currency
```

---

## Outbox lag growing

**Alert:** `outbox_lag_seconds > 60` for 5 min, or `outbox_pending_events` climbing.
**Impact:** money moves correctly, but events are late: no emails, no webhooks, and notification/webhook stop seeing new transfers. Nothing is lost. Events wait in Postgres.

```mermaid
flowchart TD
    A["Outbox lag rising"] --> B{"NATS healthy?, curl :8222/healthz"}
    B -->|"no"| C["Go to NATS down"]
    B -->|"yes"| D{"relay logging, publish failed?"}
    D -->|"yes, same event every time"| E["Poison event: relay stops at first failure, to keep order. Inspect oldest row"]
    D -->|"yes, varied errors"| F["Stream config or limits, check jsz, MaxBytes"]
    D -->|"no logs at all"| G{"service running?"}
    G -->|"no"| H["Restart wallet or transfer"]
    G -->|"yes"| I["Check DB pool and locks, pg_stat_activity"]
```

```bash
psqlw -c "SELECT seq, subject, created_at FROM outbox WHERE published_at IS NULL ORDER BY seq LIMIT 10"
psqlt -c "SELECT seq, subject, created_at FROM outbox WHERE published_at IS NULL ORDER BY seq LIMIT 10"
docker compose --profile app logs --since 15m wallet transfer | grep -i 'outbox relay'
curl -s 'localhost:8222/jsz?streams=true' | jq '.account_details[0].stream_detail[] | {name, msgs: .state.messages, bytes: .state.bytes}'
```

**How the relay behaves:** it wakes on `LISTEN outbox` (the trigger sends `pg_notify` at commit) or polls with backoff from 50ms up to 5s. It publishes in `seq` order with `Nats-Msg-Id` = event ID (JetStream dedups within 10 minutes) and stops at the first failure to keep order. Once the cause is fixed, it catches up by itself. No manual replay is needed.

---

## Dead letters

**Alert:** `increase(notification_dead_letters_total) > 0`.
**Impact:** some users didn't get an email. Money is unaffected.

A message becomes a dead letter on a **permanent** error, or after **5 deliveries** (`MaxDeliver`):

| Error | Permanent? |
|---|---|
| Event doesn't decode, or has no ID | yes |
| User not found in auth (`404`) | yes |
| SMTP reply ≥ 500 (e.g. no such mailbox) | yes |
| Auth unreachable, SMTP down, timeout | no: retried with backoff 1s→2s→4s→8s (cap 1m), then dead-lettered on the 5th delivery |

```bash
make dead-letters    # stream, seq, deliveries, error (unreplayed only)
psqln -c "SELECT stream, seq, subject, deliveries, error, failed_at FROM dead_letters WHERE replayed_at IS NULL ORDER BY failed_at"
```

**Fix the cause first** (bring SMTP or auth back, fix the bad address), then replay. Replay runs every dead letter through the same idempotent `Notify`: the `notifications.event_id` primary key ensures nobody is emailed twice.

```bash
# Host-run services (auth listening on localhost:9082):
make replay-dead-letters

# Compose: auth's mTLS port 9082 is NOT published to the host, so run the
# replay inside the Compose network with the notification image instead:
docker compose --profile app run --rm --no-deps notification -replay-dead-letters
```

The output reports `dead letters replayed sent=<n>`. Rows that fail again stay unreplayed, with a `replay failed, keeping it` warning.

---

## Transfers stuck in a saga state

**Symptom:** a customer's transfer stays `pending`, `funds_held` or `compensating`. Grafana "Saga step retries" is non-zero.
**Impact:** money is held, out of the sender's balance and not yet with the receiver. Nothing is lost.

```mermaid
stateDiagram-v2
    [*] --> pending
    pending --> funds_held: hold ok, risk allow
    pending --> in_review: hold ok, risk review
    pending --> failed: rejected or risk deny
    in_review --> funds_held: approved
    in_review --> compensating: rejected or timed out
    funds_held --> completed: capture ok
    funds_held --> compensating: capture rejected
    compensating --> reversed: release ok
    completed --> [*]
    failed --> [*]
    reversed --> [*]
```

A failed step (as opposed to a rejected one) is retried forever with exponential backoff, from 1s doubling to a 1-minute cap with jitter. Release (`compensating`) has no rejection path and retries until it works.

```bash
# What is in flight, and how old?
psqlt -c "SELECT state, count(*), min(updated_at) AS oldest FROM transfers
          WHERE state IN ('pending','in_review','funds_held','compensating') GROUP BY state"

# The oldest stuck ones
psqlt -c "SELECT id, state, attempts, next_attempt_at, updated_at FROM transfers
          WHERE state IN ('pending','funds_held','compensating')
            AND updated_at < now() - interval '5 minutes'
          ORDER BY updated_at LIMIT 20"

# Full step history of one transfer
psqlt -c "SELECT step, outcome, left(detail,80) detail, created_at FROM transfer_steps
          WHERE transfer_id='<id>' ORDER BY id"

# The transfer that needed the most retries, step by step
docker compose exec -T postgres psql -U payments -d transfer < chaos/saga.sql

# The wallet's side: the hold has the transfer's ID
psqlw -c "SELECT id, status, amount, settled_to, settled_at FROM holds WHERE id='<id>'"
```

| `detail` in failed steps | Cause | Action |
|---|---|---|
| `connection refused`, `Unavailable`, TLS errors | wallet down, or certificates expired | Restore the wallet; see [certificates](#certificate-expiry) |
| `DeadlineExceeded` | wallet slow (3s per call) | Check wallet latency and DB pool |
| `velocity ...` (in logs) | Redis | See [Redis down](#redis-down) |
| a stale version (`transfer moved on without us`) | another orchestrator advanced it | Benign |

Never edit `transfers.state` by hand. The orchestrator uses optimistic versions and leases. Once the dependency is back, it advances everything on its own.

---

## Transfers piling up in review

**Symptom:** many `in_review` transfers; `risk_decisions_total{decision="review"}` rising.
**Impact:** senders' money is held. After `TRANSFER_REVIEW_TIMEOUT` (24h) each is rejected (`review_timed_out`) and the hold is released.

```mermaid
flowchart TD
    A["Review queue growing"] --> B["Which reasons?"]
    B --> C{"velocity_unknown?"}
    C -->|"yes"| D["Redis is down: fix Redis, see Redis down"]
    C -->|"no"| E{"large_amount, new_recipient, new_wallet, velocity_amount"}
    E --> F["Genuine reviews: staff reviewers"]
    E --> G["Thresholds too tight?, TRANSFER_RISK_* env, redeploy"]
```

```bash
psqlt -c "SELECT r, count(*) FROM risk_decisions, unnest(reasons) r
          WHERE decision='review' AND created_at > now() - interval '1 hour' GROUP BY r ORDER BY 2 DESC"

psqlt -c "SELECT t.id, t.amount, t.currency, t.created_at, d.reasons
          FROM transfers t JOIN risk_decisions d ON d.transfer_id=t.id AND d.decision='review'
          WHERE t.state='in_review' ORDER BY t.created_at"
```

### Approving or rejecting a transfer

The review API is on the transfer service's **internal mTLS port 9083**. It needs all three of:

1. the **ops** client certificate,
2. a valid access token,
3. the **reviewer** role in that token.

The gateway never routes `/internal/`. A `note` is required, and the reviewer recorded is the token's user, never a name typed in the body.

```bash
# 1. The reviewer logs in (through the gateway) and gets a token
REVIEWER=$(curl -s localhost:8080/v1/auth/login \
  -d '{"email":"dana@example.com","password":"correct horse battery staple"}' | jq -r .access_token)

# 2. Approve: the hold is captured into the receiver's wallet
curl -s $OPS --connect-to transfer:9083:localhost:9083 \
  -H "Authorization: Bearer $REVIEWER" -H 'Content-Type: application/json' \
  -d '{"note":"Called the customer: buying a car from the receiver."}' \
  https://transfer:9083/internal/transfers/<transfer-id>/approve | jq

# 3. Or reject: the hold is released back to the sender
curl -s $OPS --connect-to transfer:9083:localhost:9083 \
  -H "Authorization: Bearer $REVIEWER" -H 'Content-Type: application/json' \
  -d '{"note":"Receiver matches a fraud report."}' \
  https://transfer:9083/internal/transfers/<transfer-id>/reject | jq
```

| Response | Meaning |
|---|---|
| `200` with the transfer (`funds_held` or `compensating`) | Done. The orchestrator is woken and captures or releases. |
| `409 conflict` "transfer is not in review" | Someone else or the timeout decided first |
| `403 forbidden` "only a reviewer may do this" | Token lacks the role. Log in again after granting. |
| `401` | Missing or expired token |
| `403` "\"…\" may not call this" | Wrong client certificate |
| `422 invalid_input` (`note`) | Note missing |

Every verdict writes a `risk_decisions` row and an **audit_log** row in the same transaction.

---

## Granting or revoking the reviewer role

`auth_app` (the auth service's role) **cannot** update `users`: its UPDATE was revoked by migration 3. Roles are granted by an administrator with the superuser or owner role. A `CHECK` allows only `reviewer`, which catches typos.

```bash
psqla -c "UPDATE users SET roles = '{reviewer}' WHERE email = 'dana@example.com' RETURNING id, email, roles"
psqla -c "UPDATE users SET roles = '{}' WHERE email = 'dana@example.com'"          # revoke
psqla -c "SELECT id, email, roles FROM users WHERE roles <> '{}'"                    # who has roles
```

Roles are read when a token is issued. A grant takes effect at the user's next login or refresh. A revocation takes effect within one access-token TTL (15 minutes at most).

---

## Webhook deliveries failing

**Alert:** `webhook_attempts_total{state="failed"}` increasing, or a merchant reports missing events.

Deliveries retry on the schedule `5s, 5m, 30m, 2h, 5h, 10h, 10h` (≈ 27.6h in total, plus up to 10 % jitter), then become `failed`. Any non-2xx response, a timeout (10s), a redirect, or a connection to a forbidden address counts as a failure.

```bash
psqlh -c "SELECT state, count(*) FROM webhook_deliveries GROUP BY state"
psqlh -c "SELECT d.id, e.url, d.attempts, d.last_status, left(d.last_error,80), d.next_attempt_at
          FROM webhook_deliveries d JOIN webhook_endpoints e ON e.id=d.endpoint_id
          WHERE d.state <> 'succeeded' ORDER BY d.created_at DESC LIMIT 20"
```

The merchant can see and replay deliveries themselves:

```bash
TOKEN=...   # the merchant's access token
curl -s "localhost:8080/v1/webhooks/deliveries?endpoint=<endpoint-id>" -H "Authorization: Bearer $TOKEN" | jq
curl -s -X POST "localhost:8080/v1/webhooks/deliveries/<delivery-id>/replay" -H "Authorization: Bearer $TOKEN"
```

| `last_status` / `last_error` | Meaning | Fix |
|---|---|---|
| `0`, `dial … must not point at …` | URL resolves to a forbidden address (link-local always; loopback or private in production) | Merchant uses a public URL |
| `0`, timeout | Receiver slower than 10s | Receiver must answer at once and queue work |
| `401` from the receiver | Signature check failed on their side | Merchant uses the right `whsec_` secret and verifies the **raw** body, with clock skew ≤ 5 min |
| `3xx` | Redirects are not followed | Merchant fixes the URL |
| `5xx` | Receiver error | Theirs. Replay once fixed. |

---

## Rate-limit complaints (429)

| Bucket | Applies to | Default | Variable |
|---|---|---|---|
| per IP (`ratelimit:ip:<addr>`) | `POST /v1/auth/register`, `/login`, `/refresh` | 20/min | `GATEWAY_IP_LIMIT` |
| per user (`ratelimit:user:<id>`) | every authenticated route | 120/min | `GATEWAY_USER_LIMIT` |

The response is `429 rate_limited` with `Retry-After` (seconds) and `X-RateLimit-Limit`/`X-RateLimit-Remaining`. The token bucket refills evenly over the minute.

```bash
docker compose exec redis redis-cli --scan --pattern 'ratelimit:*' | head
docker compose exec redis redis-cli HGETALL "ratelimit:user:<user-id>"
docker compose exec redis redis-cli DEL "ratelimit:ip:<addr>"       # reset one bucket
```

> **Known limitation:** the per-IP key is taken from `r.RemoteAddr`, not from `X-Forwarded-For`. Behind a load balancer or proxy, all public traffic may share the proxy's IP and therefore one bucket. Raise `GATEWAY_IP_LIMIT` or make the gateway trust the forwarded address before putting it behind a proxy.

---

## 5xx spike

```mermaid
flowchart TD
    A["5xx rising"] --> B{"which service in Grafana?"}
    B -->|"gateway only"| C{"error code"}
    C -->|"502 upstream_unavailable"| D["upstream down or TLS failure, check readyz, certs"]
    C -->|"504 upstream_timeout"| E["upstream slow, p99 by route, DB pool waits"]
    C -->|"500 internal"| F["gateway logs: request failed, panic recovered"]
    B -->|"a backend service"| G["its logs: request failed err=..."]
    G --> H{"pattern"}
    H -->|"connection or pool"| I["Postgres playbook"]
    H -->|"panic"| J["stack in logs: bug, roll back image tag"]
```

```bash
docker compose --profile app logs --since 10m gateway | jq -c 'select(.status>=500) | {path,status,request_id,trace_id}'
docker compose --profile app logs --since 10m wallet transfer auth | jq -c 'select(.level=="ERROR")'
```

Take a `trace_id` from a log line into Jaeger to see exactly which hop failed. Clients receive the `request_id` in every error body, so ask them for it.

---

## Database pool waits and slow queries

**Alert:** `rate(db_pool_wait_seconds_total{pool="main"}[5m])` rising; latency up with no error increase.

```bash
make slow-queries
docker compose exec -T postgres psql -U payments -c \
  "SELECT datname, state, wait_event_type, wait_event, now()-query_start AS age, left(query,80)
   FROM pg_stat_activity WHERE datname IS NOT NULL AND state <> 'idle' ORDER BY age DESC LIMIT 20"
docker compose exec -T postgres psql -U payments -c "SHOW max_connections"
```

| Finding | Fix |
|---|---|
| `pool="reports"` saturated, `main` fine | Working as designed (bulkhead). Raise `WALLET_DB_REPORT_CONNS` if reports are too slow. |
| `main` saturated | Raise `<SVC>_DB_MAX_CONNS` (≤ 100). Keep the total across all replicas below Postgres `max_connections` (200 in kind). |
| Lock waits on `accounts` rows | Hot wallet. Transfers lock both accounts in ID order, so they never deadlock, but they serialise per wallet. |
| A query regressed | `EXPLAIN (ANALYZE, BUFFERS)`, see `loadtest/statement.sql` |

---

## Redis down

| Effect | Severity |
|---|---|
| Gateway rate limiting **fails open** (`rate limiter unavailable, request allowed`) | medium: no abuse protection |
| Wallet idempotency loses its fast path; Postgres still guarantees exactly once | low |
| Transfer risk screening can't read velocity, so **every new transfer goes to review** (`velocity_unknown`) | **high**: money held until reviewed or 24h timeout |

```bash
docker compose ps redis
docker compose exec redis redis-cli PING
docker compose start redis
```

Clients reconnect on their own (500 ms dial timeout, no retries). After Redis returns, new transfers are screened normally. Transfers already in review stay there: approve or reject them, or let them time out.

---

## NATS down

| Effect |
|---|
| Wallet and transfer keep serving. Events accumulate in their `outbox` tables (`outbox_lag_seconds` grows). |
| Wallet and transfer **cannot start** without NATS (the stream must exist), so avoid restarting them during the outage. |
| Notification and webhook `/readyz` fail (`nats`). No emails, no new webhook deliveries. Deliveries already in `webhook_deliveries` still go out. |
| Clients reconnect forever (`MaxReconnects(-1)`, 1s wait). Publishing fails fast rather than buffering in memory. |

```bash
docker compose ps nats
curl -s localhost:8222/healthz
docker compose start nats
```

On recovery: the relays drain the outboxes in order, and durable consumers (`notification`, `webhook`) resume from their last ack. JetStream deduplicates republished events by `Nats-Msg-Id` within 10 minutes. Beyond that window consumers still dedupe (notification by `event_id`, webhook by `(endpoint_id, event_id)`).

---

## Postgres down or restarting

- Every stateful service fails readiness. The gateway returns 502s.
- Sagas record nothing; once Postgres returns, claims resume, leases expire, and steps re-run idempotently.
- The outbox relay's `LISTEN` connection drops; it polls and reconnects every 5s.
- The wallet's leader loses its advisory-lock session. Every replica campaigns again and one takes over.
- Serialization failures and deadlocks (`40001`, `40P01`) are retried up to 5 times with jitter (`postgres.Retry`).

```bash
docker compose ps postgres
docker compose exec postgres pg_isready -U payments -h 127.0.0.1
docker compose restart postgres
```

After a restart, verify with `make reconciliation` (Compose re-runs it within 15s) and check that `outbox_lag_seconds` returns to ~0.

---

## Leader election problems

The wallet's scheduled jobs (reconciliation) run on exactly one replica: the one holding `pg_advisory_lock(hashtext('wallet-jobs'))` on a dedicated connection.

| `sum(jobs_leader)` | Meaning | Action |
|---|---|---|
| 1 | Healthy | – |
| 0 | No leader, so no reconciliation | Check wallet logs for `leader election` warnings; check that Postgres is reachable. The elector retries every 5s. |
| > 1 | Should be impossible: the lock is exclusive | Even then, `job_runs` has `UNIQUE(job, slot)`, so a slot never runs twice |

```bash
docker compose --profile app logs wallet | grep -E 'waiting to lead|leading|stepping down|leader election'
psqlw -c "SELECT pid, granted, application_name, backend_start FROM pg_locks l
          JOIN pg_stat_activity a USING (pid) WHERE l.locktype='advisory'"
```

---

## Certificate expiry

`make certs` (devca) issues certificates valid for **7 days**, from a new CA every run.

**Symptoms when they expire:** gateway 502 on wallet routes; transfer `step failed, retrying` with TLS errors; notification can't reach auth (dead letters); pprof, report and review calls fail the handshake.

```bash
openssl x509 -in secrets/tls/wallet/cert.pem -noout -enddate      # check
make certs                                                         # renew: NEW CA for everyone

# Compose: services read certificates only at start-up
docker compose --profile app up -d --force-recreate gateway wallet auth transfer notification

# Kubernetes
make k8s-secrets
kubectl rollout restart deployment gateway wallet auth transfer notification
```

Because each run creates a new CA, **every** mTLS service must restart. A mix of old and new certificates will not verify each other.

---

## Signing key rotation

Access tokens are Ed25519 JWTs with `kid` = SHA-256 prefix of the public key. Every verifier holds **exactly one** public key and rejects any other `kid`.

> **Limitation:** there is no key set, so old and new keys cannot overlap. Rotation invalidates every outstanding access token at once. Refresh tokens are opaque and stored in the database, so they survive the rotation: clients get one `401`, refresh, and continue.

```bash
mkdir -p secrets/old && mv secrets/auth_ed25519*.pem secrets/old/   # make keys refuses to overwrite
make keys
# Compose: restart auth (private key) and every verifier (public key) together
docker compose --profile app up -d --force-recreate auth gateway wallet transfer webhook
# Kubernetes
make k8s-secrets && kubectl rollout restart deployment auth gateway wallet transfer webhook
```

To rotate in an emergency because the key was compromised, do the same and also revoke all sessions:

```bash
psqla -c "UPDATE refresh_tokens SET revoked_at = now() WHERE revoked_at IS NULL"
```

That forces every user to log in again. It needs a superuser or owner role: `auth_app` has `UPDATE` on `refresh_tokens`, but use an administrator for incident actions.

---

## Suspected refresh-token theft

Auth rotates refresh tokens on every use. If an already-rotated token is presented again, it revokes the whole **family** and logs `refresh token reused, family revoked` with `user_id` and `family_id`.

```bash
docker compose --profile app logs auth | grep 'refresh token reused'
psqla -c "SELECT family_id, count(*), min(created_at), max(rotated_at), max(revoked_at)
          FROM refresh_tokens WHERE user_id='<user>' GROUP BY family_id"
# End every session of one user
psqla -c "UPDATE refresh_tokens SET revoked_at=now() WHERE user_id='<user>' AND revoked_at IS NULL"
```

Access tokens already issued keep working until they expire (≤ `AUTH_ACCESS_TOKEN_TTL`).

---

## Month-end report load

Finance pulls `GET /internal/trial-balance.csv?date=YYYY-MM-DD` from the wallet's internal port (ops certificate). Statements and trial balances run on the **reports pool** (`WALLET_DB_REPORT_CONNS`, default 2), so they cannot starve payments.

```bash
curl -s $OPS --connect-to wallet:9091:localhost:9091 \
  "https://wallet:9091/internal/trial-balance.csv?date=$(date -u +%F)"

sh loadtest/month-end.sh     # 8 concurrent pulls for 60 seconds
```

While it runs, watch `db_pool_acquired_conns{pool="reports"}` hit its max while `pool="main"` waits stay flat, and confirm that transfer p99 is unaffected.

---

## Performance regression checks

```bash
make loadtest-up      # full stack, limits raised
make loadtest         # k6: ramps to 40 transfers/s; fails on p95>=200ms, p99>=500ms, errors>=1%
make sagas            # p50/p95/p99 of the last 2 minutes' sagas, from 202 to final state
```

Details are in [testing.md](../development/testing.md#load-testing).

---

## Routine maintenance

| Data | Growth | Handled by | Action |
|---|---|---|---|
| `idempotency_keys` (wallet) | per money-moving request | `Store.Cleanup` deletes expired keys **hourly** (TTL 24h); Redis entries expire after 1h | none |
| `outbox` (wallet, transfer) | per event | Rows are marked `published_at` but **never deleted** | Add an archive job, e.g. `DELETE FROM outbox WHERE published_at < now() - interval '30 days'` (needs the owner role, or grant DELETE) |
| JetStream `WALLET`, `TRANSFER` | per event | `MaxAge` 30 days. `WALLET` also has `MaxBytes` 1 GiB, discard old. | none |
| `transfer_steps`, `risk_decisions`, `audit_log` | append-only by design | `transfer_app` cannot UPDATE or DELETE | Archive or partition by time as an administrator |
| `entries`, `transactions` | append-only ledger | immutable | Partitioning is a future concern |
| `job_runs` | one row per run (every 15s in Compose!) | – | Prune old rows as an administrator |
| `webhook_deliveries` | per event per endpoint | – | Prune old `succeeded` rows |
| `notifications`, `dead_letters` | per email | – | Keep `notifications` at least as long as JetStream retention (30 days) for dedup |
| `refresh_tokens` | per login/refresh | – | Prune rows expired long ago |
| mTLS certificates | expire every 7 days (devca) | – | `make certs` + restart (see above) |

---

## Reading the audit log

`audit_log` in the transfer database records reviewer verdicts with who, what, target, details, calling service, request ID and trace ID. `transfer_app` can **only INSERT**, not even SELECT, so read it as an administrator:

```bash
psqlt -c "SELECT at, actor, action, target, details->>'amount' AS amount, client, request_id, trace_id
          FROM audit_log ORDER BY id DESC LIMIT 20"
```

Related: [observability.md](observability.md) · [configuration.md](configuration.md) · [deployment.md](deployment.md) · [security model](../security/security-model.md) · [transfer service](../services/transfer.md)
