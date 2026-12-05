# Glossary

The domain (payments and accounting) and technical (distributed systems, Go, Postgres, NATS) terms used across the Payments codebase and documentation, in alphabetical order. Each entry says what the term means **in this system**, names the code that implements it, and links to the document that explains it in depth.

## Contents

[A](#a) · [B](#b) · [C](#c) · [D](#d) · [E](#e) · [F](#f) · [G](#g) · [H](#h) · [I](#i) · [J](#j) · [K](#k) · [L](#l) · [M](#m) · [N](#n) · [O](#o) · [P](#p) · [Q](#q) · [R](#r) · [S](#s) · [T](#t) · [U](#u) · [V](#v) · [W](#w)

---

## A

| Term | Meaning in Payments | Code | Read more |
|---|---|---|---|
| **Access token** | A short-lived (15 min default) JWT signed by auth with Ed25519, carrying the user ID (`sub`), roles, issuer `payments-auth` and audience `payments-api`. Any service verifies it with the public key alone. It cannot be revoked, so it is kept short. | `auth.Signer`, `authn.Verifier` | [auth](services/auth.md), [security](security/security-model.md) |
| **Account** | Anything that holds money in the ledger: a customer **wallet** or a **system account**. Has a currency and a **normal balance**. | `accounts` table | [ledger](data/ledger.md) |
| **Account balance** | Never stored. Derived from entries by the `account_balances` view: sum of entries in the normal-balance direction minus the others. | `account_balances` view | [ledger](data/ledger.md) |
| **Advisory lock** | A Postgres lock on an arbitrary number, held by a session. Used to elect the jobs leader (`pg_advisory_lock(hashtext('wallet-jobs'))`). golang-migrate also uses one so concurrent `-migrate` runs are safe. | `jobs.Elector`, `postgres.Migrate` | [reliability](architecture/reliability.md) |
| **Aggregate** | The thing an event is about, e.g. a wallet or a transfer. Every event carries `aggregate_id`. | `events.Event` | [events](api/events.md) |
| **Append-only** | Rows are only ever inserted. The ledger (`transactions`, `entries`) enforces it with triggers **and** revoked grants. `transfer_steps`, `risk_decisions` and `audit_log` are append-only by grants. Mistakes are fixed with a new, reversing transaction. | migrations `000001`, `000009` (wallet), `000005` (transfer) | [ledger](data/ledger.md) |
| **Argon2id** | The memory-hard password hash (64 MiB, t=3, p=4), stored as a PHC string. | `auth.HashPassword` | [auth](services/auth.md) |
| **At-least-once** | A message may be delivered more than once, never zero times. True of the outbox relay and JetStream consumers. Made safe by **idempotent** consumers. | `outbox.Relay`, consumers | [reliability](architecture/reliability.md) |
| **Audit log** | `audit_log` table in the transfer DB: who did what to what, when, and from where (peer certificate, request ID, trace ID). The app role may only INSERT. Written in the same transaction as the action. | `audit.Record` | [security](security/security-model.md), [runbook](operations/runbook.md#reading-the-audit-log) |

## B

| Term | Meaning | Code | Read more |
|---|---|---|---|
| **Backoff (with jitter)** | Waiting longer after each failure, randomised so that clients don't retry in lockstep. Saga steps: 1s doubling to 1m. Notifications: same. Postgres retries: full jitter from 10ms. Chaos client: 250ms to 5s. | `Orchestrator.backoff`, `postgres.Retry` | [reliability](architecture/reliability.md) |
| **Basis point (bps)** | One hundredth of a percent. The FX fee is `WALLET_FX_FEE_BPS` (default 50 = 0.5 %), rounded up. | `fx.Fee` | [wallet](services/wallet.md) |
| **Bearer token** | `Authorization: Bearer <access token>` header (or gRPC `authorization` metadata). | `authn.Require`, `UnaryInterceptor` | [REST API](api/rest.md) |
| **Bulkhead** | Isolating resources so one workload can't starve another. The wallet's reports (statements, trial balance, reconciliation) use a separate DB pool (`WALLET_DB_REPORT_CONNS`). | `Store.ReportsOn` | [observability](operations/observability.md#database-pools) |

## C

| Term | Meaning | Code | Read more |
|---|---|---|---|
| **Capture** | Paying a **hold** into the receiving wallet. The final saga step for a successful transfer. Idempotent by hold ID. | `HoldService.Capture`, `Store.SettleHold` | [transfer](services/transfer.md) |
| **Claim** | Leasing work to one worker with `UPDATE … WHERE id IN (SELECT … FOR UPDATE SKIP LOCKED)`. Used for due transfers and due webhook deliveries. | `ClaimTransfers`, `ClaimDue` | [reliability](architecture/reliability.md) |
| **Compensation** | Undoing an earlier saga step when a later one fails: releasing the hold back to the sender. State `compensating`, final state `reversed`. | `saga` table in `saga.go` | [flows](architecture/flows.md) |
| **Conversion** | Selling one currency for another between a user's own wallets, at a **quote**'s price. Posted as 4 (or 6, with a fee) entries via the `fx` and `fx_fees` system accounts. | `Store.Convert` | [wallet](services/wallet.md) |
| **Correlation (request) ID** | `X-Request-ID`, kept if valid or generated, propagated over HTTP and gRPC, logged on every line and returned in error bodies. | `httpx.RequestID` | [observability](operations/observability.md#logs) |
| **Credit / Debit** | The two sides of every entry. A credit increases a credit-normal account (wallets, `holds`, `fx`) and decreases a debit-normal one (`settlement`). | `entry_direction` enum | [ledger](data/ledger.md) |
| **Cursor** | An opaque, base64url token naming the last entry seen. Only canonical encodings are accepted (fuzz-tested). | `encodeCursor`, `decodeCursor` | [REST API](api/rest.md) |

## D

| Term | Meaning | Code | Read more |
|---|---|---|---|
| **Dead letter** | A message the notification consumer gave up on (permanent error, or 5 deliveries), stored with its raw payload and error in `dead_letters`, and replayable. | `Notifier.deadLetter`, `-replay-dead-letters` | [runbook](operations/runbook.md#dead-letters) |
| **Deferred constraint trigger** | A trigger checked at COMMIT, not per row: the ledger's balance check sees all entries of a transaction. | `check_transaction_balanced` | [ledger](data/ledger.md) |
| **Deposit** | Money entering a wallet from outside: debit the currency's `settlement` account, credit the wallet. Requires an idempotency key. Emits `wallet.deposit.completed.v1`. | `Service.Deposit` | [wallet](services/wallet.md) |
| **Distroless** | A container base image with no shell or package manager (`gcr.io/distroless/static-debian12:nonroot`). | `Dockerfile` | [deployment](operations/deployment.md#the-container-image) |
| **Double-entry bookkeeping** | Every transaction has entries whose debits equal credits **per currency**. Enforced by the database. | `000001_init_ledger` | [ledger](data/ledger.md) |
| **Drain** | Graceful shutdown: readiness fails first (`<SVC>_DRAIN_DELAY`), so load balancers stop sending traffic, then in-flight work finishes. | `health.Probes.Drain` | [deployment](operations/deployment.md#start-up-shutdown-and-zero-downtime-rollouts) |
| **Durable consumer** | A JetStream consumer with a name (`notification`, `webhook`, `eventlog`) that the server remembers, so a restarted process resumes after its last ack. | `CreateOrUpdateConsumer` | [events](api/events.md) |

## E

| Term | Meaning | Code | Read more |
|---|---|---|---|
| **Entry** | One line of a ledger transaction: an account, a direction, a positive amount and a currency (which must match the account's, enforced by a composite foreign key). | `entries` table | [ledger](data/ledger.md) |
| **Event** | An immutable fact in a common envelope: `id` (UUIDv7), `type` (versioned, e.g. `transfer.completed.v1`), `aggregate_id`, `occurred_at`, `data`. | `events.Event` | [events](api/events.md) |
| **Exactly-once (effect)** | At-least-once delivery combined with idempotent processing, so each effect happens once: idempotency keys, hold IDs, the `notifications.event_id` primary key, `UNIQUE (endpoint_id, event_id)`. | | [reliability](architecture/reliability.md) |

## F

| Term | Meaning | Code | Read more |
|---|---|---|---|
| **Fail open / fail closed** | What happens when a dependency is down. Rate limiting fails **open** (requests allowed). Risk velocity fails to **review**: neither open nor closed with money. Authorisation fails closed (`uuid.Nil` owns nothing). | `Limiter.Middleware`, `RiskScreener` | [security](security/security-model.md) |
| **Family (refresh token)** | All refresh tokens descending from one login. Reuse of a rotated token revokes the whole family. | `refresh_tokens.family_id` | [auth](services/auth.md) |
| **Fingerprint** | SHA-256 of method, path and canonical body (gRPC: method and deterministic protobuf). A key reused with a different fingerprint is refused (`idempotency_key_reused`). | `idempotency.Fingerprint` | [reliability](architecture/reliability.md) |
| **Frozen wallet** | `accounts.frozen = true`: it can't send or receive (holds and captures refused), but a release back into it always works. Risk denies transfers to it. There is no API to freeze. | `ErrWalletFrozen` | [wallet](services/wallet.md) |
| **FX** | Foreign exchange: quotes and conversions between EUR, GBP, JPY and USD. | `internal/fx`, `wallet/fx.go` | [wallet](services/wallet.md) |

## G

| Term | Meaning | Code | Read more |
|---|---|---|---|
| **Game day** | A planned chaos exercise: `go run ./cmd/chaos -faults chaos/gameday.sh`. | `cmd/chaos` | [testing](development/testing.md#chaos-engineering-the-game-day) |
| **Gateway** | The only internet-facing service. It routes, authenticates, rate-limits and translates REST to gRPC, and holds no business rules. | `internal/gateway` | [gateway](services/gateway.md) |

## H

| Term | Meaning | Code | Read more |
|---|---|---|---|
| **Headless Service** | A Kubernetes Service with `clusterIP: None`. DNS returns every pod, so gRPC clients balance themselves (`wallet-grpc`). | `service.yaml` | [deployment](operations/deployment.md) |
| **Hold** | Money set aside from a wallet into the `holds` system account for a saga, identified by the **transfer's ID**. Statuses `held` → `captured` or `released`. Every call is idempotent. | `holds` table, `HoldService` | [transfer](services/transfer.md), [ledger](data/ledger.md) |

## I

| Term | Meaning | Code | Read more |
|---|---|---|---|
| **Idempotency key** | A client-chosen `Idempotency-Key` header (1–255 chars) that makes a money-moving request safe to retry. The first request runs, and retries get the stored response byte for byte, with `Idempotent-Replayed: true`. Scoped per user, kept 24h. | `idempotency.Store` | [reliability](architecture/reliability.md), [REST API](api/rest.md) |
| **In review (`in_review`)** | A transfer whose money is held while a person decides, after a risk `review` decision. It times out after `TRANSFER_REVIEW_TIMEOUT` (24h) and is then rejected. | `transfer.InReview` | [transfer](services/transfer.md), [runbook](operations/runbook.md#transfers-piling-up-in-review) |
| **Init container** | The Kubernetes pod step that runs `-migrate` as the owner role before the service starts. | `deployment.yaml` | [deployment](operations/deployment.md) |

## J

| Term | Meaning | Code | Read more |
|---|---|---|---|
| **JetStream** | NATS's persistence layer. Streams `WALLET` (`wallet.events.>`) and `TRANSFER` (`transfer.events.>`), file storage, 30-day retention, 10-minute duplicate window. | `walletevents`, `transferevents` | [events](api/events.md) |
| **Job run / slot** | One execution of a scheduled job for a due time (`slot`), recorded in `job_runs` with `UNIQUE (job, slot)` so a slot never runs twice. | `jobs.Runner` | [reliability](architecture/reliability.md) |
| **JWT** | JSON Web Token: the format of access tokens (EdDSA only, with a `kid` header). | `authn` | [security](security/security-model.md) |

## K

| Term | Meaning | Code | Read more |
|---|---|---|---|
| **Keyset pagination** | Paging by "after the last key seen" (`id < before_id`, or `(created_at, id) > (after_at, after_id)`) instead of OFFSET: as fast on the last page as on the first. | `ListEntriesByAccount`, `StatementPage` | [data model](data/data-model.md) |
| **Key ID (`kid`)** | Base64url of the first 8 bytes of SHA-256(public key), in each JWT header. | `authn.KeyID` | [runbook](operations/runbook.md#signing-key-rotation) |

## L

| Term | Meaning | Code | Read more |
|---|---|---|---|
| **Leader (election)** | The one wallet replica that runs scheduled jobs, the holder of the advisory lock. Metric `jobs_leader`. | `jobs.Elector` | [reliability](architecture/reliability.md) |
| **Lease** | A time-limited claim: a claimed transfer's `next_attempt_at` moves 10s ahead; webhook deliveries 1 minute; an idempotency key in progress 1 minute. If the worker dies, the lease expires and someone else continues. | `Orchestrator.Lease` | [reliability](architecture/reliability.md) |
| **Ledger** | The wallet's journal of `transactions` and `entries`: append-only, double-entry, the single source of truth for money. | `internal/wallet` | [ledger](data/ledger.md) |
| **Liveness / readiness** | `/healthz` = the process is up (checks nothing). `/readyz` = it can serve now (checks dependencies, fails while draining). | `internal/platform/health` | [deployment](operations/deployment.md) |

## M

| Term | Meaning | Code | Read more |
|---|---|---|---|
| **Minor units** | Integer amounts in the currency's smallest unit: cents for USD, EUR and GBP; yen for JPY (exponent 0); fils for KWD (3). Never floats. 1050 = 10.50 USD. | `wallet.Money`, `fx.exponents` | [ledger](data/ledger.md) |
| **mTLS** | Mutual TLS: both sides present certificates from the internal CA, and the certificate's single DNS name *is* the caller's identity (`gateway`, `transfer`, `notification`, `ops`, …). TLS 1.3 only. | `internal/platform/mtls` | [security](security/security-model.md) |
| **Migration** | A numbered SQL file pair (`.up.sql` / `.down.sql`) per service, embedded in the binary and applied by `-migrate` as the owner role. | `db/<svc>/migrations` | [getting started](development/getting-started.md#adding-a-migration) |

## N

| Term | Meaning | Code | Read more |
|---|---|---|---|
| **Nats-Msg-Id** | The message-ID header JetStream uses for deduplication (within 10 min). The outbox sends the event ID. | `jetstream.WithMsgID` | [events](api/events.md) |
| **Normal balance** | The direction that increases an account: `credit` for wallets, `holds`, `fx` and `fx_fees` (money we owe or hold); `debit` for `settlement` (money we have at the bank). | `accounts.normal_balance` | [ledger](data/ledger.md) |

## O

| Term | Meaning | Code | Read more |
|---|---|---|---|
| **Optimistic concurrency** | Updates that require the row's `version` to be unchanged since it was read; otherwise `ErrStale`. Used by saga steps. | `AdvanceTransfer`, `RetryTransfer` | [transfer](services/transfer.md) |
| **Orchestrator** | The transfer service's loop that claims due transfers and runs one saga step each. Any number can run. | `transfer.Orchestrator` | [transfer](services/transfer.md) |
| **Outbox (transactional)** | A table where a service writes events **in the same transaction** as the change they describe. A relay publishes them to JetStream afterwards, in order. | `outbox` table, `outbox.Relay` | [reliability](architecture/reliability.md) |
| **Owner / app role** | Two Postgres roles per service: `<svc>_owner` owns the schema and runs migrations; `<svc>_app` reads and writes data only, with further revocations. | `deploy/postgres` | [security](security/security-model.md) |

## P

| Term | Meaning | Code | Read more |
|---|---|---|---|
| **Peer** | The name of the calling service from its verified client certificate. Logged and audited. | `mtls.Peer`, `PeerFrom` | [security](security/security-model.md) |
| **Permanent error** | An error that retrying can't fix (undecodable event, unknown user, SMTP 5xx): dead-lettered at once. | `notification.Permanent` | [notification](services/notification.md) |
| **Posting** | An entry to be written: account, direction, amount, currency. | `wallet.Posting` | [ledger](data/ledger.md) |
| **pprof** | Go's profiler, served under `/internal/debug/pprof/` over mTLS for `ops` only. | `internal/platform/debug` | [observability](operations/observability.md#profiling-with-pprof) |

## Q

| Term | Meaning | Code | Read more |
|---|---|---|---|
| **Quote** | A promised FX price (sell amount, buy amount, fee, rate) valid for `WALLET_FX_QUOTE_TTL` (30s) by the DB clock, usable **once**, by its owner only. | `fx_quotes` table | [wallet](services/wallet.md) |

## R

| Term | Meaning | Code | Read more |
|---|---|---|---|
| **Rate (FX)** | Units of the target per unit of the source, as an exact integer of ten-billionths (`fx.Rate`). Sent as a JSON string, e.g. `"0.9215"`. | `fx.Rate` | [wallet](services/wallet.md) |
| **Reconciliation** | The leader-run job that checks the ledger's invariants (trial balance, balanced transactions, no overdrawn wallet, holds account = open holds, outbox lag) in one snapshot. | `wallet.Reconcile` | [runbook](operations/runbook.md#reconciliation-discrepancies) |
| **Refresh token** | An opaque 256-bit random token (only its SHA-256 is stored), 30-day TTL, single use and rotated. Reuse revokes the family. | `auth.Service.Refresh` | [auth](services/auth.md) |
| **Rejection** | A saga step the wallet refused for good (e.g. `insufficient_funds`, `wallet_frozen`, `currency_mismatch`). It moves the saga to its failure branch instead of retrying. | `transfer.Rejection` | [transfer](services/transfer.md) |
| **Release** | Returning a hold to the wallet it came from: the compensation step. It always works, even into a frozen wallet, and is retried until it does. | `HoldService.Release` | [transfer](services/transfer.md) |
| **Relay** | The background loop that publishes outbox rows to JetStream, woken by `LISTEN/NOTIFY` and polling. | `outbox.Relay` | [reliability](architecture/reliability.md) |
| **Reviewer** | A user with the `reviewer` role (granted by an admin in SQL) who may approve or reject transfers in review via the internal API. | `authn.RequireRole` | [runbook](operations/runbook.md#granting-or-revoking-the-reviewer-role) |
| **Risk engine** | Ordered rules that look at a transfer's **signals** and return allow, review or deny, with reasons. The strongest decision wins. | `internal/transfer/risk` | [transfer](services/transfer.md) |
| **Rule error** | A valid request that breaks a business rule. HTTP 422 with a stable code (`insufficient_funds`, `quote_expired`, …); gRPC `FailedPrecondition` with `ErrorInfo`. | `apperr.RuleError` | [errors](api/errors.md) |

## S

| Term | Meaning | Code | Read more |
|---|---|---|---|
| **Saga** | A long-running, multi-step transaction across services with compensation instead of a distributed lock: hold → (review) → capture, or release. Its state is the `transfers` row. | `internal/transfer` | [transfer](services/transfer.md), [flows](architecture/flows.md) |
| **Settlement account** | The system account per currency representing money we hold at our bank. Debited by deposits. A currency is supported when it has one. | `wallet.SettlementAccount` | [ledger](data/ledger.md) |
| **Signals** | Everything the risk rules need, gathered first (amount in USD cents, velocity, receiver frozen and age, paid before), so rules do no I/O. | `risk.Signals` | [transfer](services/transfer.md) |
| **SKIP LOCKED** | `FOR UPDATE SKIP LOCKED` passes over rows another worker has locked, so many workers share a queue without blocking. Used by the outbox relay, transfer claims and webhook claims. | SQL | [reliability](architecture/reliability.md) |
| **SSRF** | Server-side request forgery. Webhook URLs and the actual dialled IP are checked: link-local (e.g. `169.254.169.254`) always refused; loopback and private refused in production; no redirects or proxies. | `webhook.checkAddr`, `NewClient` | [webhooks](api/webhooks.md) |
| **Standard Webhooks** | The signing scheme: HMAC-SHA256 over `id.timestamp.body`, in the headers `Webhook-Id`, `Webhook-Timestamp` and `Webhook-Signature: v1,<base64>`, with 5-minute tolerance. | `webhook/signature` | [webhooks](api/webhooks.md) |
| **Statement** | A wallet's CSV of entries between two dates, with running balances, streamed from one snapshot. | `GET /v1/wallets/{id}/statement.csv` | [REST API](api/rest.md) |
| **System account** | An account owned by us (no owner ID): `settlement`, `holds`, `fx`, `fx_fees`, one per currency, hidden from customers. | `accounts.kind = 'system'` | [ledger](data/ledger.md) |

## T

| Term | Meaning | Code | Read more |
|---|---|---|---|
| **Testcontainers** | Starting real Postgres, NATS and Redis in Docker for integration tests. | `internal/platform/testkit` | [testing](development/testing.md) |
| **Token bucket** | The rate-limit algorithm: up to N tokens refilled evenly over a minute, one per request, run atomically as a Lua script in Redis on Redis's clock. | `gateway/ratelimit.lua` | [gateway](services/gateway.md) |
| **Toxiproxy** | A TCP proxy that injects latency or cuts on demand, used in chaos tests. | `deploy/chaos/toxiproxy.json` | [testing](development/testing.md#chaos-engineering-the-game-day) |
| **Trace context** | W3C `traceparent` stored with transfers and outbox rows and sent in NATS headers, so asynchronous work continues the original trace. | `telemetry.Carry/Extract/Inject` | [observability](operations/observability.md#traces) |
| **Transaction (ledger)** | A journal record (`transactions`) grouping balanced entries, e.g. "deposit", "transfer", "hold", "hold captured", "fx conversion". | `wallet.Transaction` | [ledger](data/ledger.md) |
| **Transfer** | In the public API, an asynchronous saga between two wallets (`POST /v1/transfers` → 202). The wallet also has a synchronous single-transaction transfer (gRPC `WalletService.Transfer` and wallet REST). | `internal/transfer`, `wallet.Store.Transfer` | [transfer](services/transfer.md) |
| **Trial balance** | Debits and credits per account and currency up to a date; each currency's totals must match. CSV for finance over mTLS. | `TrialBalance` query | [wallet](services/wallet.md) |

## U

| Term | Meaning | Code | Read more |
|---|---|---|---|
| **UUIDv7** | Time-ordered UUIDs, used for event IDs, quote IDs and webhook endpoint IDs. | `uuid.NewV7` | [events](api/events.md) |

## V

| Term | Meaning | Code | Read more |
|---|---|---|---|
| **Validation error** | Invalid request fields: HTTP 422 `invalid_input` with a `fields` map; gRPC `InvalidArgument` with `BadRequest`. Every problem is reported at once. | `apperr.ValidationError` | [errors](api/errors.md) |
| **Velocity** | A user's recent transfers: count in a 10-minute window and USD amount in a 24h window, kept in a Redis sorted set by an atomic Lua script. A retry of the same transfer counts once. | `risk.Velocity`, `velocity.lua` | [transfer](services/transfer.md) |
| **Version (row)** | The `transfers.version` counter bumped on every write, used for optimistic concurrency. | | [transfer](services/transfer.md) |

## W

| Term | Meaning | Code | Read more |
|---|---|---|---|
| **Wallet** | A customer's account in one currency. At most one per user per currency. Credit-normal. | `accounts.kind = 'wallet'` | [wallet](services/wallet.md) |
| **Webhook endpoint / delivery** | An endpoint is a user's URL, subscribed event types and signing secret (`whsec_…`, shown once). A delivery is one event to one endpoint: the work queue and its log, with retries and replay. | `webhook_endpoints`, `webhook_deliveries` | [webhooks](api/webhooks.md) |

Related: [docs index](README.md) · [product overview](product/overview.md) · [architecture](architecture/overview.md)
