# Tools

Besides the six services, the repository ships four small command-line programs: `devca`, a throwaway certificate authority that issues every service's mTLS certificate; `eventlog`, a durable consumer that prints wallet events as they happen; `webhook-receiver`, a reference merchant server that verifies and de-duplicates webhooks; and `chaos`, a game day in a box that drives steady transfer traffic through the gateway while a script breaks the system, then proves against the ledger itself that no money was lost, made up or moved twice.

## Contents

- [devca: development certificate authority](#devca-development-certificate-authority)
- [eventlog: watch wallet events](#eventlog-watch-wallet-events)
- [webhook-receiver](#webhook-receiver)
- [chaos: the game day harness](#chaos-the-game-day-harness)
  - [Setup: make chaos-up and Toxiproxy](#setup-make-chaos-up-and-toxiproxy)
  - [How a run works](#how-a-run-works)
  - [The careful client](#the-careful-client)
  - [The load](#the-load)
  - [The fault script](#the-fault-script)
  - [Settling](#settling)
  - [The invariants](#the-invariants)
  - [Output and exit codes](#output-and-exit-codes)
  - [Investigating a run](#investigating-a-run)
- [Other scripts](#other-scripts)
- [Limitations](#limitations)

## devca: development certificate authority

Source: [`cmd/devca`](../../cmd/devca/main.go), [`internal/platform/mtls/devca`](../../internal/platform/mtls/devca/devca.go).

```bash
make certs
# which runs:
go run ./cmd/devca -dir secrets/tls gateway wallet auth transfer notification ops
```

| Flag | Default | Meaning |
|---|---|---|
| `-dir` | `secrets/tls` | each service gets a directory under it |
| `-valid` | `168h` (7 days) | lifetime of the CA and every certificate |
| arguments | — | the service names to issue for |

What it does:

1. Generates a new ECDSA P-256 CA key **in memory only**, and a self-signed CA certificate `payments development CA`, valid from 5 minutes ago (clock drift) for `-valid`, `IsCA`, `MaxPathLenZero` (it signs service certificates, never another CA), key usage `CertSign`.
2. For each name, a new P-256 key and a certificate with `CommonName` and the **only** `DNSNames` entry equal to the name, usages `DigitalSignature`, `ServerAuth` and `ClientAuth` ("every service is a server to some, and a client of others"), expiring with the CA.
3. Writes `<dir>/<name>/ca.pem` (0644), `cert.pem` (0644), `key.pem` (0600, PKCS #8), directory 0700.
4. Exits: the CA's private key is gone, so nobody can issue another certificate the services trust.

```mermaid
flowchart LR
    ca["devca: CA key in memory only"] --> g["secrets/tls/gateway"]
    ca --> w["secrets/tls/wallet"]
    ca --> a["secrets/tls/auth"]
    ca --> t["secrets/tls/transfer"]
    ca --> n["secrets/tls/notification"]
    ca --> o["secrets/tls/ops"]
```

The certificate's single DNS name is the service's identity: [`mtls.Peer`](../../internal/platform/mtls/authz.go) reads it, and `mtls.Allow` / `mtls.Authorize` decide who may call what. `ops` is not a service: it is the identity of back-office tools (review API, trial balance, profiler). To renew, run `make certs` again and restart the services; `make k8s-secrets` loads them into Kubernetes. Details: [security/security-model.md](../security/security-model.md).

## eventlog: watch wallet events

Source: [`cmd/eventlog`](../../cmd/eventlog/main.go).

```bash
go run ./cmd/eventlog            # NATS_URL defaults to nats://localhost:4222
```

A durable consumer named `eventlog` on the `WALLET` stream ("stop it, and it picks up where it left off"):

| Setting | Value |
|---|---|
| Filter | `wallet.events.>` |
| `DeliverPolicy` | `DeliverAll`: a new consumer starts at the first event in the stream |
| `AckWait` | 30 s |
| `MaxDeliver` | 5 |

Output, one line per event:

```
#42 10:15:03 wallet.transfer.completed.v1 about 0193f0c1-... (delivery 1)
```

A message that isn't valid JSON is logged and terminated (`Term`): it would never decode. Stop with Ctrl+C.

## webhook-receiver

Source: [`cmd/webhook-receiver`](../../cmd/webhook-receiver/main.go). The other side of the webhooks: a small server "like a merchant would run".

```bash
WEBHOOK_SECRET=whsec_... go run ./cmd/webhook-receiver   # listens on :8090
```

| Step | Behaviour |
|---|---|
| Body | read at most 1 MiB, else `413` |
| Verify | `signature.Verify(headers, secret, body, now)` **before decoding anything**; failure: log and `401` |
| De-duplicate | remembers `Webhook-Id` values in memory (`sync.Map`); a duplicate is answered `204` and skipped ("a success: don't send it again") |
| Handle | decode `type`, `data.amount`, `data.currency`, log `verified <id>: <type>, <amount> <currency>` |
| Answer | `204` at once: "real work goes to a queue" |

A real receiver keeps seen IDs in its database with a unique key rather than in memory. [`api/webhooks.http`](../../api/webhooks.http) registers an endpoint at `http://host.docker.internal:8090/webhooks` and sends a forged webhook straight to the receiver to show it being refused.

## chaos: the game day harness

Source: [`cmd/chaos`](../../cmd/chaos), [`chaos/gameday.sh`](../../chaos/gameday.sh), [`chaos/saga.sql`](../../chaos/saga.sql), [`deploy/chaos/toxiproxy.json`](../../deploy/chaos/toxiproxy.json).

```bash
make keys certs        # once
make chaos-up          # the whole system, with Toxiproxy in two places
go run ./cmd/chaos -duration 3m -faults chaos/gameday.sh
```

### Setup: make chaos-up and Toxiproxy

`make chaos-up` starts every service from images with the Compose `app` and `chaos` profiles and these overrides:

| Variable | Value | Why |
|---|---|---|
| `GATEWAY_IP_LIMIT` | `1000` | every customer signs up from one address |
| `TRANSFER_RISK_MAX_COUNT` | `1000` | each customer sends far more than 5 transfers in 10 minutes |
| `GATEWAY_TRANSFER_URL` | `http://toxiproxy:18083` | gateway → transfer goes through Toxiproxy |
| `TRANSFER_WALLET_ADDR` | `dns:///toxiproxy:19081` | transfer → wallet gRPC goes through Toxiproxy |

[`toxiproxy.json`](../../deploy/chaos/toxiproxy.json) defines two TCP proxies, controlled through Toxiproxy's API on `localhost:8474`:

| Proxy | Listens | Upstream |
|---|---|---|
| `transfer` | `0.0.0.0:18083` | `transfer:8083` |
| `wallet` | `0.0.0.0:19081` | `wallet:9081` |

Toxiproxy works at the TCP level, so mTLS passes through untouched: the transfer service's client still verifies the server name `wallet`.

```mermaid
flowchart LR
    chaos["cmd/chaos"] -->|HTTP| gw["gateway :8080"]
    gw -->|HTTP| tp1["toxiproxy :18083"]
    tp1 --> tr["transfer :8083"]
    tr -->|"gRPC mTLS"| tp2["toxiproxy :19081"]
    tp2 --> wa["wallet :9081"]
    script["gameday.sh"] -->|"toxics API :8474"| tp2
    script -->|"docker compose kill, stop, restart"| tr
    chaos -.->|"reads"| wdb[("wallet DB")]
    chaos -.->|"reads"| tdb[("transfer DB")]
    chaos -.->|"reads consumers"| nats[("NATS")]
```

### How a run works

```mermaid
sequenceDiagram
    autonumber
    participant C as chaos
    participant G as gateway
    participant F as gameday.sh
    participant DB as wallet and transfer DBs
    participant N as NATS
    C->>DB: connect as superuser, connect to NATS
    C->>G: sign up N customers with 50 USD each, and one EUR wallet
    par load for -duration
        C->>G: rate transfers a second, careful retries
    and faults
        C->>F: sh gameday.sh, print its lines in yellow
    and every 5s
        C->>DB: progress: states, outbox backlog
    end
    C->>C: wait for every transfer to get a final answer
    loop until settled or -settle passes
        C->>DB: in-flight transfers, unpublished outbox rows
        C->>N: pending and unacked messages of every consumer
    end
    C->>DB: verdicts: requests, sagas, ledger, money
    C->>DB: wait up to 1 min for a new successful reconcile run
    C->>C: scoreboard, exit code
```

| Flag | Default | Meaning |
|---|---|---|
| `-gateway` | `http://localhost:8080` | the API |
| `-customers` | `20` | customers who send each other money |
| `-rate` | `20` | transfers per second |
| `-duration` | `1m` | how long to send |
| `-settle` | `3m` | how long the system gets to finish afterwards |
| `-faults` | empty | a shell script that breaks things meanwhile |

Database URLs are fixed to Compose's superuser (`postgres://payments:payments@localhost:5432/wallet` and `/transfer`), and NATS to `nats.DefaultURL`: "a test tool's defaults".

### The careful client

[`client.go`](../../cmd/chaos/client.go) behaves the way a well-written client should:

| Rule | Detail |
|---|---|
| Every write has an `Idempotency-Key` | a new UUID per logical request, reused on every retry |
| Request timeout | 5 s: "a request with no answer after five seconds is lost: it may or may not have happened. Only a retry, with the same key, can find out which" |
| Retry when | no answer at all, any `5xx`, `429`, or `409 request_in_progress` |
| Stop when | any other status (success or a final refusal) |
| Backoff | random wait up to a limit starting at 250 ms, doubling to 5 s ("full jitter") |
| Replays | `Idempotent-Replayed: true` is counted |

### The load

[`load.go`](../../cmd/chaos/load.go): customers are signed up through the real API (register, login, open a USD wallet, deposit $50.00). One extra customer gets a **EUR** wallet. Then:

- a ticker fires `rate` times a second for `duration`, each tick sending one transfer of 100–500 cents from a random customer to a different random customer;
- **1 in 50** goes to the EUR wallet instead: it is held, then refused at capture (`currency_mismatch`), so the saga must give the money back (`reversed`);
- each transfer keeps retrying for up to 2 minutes, "longer than any fault we inject";
- every send is recorded: its key, the transfer ID the API returned (or none), and whether it was a replay.

### The fault script

[`chaos/gameday.sh`](../../chaos/gameday.sh) breaks one thing after another; each `echo` appears on the harness's timeline.

| Approx. start | Fault | Duration | How |
|---|---|---|---|
| 10 s | the wallet crashes | 15 s | `docker compose kill wallet`, then `start` |
| 35 s | the transfer service crashes | 10 s | `docker compose kill transfer`, then `start` |
| 55 s | NATS goes down | 30 s | `docker compose stop nats`, then `start` |
| 95 s | network to the wallet slows down | 20 s | Toxiproxy `latency` toxic, 2 500 ms, on proxy `wallet` |
| 125 s | network to the wallet is cut | 15 s | Toxiproxy `timeout` toxic with `timeout: 0` |
| 150 s | Postgres restarts | a few s | `docker compose restart postgres` |

The script takes about two and a half minutes, so run with `-duration 3m`. It uses `curl --json`, which needs curl 7.82 or newer.

What each fault exercises:

| Fault | Mechanism under test |
|---|---|
| Wallet crash | gRPC retries, saga backoff, idempotent `Hold`/`Capture`, gateway `502` and client retry with the same key |
| Transfer crash | lease expiry and saga resumption on restart, `UNIQUE (user_id, idempotency_key)` for client retries |
| NATS down | outbox accumulation, relay catch-up, `Nats-Msg-Id` de-duplication |
| Latency | 3 s wallet client deadline, timeouts treated as "maybe it happened" |
| Network cut | same, with no answer at all |
| Postgres restart | pool reconnection, `postgres.Retry`, idempotency claims, every service at once |

### Settling

After the load, `waitToSettle` polls every second until, all at once:

- no transfer of the run is in `pending`, `in_review`, `funds_held` or `compensating`;
- both services' `outbox` tables have no unpublished rows;
- every consumer on every stream has nothing pending or unacknowledged (`NumPending + NumAckPending == 0`).

If that doesn't happen within `-settle`, the run is an **error** (exit 2) reporting what is still in flight.

### The invariants

[`check.go`](../../cmd/chaos/check.go) checks, from inside the system, that "the API, the sagas and the ledger all tell the same story about every cent":

| Verdict | Promise | Holds when |
|---|---|---|
| `requests` | every request made one transfer | every send got an ID, that ID is the transfer stored under its key, and there are exactly as many transfers as sends |
| `sagas` | no transfer stuck | every transfer is `completed`, `failed` or `reversed` |
| `ledger` | the ledger agrees with every saga | `completed` → its hold is `captured` into the receiver with the same amount; `reversed` → `released` back to the sender; `failed` → no hold at all |
| `money` | every balance matches its transfers | each wallet's balance = $50 deposit − completed sent + completed received, and the total equals what was deposited |
| `delivered` | every event delivered | 0 events in outboxes, 0 pending across consumers |
| `reconciled` | the reconciliation finds nothing | a **new** successful `reconcile` run (started after the check began, within 1 minute) reports 0 discrepancies |

### Output and exit codes

Every 5 seconds during the load:

```
  35s  sent  700  retried   42 │ in flight  12  completed  640  failed   3  reversed 13 │ outbox   0
  36s  the transfer service crashes
```

At the end, a scoreboard:

```
  ✓ every request made one transfer        3,600 sent · 3,600 transfers · 57 replayed
  ✓ no transfer stuck                      3,520 completed · 8 failed · 72 reversed
  ✓ the ledger agrees with every saga      3,520 captured · 72 released · 8 never held · 0 wrong
  ✓ every balance matches its transfers    21 wallets · 0 off · $1,000.00 in · $1,000.00 now
  ✓ every event delivered                  0 in outboxes · 6 consumers · 0 pending
  ✓ the reconciliation finds nothing       5 checks · 0 discrepancies

  No money lost, made up, or moved twice.
```

(The numbers above illustrate the format; they depend on the run.)

| Exit code | Meaning |
|---|---|
| `0` | every invariant held |
| `1` | at least one invariant failed: "Something doesn't add up." |
| `2` | the harness couldn't tell (connection error, sign-up failed, didn't settle, interrupted) |

### Investigating a run

[`chaos/saga.sql`](../../chaos/saga.sql) prints, for the transfer that needed the most failed tries, every step with its outcome, a short detail and the time, showing the exponential backoff between retries:

```bash
docker compose exec -T postgres psql -U payments -d transfer < chaos/saga.sql
```

Useful companions: `make sagas` (saga latency percentiles), `make reconciliation`, `make dead-letters`, the Grafana dashboard on `localhost:3000`, and traces in Jaeger on `localhost:16686`.

## Other scripts

| Script | Purpose |
|---|---|
| [`scripts/traffic.sh`](../../scripts/traffic.sh) | Signs up one user and checks a balance twice a second until Ctrl+C, so dashboards have something to show (needs `curl`, `jq`) |
| [`loadtest/transfers.js`](../../loadtest/transfers.js) | k6 open-model load test, run by `make loadtest`; see [development/testing.md](../development/testing.md) |
| [`loadtest/month-end.sh`](../../loadtest/month-end.sh) | 8 parallel trial-balance downloads for a minute, over mTLS as `ops` |
| [`loadtest/history.sql`](../../loadtest/history.sql) | Two years of history (525 600 deposits, about a million entries) for statement performance work |
| [`loadtest/statement.sql`](../../loadtest/statement.sql) | `EXPLAIN (ANALYZE, BUFFERS)` of a statement's opening balance and first page |
| [`loadtest/sagas.sql`](../../loadtest/sagas.sql) | Saga latency p50/p95/p99 by final state over the last 2 minutes (`make sagas`) |

## Limitations

- `cmd/chaos`, `chaos/` and `deploy/chaos/` were uncommitted at the time of writing; `make chaos-up` and the Toxiproxy service exist only in the working tree.
- The chaos harness's database and NATS addresses are hard-coded for Compose on localhost.
- `gameday.sh` assumes the Compose project in the current directory and a recent `curl`.
- `devca` certificates are for development only: a 7-day, single-use CA with no revocation.
- `webhook-receiver` keeps seen IDs in memory, so a restart forgets them.
