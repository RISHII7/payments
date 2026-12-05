# Testing Strategy

Payments moves money, so its tests aim at what matters most: **no money is ever created, lost, or moved twice**, whatever the concurrency, retries, crashes or network faults. This page covers each layer of testing: fast unit tests, integration tests against real Postgres, NATS and Redis in throwaway containers, the race detector, fuzzing, benchmarks, k6 load tests, and an automated chaos "game day" that checks the ledger's invariants after breaking things. It includes a catalogue of every test in the repository and what it proves.

## Contents

- [The test pyramid](#the-test-pyramid)
- [Running tests](#running-tests)
- [Unit tests](#unit-tests)
- [Integration tests with Testcontainers](#integration-tests-with-testcontainers)
- [Race detector and coverage](#race-detector-and-coverage)
- [Test catalogue](#test-catalogue)
- [Fuzzing](#fuzzing)
- [Benchmarks](#benchmarks)
- [Load testing](#load-testing)
- [Chaos engineering: the game day](#chaos-engineering-the-game-day)
- [Tests in CI](#tests-in-ci)
- [Writing a new test](#writing-a-new-test)

---

## The test pyramid

```mermaid
flowchart TB
    CH["Chaos game day: cmd/chaos, minutes, manual"]
    LT["Load test: k6 via gateway, CI job, about 2 minutes"]
    IT["Integration tests: Testcontainers Postgres, NATS, Redis, seconds to minutes"]
    UT["Unit tests: pure Go, go test -short, seconds"]
    FZ["Fuzz and benchmarks: on demand"]
    CH --> LT
    LT --> IT
    IT --> UT
    UT --> FZ
```

| Layer | Count | Speed | Docker? | Command | What it catches |
|---|---|---|---|---|---|
| Unit | 24 test functions (U below) | seconds | no | `make test` | Logic, validation, arithmetic, error mapping, middleware |
| Integration | 42 test functions (I below) | ~1–3 min | yes | `make test-integration` | SQL, constraints, triggers, locks, roles, idempotency, outbox, sagas, consumers |
| Race | all of the above | slower | yes | `make test-race` | Data races in concurrent code |
| Fuzz | 1 target | open-ended | no | `go test -fuzz=...` | Parser robustness |
| Benchmark | 1 | seconds | no | `go test -bench=...` | Hot-path allocations |
| Load | k6 scenario | ~2 min + setup | yes | `make loadtest` | Latency and error regressions under 40 rps |
| Chaos | game day | ~5–10 min | yes | `go run ./cmd/chaos` | End-to-end money invariants under crashes and network faults |

The guiding choice: **no database mocks.** Anything that touches SQL runs against the real Postgres 17 image, with the same roles, init scripts and migrations as production.

---

## Running tests

```bash
make test                                         # unit only: -short, no Docker
make test-integration                             # everything, 4 packages at a time
make test-race                                    # everything under -race (what CI runs)
make cover                                        # coverage per function + total; cover.out
go tool cover -html=cover.out                     # browse coverage

# Narrow it down
make test-integration PKGS=./internal/wallet TESTFLAGS='-run Transfer -v'
go test -count=1 -run TestSagaResumesAfterCrash -v ./internal/transfer
```

| Variable | Default | Meaning |
|---|---|---|
| `PKGS` | `./...` | Packages to test |
| `TESTFLAGS` | – | Extra `go test` flags, e.g. `-run X -v` |

`-count=1` always defeats the test cache, so every run is real.

---

## Unit tests

Unit tests run with `-short`. Integration tests check `testing.Short()` and skip themselves (`t.Skip("integration test")`). With `-short`, [`testkit.Main`](../../internal/platform/testkit/testkit.go) starts **no containers** and just runs `m.Run()`.

Typical techniques:

- **Table-driven tests** (`t.Run(tt.name, ...)`).
- **httptest** recorders and servers for HTTP middleware and proxies.
- **bufconn**, an in-memory gRPC network: the wallet's gRPC tests run the real server with every interceptor, and no ports.
- **Fakes at interface seams**: `fakeWallet`, `fakeRisk` (transfer), `fakeSender` (notification), and an in-memory `Users`. These are idempotent fakes that fail a scripted number of times before succeeding.
- **Injected clocks and configuration**: `Signer.Issue(…, now, …)` mints already-expired tokens. `config.New(lookup)` takes a map.

---

## Integration tests with Testcontainers

```mermaid
sequenceDiagram
    participant GT as go test
    participant TM as TestMain
    participant K as testkit.Kit
    participant D as Docker
    GT->>TM: run package
    TM->>K: testkit.Main(m, start)
    alt -short
        K-->>GT: m.Run, no containers
    else full
        K->>D: postgres:17-alpine with deploy/postgres/*.sql
        K->>D: migrate as SERVICE_owner
        K->>D: nats:2.11-alpine or redis:8-alpine as needed
        K->>GT: m.Run with superuser URL for the service DB
        GT-->>K: exit code
        K->>D: terminate every container
    end
```

Each test package declares what it needs in its `main_test.go`:

| Package | Containers | Notes |
|---|---|---|
| `internal/auth` | Postgres (`auth`) | |
| `internal/gateway` | Redis | Rate limiter |
| `internal/notification` | Postgres (`notification`) + NATS | Temporary tables per test, on a pool of one connection |
| `internal/platform/idempotency` | Postgres (`wallet`) | Every service DB has `idempotency_keys`; the wallet's is used |
| `internal/platform/jobs` | Postgres (`wallet`) | Advisory locks + `job_runs` |
| `internal/platform/outbox` | Postgres (`wallet`) + NATS | |
| `internal/transfer` | Postgres (`transfer`) | Saga tests use temporary copies of the tables, so tests never claim each other's transfers |
| `internal/transfer/risk` | Redis | Velocity Lua script |
| `internal/wallet` | Postgres (`wallet`) | Ledger, holds, FX, reports, roles |
| `internal/webhook` | Postgres (`webhook`) | |

How [`testkit`](../../internal/platform/testkit/testkit.go) works:

| Function | Does |
|---|---|
| `Main(m, start)` | Parses flags. With `-short`, just runs. Otherwise calls `start(k)`, runs the tests only if every container started, then terminates them all and exits with the tests' code. Container logs are silenced unless `-v`. |
| `k.Postgres(service)` | Starts `postgres:17-alpine` with user `payments`, runs **every** `deploy/postgres/*.sql` init script in order (roles, five databases, grants, `pg_stat_statements`), applies `service`'s embedded migrations **as `<service>_owner`**, and returns the superuser URL for that database. |
| `k.NATS()` | `nats:2.11-alpine` with JetStream; returns its URL |
| `k.Redis()` | `redis:8-alpine`; returns its URL |

The images are the same as in `docker-compose.yml`: **tests run on what we run**. `make test-integration` uses `-p 4`, so at most four packages (each with its own containers) run at once.

---

## Race detector and coverage

```bash
make test-race          # go test -race -count=1 -p 4 ./...
make cover              # only packages that have tests (go list filter), -p 4
```

Several tests exist specifically to give the race detector something to find: hundreds of concurrent transfers, twenty identical retries at once, parallel Lua calls, and two elections at once.

---

## Test catalogue

**I** = integration (needs Docker), **U** = unit.

### Wallet: ledger, money, APIs ([`internal/wallet`](../../internal/wallet))

| Test | Kind | Proves |
|---|---|---|
| `TestPostTransaction` | I | A balanced transaction and all its entries are stored atomically |
| `TestPostTransactionRejectsUnbalanced` | I | The deferred `check_transaction_balanced` trigger rejects an unbalanced transaction at COMMIT, and nothing is stored |
| `TestAccountNotFound` | I | An unknown account maps to `ErrAccountNotFound` (404) |
| `TestTransferCannotOverdraw` | I | Ten concurrent $5 transfers out of a $10 wallet: **exactly two** succeed, and the rest get `insufficient_funds` |
| `TestConcurrentTransfersConserveMoney` | I | 200 concurrent transfers of up to $50 between four $100 wallets: no money created or lost, no wallet negative (accounts are locked in ID order, so no deadlocks) |
| `TestBooksBalanceUnderLoad` | I | 300 concurrent payments between five wallets, half direct transfers and half holds then captured or released. Afterwards every currency balances, no wallet is negative, and the holds account equals the open holds. |
| `TestEventsCommitWithTheMoney` | I | A transfer that commits has its outbox event; a refused one (insufficient funds) and one whose transaction rolls back have none |
| `TestCreateWallet` | I | 201 created; 409 for a second wallet in the same currency; 201 in another currency; 422 for lowercase or unsupported currency; 400 for `owner_id` in the body or any unknown field |
| `TestDeposit` | I | Valid deposit 201; zero and other invalid amounts 422; only the valid deposit moved money |
| `TestEntriesPagination` | I | Following the opaque cursors two entries per page returns every entry exactly once, newest first |
| `TestEntriesRejectsBadQueries` | I | A bad `limit` or `cursor` gives `422 invalid_input` |
| `TestTransferEndpoint` | I | The wallet's synchronous transfer rules in order (the second transfer needs the money the first spent); $6 moved exactly once |
| `TestTransferRetryStorm` | I | One transfer sent **20 times at once with the same key**. Exactly one runs; the rest are refused while it runs or get its response replayed byte for byte; a later retry is replayed; $1 moved, not $20. Postgres alone, no Redis cache. |
| `TestGRPCAuth` | I | Over the real server on bufconn: no token or not a token gives `Unauthenticated`; a valid token gives `OK`; someone else's wallet gives `NotFound`. Health checks need no token. |
| `TestGRPCErrors` | I | Errors map to gRPC codes carrying a `BadRequest` field or an `ErrorInfo` reason; a retry with the same key replays and sets `idempotent-replayed: true` |
| `TestQuote` | I | Sell $100 gives €92.15 with a 50¢ fee; buy €50 costs $54.26 with a 28¢ fee; €10 gives $10.85; a cent buys nothing; sell and buy together, same currency, and unknown currency are invalid |
| `TestConvertOnce` | I | Ten conversions of one quote at once: **one** converts, nine get `quote_used`; balances are exact, and every currency still balances |
| `TestConvertRefuses` | I | Someone else's quote doesn't exist to you (`ErrQuoteNotFound`); an expired quote gives `ErrQuoteExpired` |
| `TestTwoEntryConversionIsUnbalanced` | I | A naive two-entry conversion (dollars out, euros in) balances in no currency and the trigger refuses it, which is why conversions post four entries through the `fx` accounts |
| `TestReconcileFindsTampering` | I | A deposit bumped by $10 behind the triggers' back is caught by reconciliation, which names the transaction (all inside a rolled-back transaction) |
| `TestRuntimeRole` | I | Connected as `wallet_app`, Postgres refuses to rewrite the ledger, switch off its triggers, or change the schema |
| `TestStatementPages` | I | More deposits than two statement pages, all with the **same `created_at`**: keyset pagination on `(created_at, id)` returns each once, in order, with a running balance that adds up |
| `TestStatementRecord` | U | CSV amounts use each currency's decimals (USD `15.00`, `-0.05`; JPY `1500`; KWD `1.500`). Cells starting with `=`, `+`, `-`, `@` or tab get a `'` prefix (formula injection); `=` inside text is left alone. |
| `FuzzDecodeCursor` | U/fuzz | `decodeCursor` never panics, and accepts only cursors `encodeCursor` could have written |

### FX arithmetic ([`internal/fx`](../../internal/fx/fx_test.go))

| Test | Kind | Proves |
|---|---|---|
| `TestParseRate` | U | Exact decimal parsing that round-trips; rejects empty, `0`, `-1`, `+1`, `1e3`, `.5`, `1.2.3`, more than 10 decimals, `NaN` |
| `TestConvert` | U | Minor-unit conversion across exponents (USD 2, JPY 0, KWD 3), half-cent rounding down and up, a million dollars in yen without overflow |
| `TestCost` | U | The inverse rounds up to the **cheapest** amount that buys enough: one cent less does not |
| `TestFee` | U | Basis-point fees round up and are never free (1 unit minimum); 0 bps gives 0 |

### Transfer: sagas and risk ([`internal/transfer`](../../internal/transfer))

| Test | Kind | Proves |
|---|---|---|
| `TestTransitions` | U | The state machine allows exactly the legal moves; final states have none |
| `TestSaga` | I | "completes" (hold captured); "insufficient funds" (hold rejected → `failed`); "receiver frozen" (capture rejected → compensate → `reversed`, hold released); "wallet down for a while" (failed steps retried, then completes) |
| `TestSagaResumesAfterCrash` | I | Worker A claims a transfer, places the hold, and dies before recording it. Worker B takes over: the hold is **requested twice, placed once**, and the transfer completes. When A comes back, its version is stale. |
| `TestDenied` | I | A risk `deny` fails the transfer before any money moves |
| `TestReview` | I | "approved" → captured; "rejected" → released; "nobody decides" → `reversed` with `review_timed_out`. A second verdict finds it already decided. |
| `TestReviewAudited` | I | A verdict leaves an `audit_log` row: who decided, what, about which transfer |
| `TestCreateValidation` | I | `POST /v1/transfers`: one valid request, then each field wrong in turn (IDs, same wallet, zero, negative, over $1M, lowercase or missing currency), each a 422 naming that field |
| `TestEngine` | U | From an ordinary $15 transfer: frozen receiver → deny; 5th in ten minutes allow, 6th deny; $2,000.01 in a day → review; Redis down → review; $1,000 → review, $999.99 allow; $300 to a new wallet or to someone new → review, $15 allow; deny wins and every reason is kept |
| `TestVelocity` | I | Counts within the count window, sums within the amount window, drops old entries; another user starts from zero |
| `TestVelocityIsAtomic` | I | Fifty records at once each see a distinct count from 1 to 50 (one Lua script: no read-then-write race) |

### Auth ([`internal/auth`](../../internal/auth))

| Test | Kind | Proves |
|---|---|---|
| `TestPassword` | U | argon2id PHC format with default params; a new salt each time; right password matches either hash; one letter more, other case, or empty does not; another hash format is an error |
| `TestAccessToken` | U | Valid verifies. Refused: expired; header and claims swapped from another token; signed with another key; `alg: none`; HS256 using the public key as the secret; other audience; no expiry; not a JWT. |
| `TestLogin` | I | Right password, and email in capitals (citext), succeed; wrong password and unknown email give the **same** `ErrInvalidCredentials` |
| `TestRefreshRotation` | I | Each refresh rotates and the previous token stops working; logout ends the chain |
| `TestRefreshReuse` | I | A thief reusing a rotated token revokes the **whole family**, including the real client's current token, but the user's other session survives |

### Gateway ([`internal/gateway`](../../internal/gateway))

| Test | Kind | Proves |
|---|---|---|
| `TestFromRPC` | U | gRPC statuses become the right HTTP status and code; a `BadRequest` becomes a 422 with `fields` |
| `TestProxy` | U | The upstream receives the client's request ID and real address in `X-Forwarded-For`; the client gets exactly one `X-Request-ID` back |
| `TestLimiter` | I | A bucket of three: three requests pass, the fourth is refused, a token returns every 20s; each client has its own bucket |
| `TestLimiterIsAtomic` | I | Fifty requests at once ("fifty gateways") on a bucket of ten: exactly ten get a token |
| `BenchmarkProxy` | bench | Throughput and allocations of the proxy path (shared buffer pool) |

### Notification and webhook

| Test | Kind | Proves |
|---|---|---|
| `TestCachedUsers` | U | Many concurrent lookups for two users; once cached, no further lookup reaches auth |
| `TestNotifyOnce` | I | A failed first send leaves no trace (rolled back); the same event delivered three more times sends **one** email, "You sent 15.00 USD" |
| `TestConsume` | I | Through real JetStream: "sends"; "retries until it works"; "dead letter at once when permanent" (SMTP no such mailbox); "dead letter after five deliveries"; a replay after the fix sends once |
| `TestVerify` (`webhook/signature`) | U | Valid; tampered body, wrong secret, and an old message re-sent with a fresh timestamp → `ErrNoMatch`; ten minutes old → `ErrTimestamp`; no headers → `ErrMissingHeaders` |
| `TestWorker` | I | With two quick retries: a receiver that fails twice then works is `succeeded` after 3 attempts; one that never works is `failed` after 3 and stays failed; every delivery is signed and verified |

### Platform ([`internal/platform`](../../internal/platform))

| Test | Kind | Proves |
|---|---|---|
| `TestEnvReportsEveryProblem` | U | Config reports **every** invalid or missing variable in one error |
| `TestProbes` | U | `/healthz` is always 200; `/readyz` is 503 when a check fails ("database down") or while draining |
| `TestError` | U | not found 404, conflict 409, unauthenticated 401, validation 422 `invalid_input`, rule 422 with its code, internal 500 with a generic message that never leaks the cause |
| `TestDecodeJSON` | U | Empty, malformed, wrong type, unknown field, and two values → 400 with a precise message; over 1 MiB → 413 |
| `TestRequestID` | U | Generated when missing, kept when valid, replaced when invalid (e.g. log-injection attempts) |
| `TestAccessLog` | U | One structured line per request with status and size |
| `TestRecover` | U | A panic becomes a JSON 500 |
| `TestChainOrder` | U | `httpx.Chain`'s first middleware is outermost |
| `TestRun` (idempotency) | I | Runs the first time; replays a retry; refuses a different request with the same key; keys are per caller; a failure doesn't burn the key; a duplicate while in progress is refused and never runs |
| `TestNext` (jobs) | U | Slots are `At` past multiples of `Every`, counted from midnight UTC |
| `TestOneLeader` | I | Two electors on one lock: one leads, the other waits, and takes over when the first's replica goes away |
| `TestAllow` (mtls) | U | Internal route for `ops` only: no certificate → handshake refused; another CA → unknown authority; another service's certificate → 403; ops → 200 |
| `TestRelay` | I | Three events publish in order over two batches; a third finds nothing. After a simulated crash between publishing and marking, they publish again, and JetStream's `Nats-Msg-Id` dedup keeps three messages, not six. |
| `TestRelayContinuesTrace` | I | The trace an event was written in arrives in its NATS message headers |
| `TestRetry` (postgres) | U | Works first time; retries a serialization failure and a wrapped deadlock; gives up after `MaxAttempts` (5); never retries other errors |


---

## Fuzzing

```bash
go test -run '^$' -fuzz=FuzzDecodeCursor -fuzztime=60s ./internal/wallet
```

Pagination cursors come back from clients, so any bytes can arrive. The target asserts that decoding never panics and that any cursor it accepts re-encodes to exactly the same string (base64 has several spellings, and `ParseInt` accepts `+` and leading zeros). The corpus lives in [`internal/wallet/testdata/fuzz/FuzzDecodeCursor/`](../../internal/wallet/testdata/fuzz/FuzzDecodeCursor). A crash found by fuzzing is saved there and becomes a permanent regression case on every `go test`.

---

## Benchmarks

```bash
go test -run '^$' -bench=BenchmarkProxy -benchmem -count=10 ./internal/gateway > new.txt
git stash && go test -run '^$' -bench=BenchmarkProxy -benchmem -count=10 ./internal/gateway > old.txt && git stash pop
go tool benchstat old.txt new.txt          # benchstat is a go.mod tool dependency
```

`BenchmarkProxy` sends requests through the gateway's reverse proxy to a service that answers with a small JSON body. It is the benchmark behind the shared 32 KiB `sync.Pool` copy buffer (`bufferPool`).

---

## Load testing

[`loadtest/transfers.js`](../../loadtest/transfers.js) is a k6 script run from the `grafana/k6:2.4.0` image, so there is nothing to install.

```mermaid
flowchart LR
    S["setup: 50 users register, login, open USD wallet, deposit 1000 USD"] --> R["ramping-arrival-rate"]
    R --> A["0 to 30s: 5 up to 40 transfers/s"]
    A --> B["30s to 75s: hold 40/s"]
    B --> C["75s to 90s: down to 0"]
    C --> T{"thresholds"}
    T -->|"pass"| P["exit 0"]
    T -->|"fail"| F["exit non-zero, CI red"]
```

| Setting | Value |
|---|---|
| Model | **Open** (`ramping-arrival-rate`): arrivals don't slow down when the server does, like real traffic |
| VUs | 20 pre-allocated, up to 100 |
| Each iteration | `POST /v1/transfers` of $1.00 between two random users, new `Idempotency-Key` |
| Thresholds | `http_req_failed{name:transfer}` < 1 %, `http_req_duration{name:transfer}` p95 < **200 ms**, p99 < **500 ms**, `checks` > 99 % |
| Summary | Compact custom summary: count, failure %, med, p95, p99, max, and ✓/✗ per threshold |

```bash
make keys certs            # if not done
make loadtest-up           # stack with GATEWAY_IP_LIMIT=1000, TRANSFER_RISK_MAX_COUNT=1000
make loadtest              # k6 against http://host.docker.internal:8080
make sagas                 # latency of the sagas themselves, from the 202 to the final state
```

`make sagas` runs [`loadtest/sagas.sql`](../../loadtest/sagas.sql): per final state, the count and p50/p95/p99 milliseconds from `created_at` to `updated_at` over the last 2 minutes. That is the part a load test of the API never sees, because the API answers 202 straight away.

### Large-history query tests

```bash
# A million-entry, two-year history: a deposit every 2 minutes, 1 in 5 to one busy wallet
W=<a wallet id>
docker compose exec -T postgres psql -U payments -d wallet -v wallet=$W < loadtest/history.sql
# EXPLAIN (ANALYZE, BUFFERS) of the statement's opening balance and first page
docker compose exec -T postgres psql -U payments -d wallet -v wallet=$W < loadtest/statement.sql
```

`history.sql` disables triggers for its one transaction only (`SET LOCAL session_replication_role = replica`), because the deferred balance trigger would check a million rows at COMMIT. The rows balance by construction, and reconciliation verifies them anyway. Expect index-only scans on `entries_account_id_created_at_idx (account_id, created_at, id) INCLUDE (direction, amount)`.

### Report bulkhead test

```bash
sh loadtest/month-end.sh      # 8 parallel trial-balance pulls for 60s, with the ops certificate
```

Run it alongside `make loadtest`. Transfer latency should not move, because reports use their own pool.

---

## Chaos engineering: the game day

[`cmd/chaos`](../../cmd/chaos) is a "game day in a box". It sends a steady stream of transfers the way a careful client would (idempotency keys, retries with full-jitter backoff on 5xx, 429, `request_in_progress` and timeouts). Meanwhile a script crashes services and degrades the network. Afterwards it waits for the system to settle and checks the ledger directly.

```bash
make keys certs
make chaos-up                                         # stack + Toxiproxy in two places
go run ./cmd/chaos -duration 3m -faults chaos/gameday.sh
docker compose exec -T postgres psql -U payments -d transfer < chaos/saga.sql   # the most-retried saga
```

| Flag | Default | Meaning |
|---|---|---|
| `-gateway` | `http://localhost:8080` | API |
| `-customers` | 20 | Customers with $50 each, plus one EUR wallet |
| `-rate` | 20 | Transfers per second |
| `-duration` | 1m | Load duration (use ≥ 3m for the full fault script) |
| `-settle` | 3m | Time allowed to settle afterwards |
| `-faults` | – | Shell script run alongside the load |

Exit codes: `0` when every invariant held, `1` when one failed, `2` when the harness itself couldn't tell (an error).

### The load

- $1.00–$5.00 between random customers, each request with a fresh key, retried with the **same key** for up to 2 minutes.
- 1 in 50 goes to the **EUR wallet**. The wallet holds the money, then refuses the capture (`currency_mismatch`), so the saga must **compensate** and return the money. This exercises the `reversed` path.

### The fault timeline ([`chaos/gameday.sh`](../../chaos/gameday.sh))

```mermaid
gantt
    dateFormat ss
    axisFormat %S
    section Crashes
    wallet killed (15s)          :a1, 10, 15s
    transfer killed (10s)        :a2, 35, 10s
    section Messaging
    NATS stopped (30s)           :a3, 55, 30s
    section Network
    wallet link +2500ms (20s)    :a4, 95, 20s
    wallet link cut (15s)        :a5, 125, 15s
    section Database
    Postgres restart             :a6, 150, 5s
```

| Time (approx.) | Fault | How | What should happen |
|---|---|---|---|
| +10s | Wallet crashes for 15s | `docker compose kill wallet` | Gateway 502 on wallet routes; saga steps retry; idempotent holds |
| +35s | Transfer service crashes for 10s | `docker compose kill transfer` | Gateway 502, client retries with same key; leases expire; another run resumes sagas |
| +55s | NATS down for 30s | `docker compose stop nats` | Money keeps moving; outboxes grow, then drain in order |
| +95s | 2.5s latency to wallet for 20s | Toxiproxy `latency` toxic on `wallet` | Calls hit the 3s deadline; retries with backoff |
| +125s | Wallet link cut for 15s | Toxiproxy `timeout` toxic, `timeout: 0` | Same, harder |
| +150s | Postgres restarts | `docker compose restart postgres` | Everything retries and reconnects; leader re-elected |

### The verdicts

| Promise | Check | Proves |
|---|---|---|
| every request made one transfer | Every key the client sent maps to exactly one row in `transfers`, the one the API returned; counts match | Client retries + `UNIQUE (user_id, idempotency_key)` = exactly-once creation |
| no transfer stuck | Every transfer is `completed`, `failed` or `reversed` | Sagas always finish |
| the ledger agrees with every saga | `completed` ⇒ hold `captured` to the receiver; `reversed` ⇒ hold `released` to the sender; `failed` ⇒ no hold; amounts equal | Saga state and wallet holds never diverge |
| every balance matches its transfers | Each wallet = deposit ± its completed transfers; total = deposits | **No money lost, created, or moved twice** |
| every event delivered | 0 unpublished outbox rows, 0 pending messages on every consumer | The outbox and durable consumers lose nothing |
| the reconciliation finds nothing | The next `reconcile` job run after the checks has 0 discrepancies | The ledger's own invariants hold |

The scoreboard prints ✓/✗ per promise and ends with **"No money lost, made up, or moved twice."** or **"Something doesn't add up."** Progress lines every 5s show sent and retried counts, in-flight/completed/failed/reversed, and the outbox backlog. Fault lines from the script appear in yellow on the same timeline.

```mermaid
flowchart TD
    A["sign up customers"] --> B["load + faults in parallel"]
    B --> C["progress every 5s"]
    B --> D["load done"]
    D --> E["wait to settle: 0 in flight, outboxes empty, consumers caught up"]
    E --> F["verdicts from wallet and transfer DBs"]
    F --> G["wait for next reconciliation run"]
    G --> H["scoreboard, exit code"]
```

---

## Tests in CI

| Job | Command | Docker | Timeout |
|---|---|---|---|
| `test` | `make test` | no | default |
| `integration` | `make test-race` | yes (runner's Docker) | 15 min |
| `loadtest` | compose up + `make loadtest` | yes | 20 min |
| `lint` | vet, staticcheck, `go mod verify`, govulncheck, buf | no | default |

The chaos game day and fuzzing are **not** in CI. Run them before risky changes. See [deployment.md](../operations/deployment.md#cicd-pipeline) for the full pipeline.

---

## Writing a new test

- Pure logic: a table-driven unit test, no `testing.Short()` check needed.
- Touches SQL, Redis or NATS: an integration test. Begin with `if testing.Short() { t.Skip("integration test") }` and use the URL variables set in the package's `TestMain`. Add a `k.Redis()`/`k.NATS()` call there if the package lacks it.
- Isolate data: create new users and wallets per test (UUIDs). For tables that workers claim, use temporary copies on a single connection, as `newSaga`/`newNotifier` do.
- Money code: add a **concurrency** test (`concurrently(n, fn)` pattern) and assert the books balance afterwards (`checkBooks`).
- Run `make test-race` before pushing.

Related: [getting-started.md](getting-started.md) · [runbook.md](../operations/runbook.md) · [reliability patterns](../architecture/reliability.md)
