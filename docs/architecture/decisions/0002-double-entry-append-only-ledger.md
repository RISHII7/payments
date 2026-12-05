# 0002. Keep money in a double-entry, append-only ledger, and derive balances

**Status:** Accepted

This record explains why the wallet records money as balanced journal entries that can never change, and computes balances instead of storing them.

## Contents

- [Context](#context)
- [Decision](#decision)
- [Consequences](#consequences)

## Context

A `balance` column updated in place has three problems. It can be wrong with no way to tell what it should be. A bug, or a person, can change it without a trace. And money can appear or disappear: subtracting from one balance and forgetting to add to another leaves nothing behind to notice.

Accountants solved this centuries ago: every movement is recorded twice, as a debit to one account and a credit to another, and the two always match.

## Decision

We will keep a double-entry ledger in the wallet database ([000001_init_ledger.up.sql](../../../db/wallet/migrations/000001_init_ledger.up.sql)):

- `accounts`: anything that holds money: customer wallets, and system accounts (`settlement`, `holds`, `fx`, `fx_fees`, one per currency).
- `transactions`: one row per movement of money.
- `entries`: the lines of a transaction, each a positive `amount` with a `direction` (`debit` or `credit`).

We will let **the database** enforce the rules, so no code path can skip them:

| Rule | Mechanism |
|---|---|
| A transaction has entries, and debits equal credits in every currency | Deferred constraint triggers `transactions_balanced`, `entries_balanced`, checked at `COMMIT` |
| An entry's currency is its account's | Composite FK `(account_id, currency)` |
| History never changes | `BEFORE UPDATE OR DELETE` triggers raise `restrict_violation` ("post a reversing transaction instead"), and `REVOKE UPDATE, DELETE ... FROM wallet_app` ([000009](../../../db/wallet/migrations/000009_append_only.up.sql)) |
| Balances are derived | View `account_balances` sums entries in the account's normal direction |

```mermaid
flowchart LR
    W["Code posts a transaction"] --> I["INSERT transaction"]
    I --> E1["INSERT entry: debit"]
    E1 --> E2["INSERT entry: credit"]
    E2 --> C{"COMMIT: deferred triggers, balanced per currency?"}
    C -->|"yes"| OK["Committed, forever"]
    C -->|"no"| RB["Whole transaction rolled back"]
    OK -.->|"UPDATE or DELETE"| X["Refused by trigger and by grants"]
```

## Consequences

**Easier**

- Money cannot be created or destroyed by a bug that gets past code review: Postgres rejects it.
- Every balance has an audit trail, entry by entry; statements and trial balances fall out of the data.
- Reconciliation ([0011](0011-leader-election-advisory-lock.md), [reconcile.go](../../../internal/wallet/reconcile.go)) can prove invariants over the whole ledger.
- Holds, deposits and FX conversions are just postings between accounts.

**Harder**

- Reading a balance sums entries. Mitigated by indexes: `entries_account_id_id_idx` and the covering `entries_account_id_created_at_idx ... INCLUDE (direction, amount)` for index-only sums.
- Overdraft checks need the account row locked first (`LockAccount ... FOR UPDATE`), then the balance read, inside the transaction.
- Corrections are new reversing transactions, never edits.
- Bulk loads (like [loadtest/history.sql](../../../loadtest/history.sql)) must disable triggers for their session to be fast.
