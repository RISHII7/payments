# The Ledger

Every cent in Payments lives in a double-entry ledger in the wallet service's database. Money is never "set" on an account: it moves in **transactions**, each a group of **entries** whose debits equal their credits in every currency, and an account's balance is always computed from its entries. PostgreSQL itself refuses an unbalanced transaction at `COMMIT`, refuses any change to a posted entry, and the wallet's database role is not even allowed to try. This document explains the model for engineers who have never done bookkeeping, shows the exact postings for every money movement, and covers locking, rounding, reconciliation, reports and statements.

## Contents

- [Why double entry](#why-double-entry)
- [Vocabulary](#vocabulary)
- [Chart of accounts](#chart-of-accounts)
- [Balances are derived](#balances-are-derived)
- [Guarantees enforced by the database](#guarantees-enforced-by-the-database)
- [Posting recipes](#posting-recipes)
  - [Deposit](#deposit)
  - [Direct wallet transfer](#direct-wallet-transfer)
  - [Saga transfer: hold, capture, release](#saga-transfer-hold-capture-release)
  - [FX conversion](#fx-conversion)
- [Worked example: a day in the ledger](#worked-example-a-day-in-the-ledger)
- [Concurrency and locking](#concurrency-and-locking)
- [Money arithmetic and rounding](#money-arithmetic-and-rounding)
- [Reconciliation](#reconciliation)
- [Trial balance report](#trial-balance-report)
- [Statements](#statements)
- [Entry history API](#entry-history-api)
- [Limits and known gaps](#limits-and-known-gaps)

Schema details are in [data-model.md](data-model.md#wallet-database). The services that use the ledger are described in [../services/wallet.md](../services/wallet.md) and [../services/transfer.md](../services/transfer.md).

---

## Why double entry

A single `balance` column can be overwritten, double-incremented by a race, or silently drift. Double entry replaces it with an append-only journal where every movement records **both** where money came from and where it went:

```mermaid
flowchart LR
    subgraph Single["Single balance column"]
        B1["UPDATE wallets SET balance = balance + 500"]
        B1 --> Q1["Where did the 500 come from?, Unknown"]
    end
    subgraph Double["Double entry"]
        T["transaction: deposit"]
        T --> E1["debit settlement USD 500"]
        T --> E2["credit Alice USD wallet 500"]
        E1 --> Q2["sum of debits = sum of credits, checked at COMMIT"]
        E2 --> Q2
    end
```

Consequences that Payments relies on:

| Property | How it follows |
|---|---|
| Money can't appear or vanish | Every transaction sums to zero per currency; so does the whole ledger. |
| Full audit trail | Entries are never updated or deleted. Mistakes are fixed with a reversing transaction. |
| Balances at any moment | Sum entries up to that moment (statements, trial balance). |
| Independent verification | The reconciliation job re-checks every invariant from raw entries daily. |

## Vocabulary

| Term | Meaning here | Table |
|---|---|---|
| **Account** | Anything that holds money: a customer wallet or a system account. One currency each. | `accounts` |
| **Transaction** | One movement of money; a journal row with a `description`. | `transactions` |
| **Entry** / posting | One line of a transaction: `direction` (`debit` or `credit`), positive `amount`, `currency`, account. | `entries` |
| **Normal balance** | The direction that *increases* an account's balance. | `accounts.normal_balance` |
| **Minor units** | Integer amounts in the smallest unit of a currency: cents for USD, yen for JPY. Never floats. | everywhere |
| **Hold** | Money moved out of a wallet into the `holds` account, waiting for a saga to capture or release it. | `holds` |

The Go representation is [`Posting`](../../internal/wallet/ledger.go) and [`NewTransaction`](../../internal/wallet/ledger.go); `Money{Amount int64, Currency string}` is the API representation (see [`service.go`](../../internal/wallet/service.go)).

## Chart of accounts

```mermaid
flowchart TB
    subgraph Customer["Customer accounts, kind = wallet"]
        W["customer wallet, normal credit"]
    end
    subgraph System["System accounts, kind = system, one per currency"]
        S["settlement, normal debit"]
        H["holds, normal credit"]
        F["fx, normal credit"]
        FF["fx_fees, normal credit"]
    end
    S -- "deposit" --> W
    W -- "hold" --> H
    H -- "capture or release" --> W
    W -- "sell currency" --> F
    F -- "buy currency" --> W
    W -- "fee" --> FF
```

| Account | `kind` | `normal_balance` | Currencies | Seeded by | Balance means |
|---|---|---|---|---|---|
| Customer wallet (`"<CUR> wallet"`) | `wallet` | `credit` | any supported | `CreateWallet` | What we owe the customer. Must never be negative. |
| `settlement` | `system` | `debit` | EUR, GBP, JPY, USD | wallet `000002` | Money held at our bank for deposits. Grows with every deposit. |
| `holds` | `system` | `credit` | EUR, GBP, JPY, USD | wallet `000005` | Sum of open holds. Reconciled against the `holds` table. |
| `fx` | `system` | `credit` | EUR, GBP, JPY, USD | wallet `000007` | Positive: we took in more of the currency than we paid out; negative: we paid out more. Can legitimately be negative. |
| `fx_fees` | `system` | `credit` | EUR, GBP, JPY, USD | wallet `000007` | Fees earned in that currency. |

A currency is **supported for wallets** when a `settlement` account exists for it, and **quotable** when an `fx` account exists for it. Today that is EUR, GBP, JPY and USD. ([`internal/fx/convert.go`](../../internal/fx/convert.go) also knows `KWD`'s exponent, but there are no KWD accounts, so KWD wallets and quotes are refused.)

## Balances are derived

There is no balance column. The `account_balances` view computes it:

```sql
balance = Σ (amount if entry.direction = account.normal_balance else −amount)
```

```mermaid
flowchart LR
    E["entries for account A"] --> D{"direction =, normal_balance?"}
    D -- yes --> P["+ amount"]
    D -- no --> N["− amount"]
    P --> S["sum, coalesce 0"]
    N --> S
    S --> V["account_balances.balance"]
```

| Account (normal side) | A credit of 100 | A debit of 100 |
|---|---|---|
| Customer wallet (credit) | +100 | −100 |
| `settlement` (debit) | −100 | +100 |
| `holds` (credit) | +100 | −100 |
| `fx` / `fx_fees` (credit) | +100 | −100 |

Balance reads use `GetAccountBalance` (whole history) or `BalanceBefore` (up to a moment, served by the covering index `entries_account_id_created_at_idx`).

## Guarantees enforced by the database

```mermaid
flowchart TB
    subgraph Insert["INSERT a transaction and its entries"]
        I1["CHECK amount > 0"]
        I2["composite FK: entry currency = account currency"]
    end
    subgraph Commit["COMMIT"]
        C1["deferred balance triggers run"]
        C2{"has entries and Σdebit = Σcredit per currency?"}
        C1 --> C2
        C2 -- no --> R["check_violation, full rollback"]
        C2 -- yes --> OK["committed"]
    end
    subgraph After["Afterwards"]
        A1["UPDATE or DELETE entries / transactions"] --> A2["forbid_ledger_changes trigger raises"]
        A1 --> A3["wallet_app lacks UPDATE and DELETE"]
    end
    I1 --> I2
    I2 --> C1
```

| Guarantee | Mechanism | Source |
|---|---|---|
| Every amount is positive | `CHECK (amount > 0)` on `entries` | `000001_init_ledger.up.sql` |
| Entry currency = account currency | Composite FK `(account_id, currency) → accounts (id, currency)` | `000001` |
| A transaction has at least one entry | `check_transaction_balanced()` | `000001` |
| Debits = credits **per currency** | `check_transaction_balanced()`, `CONSTRAINT TRIGGER … DEFERRABLE INITIALLY DEFERRED` on both tables, so it runs at `COMMIT` after all entries exist | `000001` |
| Posted history is immutable | `transactions_append_only`, `entries_append_only` triggers | `000001` |
| … even if triggers were disabled | `REVOKE UPDATE, DELETE ON transactions, entries FROM wallet_app` | `000009_append_only.up.sql` |
| One wallet per owner per currency | Partial unique index `accounts_wallet_owner_currency_idx` | `000002` |
| A hold settles once | `SettleHold … WHERE status = 'held'`, `CHECK ((status = 'held') = (settle_tx_id IS NULL))` | `000005`, `holds.sql` |
| A quote converts once | `fx_quotes.transaction_id UNIQUE` + row lock | `000007`, `fx.sql` |

Tests: [`TestPostTransactionRejectsUnbalanced`](../../internal/wallet/store_test.go), [`TestTwoEntryConversionIsUnbalanced`](../../internal/wallet/fx_test.go) (a conversion with only two entries spans two currencies and is refused), [`TestRuntimeRole`](../../internal/wallet/role_test.go).

---

## Posting recipes

All recipes run inside one database transaction through `Store.inTx` ([`ledger.go`](../../internal/wallet/ledger.go)), together with any outbox event they emit, so the money and the event commit together or not at all. When called through an idempotent API, the same transaction also completes the idempotency key.

### Deposit

Money arrives from outside (for example a bank transfer) into a customer wallet. Code: [`Service.Deposit`](../../internal/wallet/service.go) → [`Store.Deposit`](../../internal/wallet/ledger.go).

```mermaid
flowchart LR
    S["settlement USD, DEBIT 5000"] -- "$50.00" --> W["Alice USD wallet, CREDIT 5000"]
```

| # | Account | Debit | Credit | Effect on balance |
|---|---|---:|---:|---|
| 1 | `settlement` (USD) | 5000 | | settlement +5000 |
| 2 | Alice USD wallet | | 5000 | wallet +5000 |
| | **Total USD** | **5000** | **5000** | |

- `description`: `deposit`. Event: `wallet.deposit.completed.v1` (aggregate: the wallet).
- Checks before posting: `0 < amount ≤ 100,000,000`; wallet exists and is the caller's; `amount.currency` must equal the wallet's currency (so 500 can never become 500 yen in a dollar wallet).
- No row lock: crediting a wallet can't overdraw anything.

### Direct wallet transfer

Synchronous wallet-to-wallet transfer, both in one currency. Code: [`Service.Transfer`](../../internal/wallet/service.go) → [`Store.Transfer`](../../internal/wallet/transfer.go). Exposed as `POST /v1/transfers` on the **wallet service itself** and the `WalletService.Transfer` RPC. The public gateway routes `POST /v1/transfers` to the **transfer saga service** instead, which uses holds (next section).

```mermaid
flowchart LR
    A["Alice USD wallet, DEBIT 1500"] -- "$15.00" --> B["Bob USD wallet, CREDIT 1500"]
```

| # | Account | Debit | Credit |
|---|---|---:|---:|
| 1 | Alice USD wallet | 1500 | |
| 2 | Bob USD wallet | | 1500 |

Steps inside the transaction:

```mermaid
sequenceDiagram
    participant S as Store.Transfer
    participant PG as Postgres
    S->>PG: BEGIN ISOLATION LEVEL READ COMMITTED
    S->>PG: LockAccount lower UUID, FOR UPDATE
    S->>PG: LockAccount higher UUID, FOR UPDATE
    S->>PG: GetAccountBalance sender
    alt balance < amount
        S-->>S: ErrInsufficientFunds, ROLLBACK
    else
        S->>PG: INSERT transactions "transfer"
        S->>PG: INSERT entries debit sender, credit receiver
        S->>PG: INSERT outbox wallet.transfer.completed.v1
        S->>PG: COMMIT, deferred balance check runs
    end
```

Validation: sender must be the caller's wallet; receiver can be anyone's wallet; different wallets; same currency; amount currency matches.

### Saga transfer: hold, capture, release

The transfer service never posts entries itself; it calls the wallet's `HoldService` over gRPC, using the **transfer ID as the hold ID**, which makes every call idempotent. Code: [`holds.go`](../../internal/wallet/holds.go).

```mermaid
stateDiagram-v2
    [*] --> held: Hold, wallet to holds
    held --> captured: Capture, holds to receiver
    held --> released: Release, holds back to sender
    captured --> [*]
    released --> [*]
```

**1. Hold** — `Store.PlaceHold`: lock the sender's wallet, check balance, move money into `holds`.

```mermaid
flowchart LR
    A["Alice USD wallet, DEBIT 1500"] --> H["holds USD, CREDIT 1500"]
```

| # | Account | Debit | Credit |
|---|---|---:|---:|
| 1 | Alice USD wallet | 1500 | |
| 2 | `holds` (USD) | | 1500 |

`description`: `hold`. No event. Calling `Hold` again with the same ID and terms does nothing; with different wallet or amount it returns `conflict`.

**2a. Capture** — `Store.SettleHold(id, &receiver)`: lock the hold row, pay the receiver.

```mermaid
flowchart LR
    H["holds USD, DEBIT 1500"] --> B["Bob USD wallet, CREDIT 1500"]
```

| # | Account | Debit | Credit |
|---|---|---:|---:|
| 1 | `holds` (USD) | 1500 | |
| 2 | Bob USD wallet | | 1500 |

`description`: `hold captured`. Event: `wallet.transfer.completed.v1` (aggregate: sender's wallet; `from` = sender, `to` = receiver). Refused with `currency_mismatch` if the receiver's currency differs, `wallet_frozen` if the receiver is frozen.

**2b. Release** — `Store.SettleHold(id, nil)`: give the money back.

| # | Account | Debit | Credit |
|---|---|---:|---:|
| 1 | `holds` (USD) | 1500 | |
| 2 | Alice USD wallet | | 1500 |

`description`: `hold released`. No event. A release always works, even into a frozen wallet.

Repeating a capture to the same receiver, or a release, after it already happened returns the hold unchanged (idempotent). Trying the *other* settlement returns `hold_settled`.

Net effect of a completed saga: Alice −1500, Bob +1500, `holds` back to where it was. Net effect of a reversed saga: nothing (Alice −1500 then +1500).

### FX conversion

A customer sells one currency for another, between their own two wallets, at a quoted price. Code: [`fx.go`](../../internal/wallet/fx.go), arithmetic in [`internal/fx`](../../internal/fx).

```mermaid
sequenceDiagram
    participant C as Client
    participant W as Wallet service
    participant PG as Postgres
    C->>W: POST /v1/fx/quotes from USD to EUR sell_amount 10000
    W->>W: rate USD/EUR = 0.9215 from fx.Provider
    W->>W: buy = Convert 10000 rounding Down = 9215
    W->>W: fee = Fee 10000, 50 bps = 50
    W->>PG: INSERT fx_quotes, expires now + 30s
    W-->>C: 201 quote id, sell, buy, fee, rate, expires_at
    C->>W: POST /v1/fx/conversions quote_id, Idempotency-Key
    W->>PG: LockQuote FOR UPDATE, check unused and not expired
    W->>PG: find owner's USD and EUR wallets, lock both in order
    W->>PG: check USD balance >= 10000 + 50
    W->>PG: INSERT 6 entries, UseQuote, outbox conversion.completed
    W-->>C: 201 quote with transaction_id
```

Postings, four always plus two when there is a fee. **Each currency balances on its own**; that is why a conversion can't be two entries.

```mermaid
flowchart LR
    subgraph USD["USD balances by itself"]
        AU["Alice USD wallet, DEBIT 10000 + DEBIT 50"]
        FU["fx USD, CREDIT 10000"]
        FE["fx_fees USD, CREDIT 50"]
        AU --> FU
        AU --> FE
    end
    subgraph EUR["EUR balances by itself"]
        FX["fx EUR, DEBIT 9215"]
        AE["Alice EUR wallet, CREDIT 9215"]
        FX --> AE
    end
```

| # | Account | Currency | Debit | Credit |
|---|---|---|---:|---:|
| 1 | Alice USD wallet | USD | 10000 | |
| 2 | `fx` | USD | | 10000 |
| 3 | `fx` | EUR | 9215 | |
| 4 | Alice EUR wallet | EUR | | 9215 |
| 5 | Alice USD wallet (fee) | USD | 50 | |
| 6 | `fx_fees` | USD | | 50 |
| | **USD total** | | **10050** | **10050** |
| | **EUR total** | | **9215** | **9215** |

`description`: `fx conversion`. Event: `wallet.conversion.completed.v1` (aggregate: the sell wallet).

Rules (from [`Service.Quote`](../../internal/wallet/fx.go) and [`Store.Convert`](../../internal/wallet/fx.go)):

| Rule | Error |
|---|---|
| `from` and `to` must have `fx` accounts | `422 invalid_input` (`unsupported currency`) |
| `from ≠ to` | `422 invalid_input` |
| exactly one of `sell_amount`, `buy_amount` | `422 invalid_input` |
| amounts within `0..100,000,000` | `422 invalid_input` |
| the result must buy something (`buy > 0`) and cost at most `MaxAmount` | `422 invalid_input` |
| quote exists and belongs to the caller | `404 not_found` |
| quote not used | `422 quote_used` |
| quote not expired (`expires_at <= now()` by the database clock) | `422 quote_expired` |
| caller has a wallet in each currency | `422 wallet_required` |
| neither wallet frozen | `422 wallet_frozen` |
| sell wallet covers `sell_amount + fee` | `422 insufficient_funds` |

Quote TTL: `WALLET_FX_QUOTE_TTL` (default `30s`). Fee: `WALLET_FX_FEE_BPS` (default `50`, i.e. 0.50%, max 1000). Rates: `fx.DevRates` from [`devrates.json`](../../internal/fx/devrates.json), refused when `APP_ENV=production` (see [Limits](#limits-and-known-gaps)).

---

## Worked example: a day in the ledger

Alice deposits $500, pays Bob $25 through a saga, converts $100 to euros. Starting from an empty ledger:

| Step | Transaction | USD entries | EUR entries |
|---|---|---|---|
| 1 | `deposit` | settlement Dr 50000 · Alice USD Cr 50000 | |
| 2 | `hold` | Alice USD Dr 2500 · holds Cr 2500 | |
| 3 | `hold captured` | holds Dr 2500 · Bob USD Cr 2500 | |
| 4 | `fx conversion` | Alice USD Dr 10000 · fx Cr 10000 · Alice USD Dr 50 · fx_fees Cr 50 | fx Dr 9215 · Alice EUR Cr 9215 |

Resulting balances (from `account_balances`):

| Account | Balance | Reading |
|---|---:|---|
| `settlement` USD | 50000 | $500 at the bank |
| Alice USD wallet | 37450 | 50000 − 2500 − 10000 − 50 |
| Bob USD wallet | 2500 | |
| `holds` USD | 0 | no open holds |
| `fx` USD | 10000 | the house took in $100 |
| `fx_fees` USD | 50 | $0.50 earned |
| `fx` EUR | −9215 | the house paid out €92.15 |
| Alice EUR wallet | 9215 | |

Every column of debits equals credits per currency: USD 65050 = 65050, EUR 9215 = 9215 (see the [trial balance](#trial-balance-report) for the same day).

---

## Concurrency and locking

```mermaid
flowchart TB
    R["request"] --> TX["BEGIN READ COMMITTED"]
    TX --> L{"operation"}
    L -- "Transfer, Convert" --> LO["lockInOrder: lower UUID first"]
    L -- "PlaceHold" --> L1["lock sender wallet"]
    L -- "SettleHold" --> LH["lock hold row FOR UPDATE"]
    L -- "Convert" --> LQ["lock quote row FOR UPDATE first"]
    L -- "Deposit" --> NL["no lock: credit only"]
    LO --> BAL["read balance, it can't change under us"]
    L1 --> BAL
    BAL --> POST["insert entries + outbox"]
    LH --> POST
    NL --> POST
    POST --> C["COMMIT"]
    C -- "40001 or 40P01" --> RETRY["postgres.Retry, 5 attempts, jitter"]
    RETRY --> TX
```

| Technique | Where | Why |
|---|---|---|
| `SELECT … FOR UPDATE` on account rows (`LockAccount`) | `Transfer`, `PlaceHold`, `Convert` | Another movement on the same account waits until we commit, so the balance we checked stays true. |
| Lock in a global order: `bytes.Compare` of the UUIDs (`lockInOrder`) | `Transfer`, `Convert` | Two transfers A→B and B→A can never each hold the lock the other wants: no deadlocks. |
| `READ COMMITTED` requested explicitly (`pgx.TxOptions{IsoLevel: pgx.ReadCommitted}`) | `Store.tryTx`, `idempotency.Store.attempt` | Each statement sees work committed before it started, including the transfer we just waited for. A different server default can't silently break that. |
| `postgres.Retry` on `40001 serialization_failure` and `40P01 deadlock_detected` | `Store.inTx`, idempotent runs | Both mean nothing happened; safe to run the whole transaction again. `MaxAttempts = 5`. |
| Optional caller transaction (`Store.WithTx`) | Idempotent HTTP/gRPC handlers | The ledger work, the outbox event and the idempotency key's completion commit together. |

Proven by [`TestConcurrentTransfersConserveMoney`](../../internal/wallet/transfer_test.go), [`TestBooksBalanceUnderLoad`](../../internal/wallet/books_test.go), [`TestTransferCannotOverdraw`](../../internal/wallet/transfer_test.go), [`TestTransferRetryStorm`](../../internal/wallet/http_test.go), [`TestConvertOnce`](../../internal/wallet/fx_test.go), and end to end by the [chaos game day](../development/testing.md).

## Money arithmetic and rounding

All amounts are `int64` minor units. Rates are `fx.Rate`, an `int64` of ten-billionths (`RateDecimals = 10`): `0.9215` is `9_215_000_000`. Rates travel in JSON as strings (`"0.9215"`) because most JSON readers turn numbers into floats. No float ever touches money.

Currency exponents ([`convert.go`](../../internal/fx/convert.go)):

| Currency | Minor units per major | Example: 1500 minor units |
|---|---:|---|
| `USD` | 100 | 15.00 |
| `EUR` | 100 | 15.00 |
| `GBP` | 100 | 15.00 |
| `JPY` | 1 | 1500 |
| `KWD` | 1000 | 1.500 (exponent only; no KWD accounts) |

Conversion formula, computed with `math/big` to avoid `int64` overflow (a million dollars in cents times a rate in ten-billionths already exceeds `int64`):

```
to_minor = from_minor × rate × 10^(to_exp) ÷ 10^(10 + from_exp)
```

| Function | Rounds | Used for | Example |
|---|---|---|---|
| `fx.Convert(…, fx.Down)` | down | What we pay out (`buy_amount` from `sell_amount`) | 1000 ¢ USD → EUR @ 0.9215 = 921.5 → **921** |
| `fx.Convert(…, fx.Up)` | up | Risk screening converts amounts to US cents, rounding up | |
| `fx.Cost` | up | What we charge (`sell_amount` for a wanted `buy_amount`): the smallest amount that `Convert(Down)` turns into at least the target | buy €50.00 @ 0.9215 → 5425.94 → **5426** ¢ |
| `fx.Fee(amount, bps)` | up: `(amount × bps + 9999) / 10000` | Conversion fee | 50 bps of 5426 = 27.13 → **28**; of 1 → **1** (never free) |
| `fx.Format` | exact | CSV statements, trial balance | −5 USD → `-0.05` |

The fraction of a cent between rounding down for payouts and up for charges is never given away. Tested in [`fx_test.go`](../../internal/fx/fx_test.go).

`MaxAmount = 100_000_000` minor units caps any single deposit, transfer, hold or quote: $1,000,000, or ¥100,000,000. It catches typos and keeps sums far from overflow.

---

## Reconciliation

A scheduled job re-verifies the ledger's invariants from raw data. Code: [`reconcile.go`](../../internal/wallet/reconcile.go), scheduler in [`internal/platform/jobs`](../../internal/platform/jobs).

```mermaid
sequenceDiagram
    participant E as "Elector, every wallet replica"
    participant PG as Postgres
    participant R as Runner, leader only
    participant J as ReconcileJob
    E->>PG: pg_advisory_lock hashtext wallet-jobs, on its own connection
    PG-->>E: granted to one replica
    E->>R: lead ctx
    loop each slot: every WALLET_RECONCILE_EVERY, offset WALLET_RECONCILE_AT
        R->>PG: INSERT job_runs job, slot ON CONFLICT DO NOTHING
        R->>J: run with deadline = next slot
        J->>PG: BEGIN REPEATABLE READ READ ONLY on the reports pool
        J->>PG: 5 check queries in one snapshot
        J-->>R: Reconciliation checks, discrepancies
        R->>PG: UPDATE job_runs status, summary
    end
```

Default schedule: daily at 02:00 UTC (`WALLET_RECONCILE_EVERY=24h`, `WALLET_RECONCILE_AT=2h`); Compose runs it every `15s`. All checks run in one `REPEATABLE READ, READ ONLY` snapshot so a transfer committing midway can't look like a discrepancy.

| Check | What must hold | Query intent | Reported `ref` / expected / actual |
|---|---|---|---|
| `trial_balance` | Σ debits = Σ credits per currency over all entries | `SELECT currency, sum(signed) FROM entries GROUP BY currency HAVING sum <> 0` | `all entries` / 0 / the imbalance |
| `unbalanced_transaction` | Every transaction balances per currency | `GROUP BY transaction_id, currency HAVING sum <> 0` | transaction ID / 0 / imbalance |
| `overdrawn_wallet` | No customer wallet is below zero | `account_balances` joined to `accounts` where `kind = 'wallet' AND balance < 0` | account ID / 0 / balance |
| `holds_account` | Each currency's `holds` account equals the sum of `holds` rows with `status = 'held'` | left join of open-hold sums to `holds` system balances where they differ | account ID / open holds / account balance |
| `outbox_lag` | No event waits more than 5 minutes to be published | oldest unpublished `outbox.created_at` older than 5 minutes | `outbox` / 300 / seconds waited |

`signed` is `CASE direction WHEN 'debit' THEN amount ELSE -amount END`.

Outputs:

| Where | What |
|---|---|
| `job_runs.summary` | `{"checks": 5, "discrepancies": [{"check", "ref", "currency", "expected", "actual"}, …]}` |
| Logs | One `ERROR "ledger discrepancy"` line per finding |
| Prometheus | `reconciliation_discrepancies` gauge: count in the latest successful run, read from the database at every scrape, so every replica reports the same; `NaN` if unknown. Also `job_runs_total{job,status}` and `jobs_leader`. |
| Grafana | "Discrepancies" stat panel |
| `make reconciliation` | Prints the latest run's discrepancies |

[`TestReconcileFindsTampering`](../../internal/wallet/reconcile_test.go) bumps a deposit behind the triggers' back and checks the job finds it.

## Trial balance report

`GET /internal/trial-balance.csv?date=YYYY-MM-DD` on the wallet's internal mTLS port (`:9091`), for the `ops` certificate only. It includes every entry **before the end of that day** (UTC), runs on the separate reports pool (`WALLET_DB_REPORT_CONNS`, default 2) so month-end reporting can't starve payments of connections, and returns CSV:

| Column | Meaning |
|---|---|
| `currency` | |
| `account` | System account name, `customer wallets` (all wallets summed), or `total` |
| `debits` | Σ debit entries, formatted |
| `credits` | Σ credit entries, formatted |
| `balance` | `debits − credits` |

For the worked example above:

```csv
currency,account,debits,credits,balance
EUR,customer wallets,0.00,92.15,-92.15
EUR,fx,92.15,0.00,92.15
EUR,total,92.15,92.15,0.00
USD,customer wallets,125.50,525.00,-399.50
USD,fx,0.00,100.00,-100.00
USD,fx_fees,0.00,0.50,-0.50
USD,holds,25.00,25.00,0.00
USD,settlement,500.00,0.00,500.00
USD,total,650.50,650.50,0.00
```

Each currency's `total` balance must be `0.00`. (The `balance` column here is debits minus credits regardless of normal side, so credit-normal accounts show negative.) Load test: [`loadtest/month-end.sh`](../../loadtest/month-end.sh) pulls it eight at a time for a minute.

## Statements

`GET /v1/wallets/{id}/statement.csv?from=YYYY-MM-DD&to=YYYY-MM-DD` (both days included, UTC, at most a year apart). Code: [`report.go`](../../internal/wallet/report.go), handler in [`http.go`](../../internal/wallet/http.go).

```mermaid
sequenceDiagram
    participant C as Client
    participant H as Handler
    participant S as Store.Statement
    participant PG as "Postgres, reports pool"
    C->>H: GET statement.csv?from&to
    H->>S: iterator
    S->>PG: BEGIN REPEATABLE READ READ ONLY
    S->>PG: BalanceBefore account, from
    loop pages of 500
        S->>PG: StatementPage after created_at, id, until
        PG-->>S: up to 500 entries via covering index
        S-->>H: yield line with running balance
        H-->>C: stream CSV rows
    end
    H-->>C: flush
```

| Feature | Detail |
|---|---|
| Opening balance | `BalanceBefore(account, from)`: signed sum of earlier entries. |
| Keyset pagination | `(created_at, id) > (after_at, after_id)`, 500 per page: the last page is as fast as the first. |
| Covering index | `entries_account_id_created_at_idx (account_id, created_at, id) INCLUDE (direction, amount)`; [`loadtest/history.sql`](../../loadtest/history.sql) + [`statement.sql`](../../loadtest/statement.sql) seed a million entries and `EXPLAIN` it. |
| Consistent snapshot | One `REPEATABLE READ` read-only transaction across pages: running balances add up. |
| Streaming | Rows are written as read; memory stays flat. |
| Failure mid-stream | Status 200 is already sent, so the handler panics with `http.ErrAbortHandler`: the client sees a broken download, never a short file that looks complete. |
| Columns | `date` (RFC 3339 UTC), `description`, `amount` (+ in, − out), `balance`, `currency`, `transaction_id` |
| Formula-injection guard | A description starting with `=`, `+`, `-`, `@`, tab or carriage return gets a leading `'` so spreadsheets show it as text. |
| Headers | `Content-Type: text/csv; charset=utf-8`, `Content-Disposition: attachment; filename="statement-<from>-to-<to>.csv"`, `Cache-Control: no-store` |
| Gateway timeout | 1 minute (`reportTimeout`) |

Example:

```csv
date,description,amount,balance,currency,transaction_id
2026-12-04T10:00:00Z,deposit,500.00,500.00,USD,0b6e…
2026-12-04T10:05:00Z,hold,-25.00,475.00,USD,7c21…
2026-12-04T11:00:00Z,fx conversion,-100.00,375.00,USD,9f40…
2026-12-04T11:00:00Z,fx conversion,-0.50,374.50,USD,9f40…
```

## Entry history API

`GET /v1/wallets/{id}/entries?limit=&cursor=` on the wallet's REST API returns entries newest first. `limit` 1–100 (default 20). The `next_cursor` is the base64url of the last entry ID, opaque to clients; the decoder accepts only the exact canonical spelling (fuzzed by [`FuzzDecodeCursor`](../../internal/wallet/cursor_test.go)). The service fetches `limit + 1` rows to know if there is another page without counting. **This route is not exposed by the gateway**; see [../api/rest.md](../api/rest.md).

## Limits and known gaps

- **Development FX rates only.** `fx.DevRates` refuses to load when `APP_ENV=production`, and no production `fx.Provider` exists yet, so the wallet and transfer services cannot start in production mode as written.
- **No withdrawals or refunds.** Money enters through deposits and moves between wallets; there is no payout to a bank account and no reversing-transaction API.
- **Deposits are trusted.** Any authenticated user can deposit into their own wallet; there is no link to a real bank movement. Treat deposits as a development/simulation feature.
- **fx position limits.** Nothing caps how negative an `fx` account can go.
- **Freezing** is enforced but has no API.
