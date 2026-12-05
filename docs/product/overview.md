# Product overview

Payments is a multi-currency wallet and payments platform. Customers sign up, open wallets in US dollars, euros, pounds or yen, fund them, send money to each other, and convert between currencies. Merchants hear about every transfer through signed webhooks. A risk team reviews transfers that look unusual, and a finance team pulls statements and a trial balance from a double-entry ledger that is reconciled against itself every day. Underneath, it is six Go services, PostgreSQL, Redis and NATS JetStream, built so that no request, crash, retry or network fault can lose a cent, invent one, or move one twice.

## Contents

- [The problem](#the-problem)
- [Why Payments exists](#why-payments-exists)
- [Who it is for](#who-it-is-for)
- [Core use cases](#core-use-cases)
- [Capability map](#capability-map)
- [Product principles](#product-principles)
- [What Payments is not](#what-payments-is-not)
- [Where to go next](#where-to-go-next)

## The problem

Moving money looks simple: subtract from one balance, add to another. In a real system, almost everything that can go wrong does:

- **Clients retry.** A phone loses signal after sending "pay Bob $15". Did it happen? The only safe thing the client can do is send it again, and the server must not pay Bob twice.
- **Processes crash in the middle.** A transfer that has taken money from Alice but not yet given it to Bob must neither vanish nor stall forever.
- **Services and networks fail independently.** The wallet can be down while the transfer service is up; NATS can be down while Postgres is up. Each step must survive the others.
- **Concurrency corrupts balances.** Two transfers out of the same wallet at the same moment can both see enough money, and overdraw it.
- **Floating point loses money.** `0.1 + 0.2` is not `0.3`, and a rounding error times a million dollars is real money.
- **History gets rewritten.** A balance stored in a column can be updated by a bug or a person, and nobody can tell what it should have been.
- **Fraud.** Bursts of transfers, unusually large amounts and payments to brand-new wallets need a second look before money moves.
- **Everybody else needs to know.** Customers expect an email, merchants expect a webhook, finance expects reports that add up.

## Why Payments exists

Payments is a reference implementation of a payments backend that takes these problems seriously, end to end, in code you can read in an afternoon per service. Every answer is in the code, and the code explains why:

| Problem | How Payments answers it |
|---|---|
| Retries | Every money-moving request carries an `Idempotency-Key`; a retry replays the first answer byte for byte ([idempotency](../../internal/platform/idempotency/store.go)). |
| Crashes mid-transfer | Transfers are sagas whose state lives in Postgres; any replica resumes them after a crash ([saga](../../internal/transfer/saga.go)). |
| Independent failures | Steps are retried with backoff; events wait in a transactional outbox until NATS is back ([outbox relay](../../internal/platform/outbox/relay.go)). |
| Concurrency | Row locks taken in a fixed order, so transfers serialize per wallet and never deadlock ([transfer](../../internal/wallet/transfer.go)). |
| Floating point | Money is `int64` minor units; FX rates are fixed-point integers with ten decimals ([fx](../../internal/fx/rate.go)). |
| Rewritten history | An append-only double-entry ledger; balances are derived from entries, and the database refuses unbalanced transactions ([schema](../../db/wallet/migrations/000001_init_ledger.up.sql)). |
| Fraud | A rule engine screens every transfer, holds suspicious ones for a human reviewer, and records why ([risk](../../internal/transfer/risk/rules.go)). |
| Telling everyone | Events drive email notifications and signed, retried webhooks ([notification](../../internal/notification/), [webhook](../../internal/webhook/)). |
| Proving it adds up | A daily, leader-elected reconciliation checks the ledger's invariants; a chaos harness proves them under failure ([reconcile](../../internal/wallet/reconcile.go), [chaos](../../cmd/chaos/main.go)). |

## Who it is for

| Persona | What they do with Payments | Where they touch it |
|---|---|---|
| **Customer** (end user) | Registers, logs in, opens wallets, deposits, pays other customers, converts currency, downloads statements, receives emails. | Public REST API through the gateway on port 8080. |
| **Merchant / integrator** | Registers webhook endpoints, receives signed `transfer.*` events, verifies them, replays failed deliveries. | `/v1/webhooks/*` routes; their own HTTPS receiver (example: [`cmd/webhook-receiver`](../../cmd/webhook-receiver/main.go)). |
| **Risk reviewer** | Approves or rejects transfers held for review, with a mandatory note. Must hold the `reviewer` role. | Transfer service's internal port 9083, through ops tooling over mTLS. |
| **Finance** | Pulls the trial balance at the end of a day, reads statements, reads reconciliation results. | Wallet's internal port 9091 over mTLS; `make reconciliation`. |
| **Operator / SRE** | Deploys, scales, monitors, replays dead letters, profiles, runs game days. | Docker Compose, kind + Helm, Grafana, Jaeger, Prometheus, `make` targets, `cmd/chaos`. |
| **Engineer** | Builds on the platform, adds services, events and rules. | The codebase; [getting started](../development/getting-started.md). |

## Core use cases

1. **Sign up and sign in.** Register with an email and a 12-to-128-character password; log in for a 15-minute access token and a 30-day rotating refresh token.
2. **Open a wallet.** One wallet per currency per customer, in any currency with a settlement account: EUR, GBP, JPY or USD.
3. **Fund a wallet.** A deposit moves money from the platform's settlement account (money held at the bank) into the wallet, once per idempotency key.
4. **Pay someone.** `POST /v1/transfers` answers `202 Accepted` at once; a saga screens the transfer for risk, holds the money, and captures it into the receiver's wallet, or gives it back.
5. **Get reviewed.** A large or unusual transfer is held, and waits up to 24 hours for a reviewer's verdict before it is returned automatically.
6. **Convert currency.** Ask for a quote (sell X dollars, or buy Y euros), see the rate and the fee, and take it within 30 seconds, exactly once.
7. **Hear about it.** The sender and the receiver get emails; the merchant's server gets a signed webhook.
8. **Account for it.** Download a CSV statement for up to a year; finance downloads the trial balance; the reconciliation reports any discrepancy.

### Who talks to what

```mermaid
flowchart LR
    C(["Customer"])
    M(["Merchant server"])
    R(["Risk reviewer"])
    F(["Finance"])
    O(["Operator"])
    subgraph P["Payments"]
        GW["Gateway :8080"]
        TR["Transfer service"]
        WA["Wallet service"]
        NO["Notification service"]
        WH["Webhook service"]
    end
    MAIL[("Email inbox")]
    C -->|"REST + JWT"| GW
    M -->|"manage endpoints, REST + JWT"| GW
    WH -->|"signed POST"| M
    NO -->|"SMTP"| MAIL
    MAIL --> C
    R -->|"mTLS ops tool + reviewer JWT, :9083"| TR
    F -->|"mTLS ops tool, :9091"| WA
    O -->|"Grafana, Jaeger, make targets"| GW
```

### A customer's journey

```mermaid
journey
    title Alice pays Bob fifteen dollars
    section Get started
      Register: 4: Alice
      Log in: 5: Alice
      Open a USD wallet: 5: Alice
      Deposit 50 dollars: 5: Alice
    section Pay
      POST a transfer, get 202: 5: Alice
      Risk screening allows it: 5: Payments
      Money held, then captured: 5: Payments
    section Hear about it
      Email to Alice, you sent 15.00 USD: 4: Alice
      Email to Bob, you received 15.00 USD: 5: Bob
      Signed webhook to Bob's shop: 5: Merchant
    section Account for it
      Download CSV statement: 4: Alice
      Nightly reconciliation finds nothing: 5: Finance
```

### The life of a dollar

Every dollar in a customer's wallet has a matching dollar somewhere else in the ledger. This is the path one deposit and one transfer take through the system's accounts:

```mermaid
flowchart LR
    BANK["settlement USD"]
    A["Alice's USD wallet"]
    H["holds USD, system account"]
    B["Bob's USD wallet"]
    BANK -->|"1. deposit 50.00, debit settlement, credit Alice"| A
    A -->|"2. hold 15.00, debit Alice, credit holds"| H
    H -->|"3a. capture 15.00, debit holds, credit Bob"| B
    H -.->|"3b. or release 15.00, debit holds, credit Alice"| A
```

After step 3a: settlement shows 50.00 owed out, Alice 35.00, holds 0.00, Bob 15.00. Debits equal credits, and the reconciliation checks that they always do. See [the ledger](../data/ledger.md) for the full chart of accounts.

## Capability map

```mermaid
flowchart TB
    subgraph Customers["Customer-facing"]
        ID["Identity and sessions"]
        WAL["Wallets, open, balance, entries"]
        DEP["Deposits"]
        TRF["Transfers, async sagas"]
        FX["FX, quotes and conversions"]
        STM["Statements, CSV"]
    end
    subgraph Merchants["Integrator-facing"]
        WHE["Webhook endpoints"]
        WHD["Signed deliveries"]
    end
    subgraph Back["Back office"]
        RISK["Risk screening"]
        REV["Manual review"]
        TB["Trial balance"]
        REC["Daily reconciliation"]
        AUD["Audit log"]
    end
    subgraph Core["Platform core"]
        LED["Double-entry ledger"]
        IDEM["Idempotency"]
        OUT["Outbox and events"]
        NOTE["Email notifications"]
    end
    subgraph Ops["Operations"]
        OBS["Tracing, metrics, logs"]
        SEC["mTLS, JWT, RBAC"]
        DEPLOY["Compose, Helm, CI"]
        CHAOS["Load and chaos testing"]
    end
    WAL --> LED
    DEP --> LED
    FX --> LED
    TRF --> RISK
    RISK --> REV
    TRF --> LED
    LED --> OUT
    TRF --> OUT
    OUT --> NOTE
    OUT --> WHD
    WHE --> WHD
    LED --> TB
    LED --> REC
    REV --> AUD
    DEP --> IDEM
    FX --> IDEM
    STM --> LED
```

## Product principles

These principles are stated in the code's own comments, and every feature follows them.

1. **Money is an integer, and never travels without its currency.** Amounts are `int64` minor units (`1050` is 10.50 USD). A deposit must name its currency, "so 500 can never quietly become 500 yen in a dollar wallet" ([service.go](../../internal/wallet/service.go)).
2. **Never lose a cent, never invent one.** Every movement is a balanced double-entry transaction, checked by Postgres at commit. Rounding always favors the books: what a customer gets rounds down, what they pay rounds up ([convert.go](../../internal/fx/convert.go)).
3. **History is append-only.** Ledger rows cannot be updated or deleted, by triggers and by database grants; mistakes are corrected with a reversing transaction.
4. **Exactly once, from the client's point of view.** At-least-once delivery inside, idempotency everywhere it matters: idempotency keys, hold IDs equal to transfer IDs, `Nats-Msg-Id` deduplication, `ON CONFLICT DO NOTHING` consumers.
5. **Never fail open with money.** If the velocity counters in Redis are unreachable, transfers go to review rather than straight through ([screen.go](../../internal/transfer/screen.go)). Where only convenience is at stake, fail open: a Redis outage costs the gateway its rate limits, not the API.
6. **Other people's things do not exist.** Asking for someone else's wallet, transfer, endpoint or delivery returns `404`, never `403`, so IDs leak nothing.
7. **Be explainable.** Every risk decision records its reasons; every saga step is written to `transfer_steps`; every review verdict is written to an insert-only `audit_log`.
8. **Every hop is authenticated.** Users by Ed25519-signed JWTs; services by certificates naming them, checked per RPC.
9. **Observable by default.** One trace follows a transfer from the HTTP request, through the outbox, NATS and every saga step, to the email and the webhook.

## What Payments is not

Be clear about scope before you build on it:

- **Not connected to real money.** There are no bank rails, card networks, ACH, SEPA or payouts. A deposit is a ledger posting from an internal `settlement` account; there is no withdrawal feature.
- **No real exchange rates.** FX uses built-in development rates from [`devrates.json`](../../internal/fx/devrates.json). In `APP_ENV=production` the service refuses to start the wallet or transfer service until a real `fx.Provider` is configured.
- **Not a card processor or PSP.** No PCI scope, no tokenization, no 3-D Secure.
- **No KYC/AML integration.** Risk rules are in-house heuristics; there is no identity verification or sanctions screening.
- **No customer-facing UI.** It is an API; CORS is configured for a browser app at `http://localhost:5173` by default, but no app ships here.
- **No admin API for roles or freezing.** The `reviewer` role is granted by an administrator in SQL, and the `frozen` flag on wallets has no API to set it.
- **Not multi-region.** One Postgres, one NATS, one Redis per environment in the provided manifests.

## Where to go next

- [Feature catalog](features.md): every feature, its limits and defaults, and where it lives.
- [Architecture overview](../architecture/overview.md): services, data stores, and how they talk.
- [End-to-end flows](../architecture/flows.md): sequence diagrams for every user journey.
- [Getting started](../development/getting-started.md): run it on your machine.
