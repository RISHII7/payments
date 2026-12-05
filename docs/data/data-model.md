# Data Model

Payments keeps its data in PostgreSQL 17, one database per service: `wallet`, `auth`, `transfer`, `notification` and `webhook`. No service reads another service's database; they talk over gRPC, HTTP and NATS events instead. Each database has two roles, an **owner** that runs migrations and an **app** role the service runs as, and the schema itself enforces as many business rules as it can: balanced ledger transactions, append-only history, one wallet per owner and currency, valid saga states. This document is the reference for every table, column, constraint, index, trigger, function, view, enum and seeded row, plus how migrations are written, embedded and applied.

## Contents

- [Database-per-service layout](#database-per-service-layout)
- [Roles and privileges](#roles-and-privileges)
- [wallet database](#wallet-database)
- [auth database](#auth-database)
- [transfer database](#transfer-database)
- [notification database](#notification-database)
- [webhook database](#webhook-database)
- [Migrations](#migrations)
- [sqlc code generation](#sqlc-code-generation)
- [Query catalog](#query-catalog)
- [Raw SQL outside sqlc](#raw-sql-outside-sqlc)
- [Known gaps](#known-gaps)

Related: [ledger.md](ledger.md) explains the accounting, [../architecture/reliability.md](../architecture/reliability.md) the outbox and idempotency patterns, [../security/security-model.md](../security/security-model.md) the wider security model.

---

## Database-per-service layout

```mermaid
flowchart LR
    subgraph PG["PostgreSQL 17 server"]
        WDB[("wallet")]
        ADB[("auth")]
        TDB[("transfer")]
        NDB[("notification")]
        HDB[("webhook")]
    end
    W["wallet service, role wallet_app"] --> WDB
    A["auth service, role auth_app"] --> ADB
    T["transfer service, role transfer_app"] --> TDB
    N["notification service, role notification_app"] --> NDB
    H["webhook service, role webhook_app"] --> HDB
```

The gateway has no database: it holds no state of its own beyond rate-limit buckets in Redis.

The databases, roles and grants are created once, when the Postgres data volume is first initialised, by the scripts in [`deploy/postgres`](../../deploy/postgres):

| Script | What it does |
|---|---|
| [`00-roles.sql`](../../deploy/postgres/00-roles.sql) | Creates `<svc>_owner` and `<svc>_app` login roles for wallet, auth, transfer, notification and webhook (development passwords equal to the role name). |
| [`01-create-databases.sql`](../../deploy/postgres/01-create-databases.sql) | Creates one database per service, owned by its `<svc>_owner`. Revokes `CONNECT` from `PUBLIC` and grants it only to the service's own app role. Sets default privileges so every table the owner creates is readable and writable by the app role. |
| [`02-extensions.sql`](../../deploy/postgres/02-extensions.sql) | Creates `pg_stat_statements` (loaded through `shared_preload_libraries` in `docker-compose.yml` and `deploy/kind/infra.yaml`). |

The same scripts run in integration tests: [`testkit.Postgres`](../../internal/platform/testkit/testkit.go) passes them to the Postgres container with `WithOrderedInitScripts`, then migrates as the owner.

## Roles and privileges

```mermaid
flowchart TB
    SU["payments, superuser"] -->|"creates"| OWN["svc_owner: owns schema"]
    SU -->|"creates"| APP["svc_app, CONNECT on its own database only"]
    OWN -->|"ALTER DEFAULT PRIVILEGES, SELECT INSERT UPDATE DELETE"| APP
    MIG["svc -migrate job"] -->|"connects as"| OWN
    SVC["running service"] -->|"connects as"| APP
```

| Role | Used by | Can | Cannot |
|---|---|---|---|
| `payments` | Developers, `psql`, `make reconciliation`, `make slow-queries`, `cmd/chaos` | Everything (superuser) | — |
| `<svc>_owner` | The `-migrate` step: Compose's `*-migrate` jobs and the Helm init container (`owner-url` key of the `<svc>-db` Secret) | DDL: create, alter, drop | Nothing in other services' databases (no `CONNECT`) |
| `<svc>_app` | The running service (`url` key of the `<svc>-db` Secret) | `SELECT, INSERT, UPDATE, DELETE` on tables the owner created, minus the revokes below | DDL; connecting to any other database |

Revokes applied by migrations, on top of the default privileges:

| Migration | Statement | Effect |
|---|---|---|
| wallet `000009_append_only` | `REVOKE UPDATE, DELETE ON transactions, entries FROM wallet_app` | The ledger cannot be rewritten by the service even if the append-only triggers were disabled. |
| transfer `000005_audit_log` | `REVOKE ALL ON audit_log FROM transfer_app; GRANT INSERT ON audit_log TO transfer_app` | The service can write audit rows but cannot read, change or delete them. |
| transfer `000005_audit_log` | `REVOKE UPDATE, DELETE ON transfer_steps, risk_decisions FROM transfer_app` | A transfer's step history and every risk decision are append-only. |
| auth `000003_roles` | `REVOKE UPDATE ON users FROM auth_app` | The auth service reads roles and puts them in tokens, but cannot grant one; only an admin can, by hand. |

The wallet's [`TestRuntimeRole`](../../internal/wallet/role_test.go) connects as `wallet_app` and checks these limits hold.

---

## wallet database

The wallet database is the ledger: accounts, an append-only journal of balanced transactions, holds for sagas, FX quotes, idempotency keys, the event outbox and scheduled-job history.

```mermaid
erDiagram
    accounts ||--o{ entries : "posted to"
    transactions ||--|{ entries : "has"
    accounts ||--o{ holds : "wallet_id"
    accounts ||--o{ holds : "settled_to"
    transactions ||--o| holds : "hold_tx_id"
    transactions ||--o| holds : "settle_tx_id"
    transactions ||--o| fx_quotes : "used by"

    accounts {
        uuid id PK
        uuid owner_id
        text name
        text currency
        entry_direction normal_balance
        timestamptz created_at
        account_kind kind
        bool frozen
    }
    transactions {
        uuid id PK
        text description
        timestamptz created_at
    }
    entries {
        bigint id PK
        uuid transaction_id FK
        uuid account_id FK
        entry_direction direction
        bigint amount
        text currency
        timestamptz created_at
    }
    holds {
        uuid id PK
        uuid wallet_id FK
        bigint amount
        text currency
        hold_status status
        uuid hold_tx_id FK
        uuid settled_to FK
        uuid settle_tx_id FK
        timestamptz created_at
        timestamptz settled_at
    }
    fx_quotes {
        uuid id PK
        uuid owner_id
        text sell_currency
        bigint sell_amount
        text buy_currency
        bigint buy_amount
        bigint fee
        bigint rate
        timestamptz expires_at
        timestamptz created_at
        uuid transaction_id FK
    }
    idempotency_keys {
        text scope PK
        text key PK
        bytea fingerprint
        text status
        int response_code
        bytea response_body
        timestamptz created_at
        timestamptz locked_at
        timestamptz completed_at
        timestamptz expires_at
    }
    outbox {
        bigint seq PK
        uuid event_id
        text subject
        json payload
        timestamptz created_at
        timestamptz published_at
        jsonb trace_context
    }
    job_runs {
        bigint id PK
        text job
        timestamptz slot
        text status
        jsonb summary
        timestamptz started_at
        timestamptz finished_at
    }
```

`idempotency_keys`, `outbox` and `job_runs` stand alone: they reference ledger rows only by value (inside JSON payloads), never by foreign key.

### Enum types

| Type | Values | Migration |
|---|---|---|
| `entry_direction` | `debit`, `credit` | 000001 |
| `account_kind` | `wallet`, `system` | 000002 |
| `hold_status` | `held`, `captured`, `released` | 000005 |

### `accounts`

Anything that holds money: a customer's wallet, or one of our system accounts.

| Column | Type | Null / default | Meaning |
|---|---|---|---|
| `id` | `uuid` | PK, `gen_random_uuid()` | Account / wallet ID. |
| `owner_id` | `uuid` | nullable | The user (from the auth service) who owns a wallet; `NULL` for system accounts. |
| `name` | `text` | not null, `CHECK (name <> '')` | `"USD wallet"` for wallets; `settlement`, `holds`, `fx`, `fx_fees` for system accounts. |
| `currency` | `text` | not null, `CHECK (currency ~ '^[A-Z]{3}$')` | ISO 4217 code. |
| `normal_balance` | `entry_direction` | not null | Which side increases the balance: `credit` for wallets, varies for system accounts. |
| `created_at` | `timestamptz` | not null, `now()` | Used by risk screening (receiver wallet age). |
| `kind` | `account_kind` | not null (default dropped after backfill) | `wallet` or `system`. |
| `frozen` | `boolean` | not null, `false` | A frozen wallet cannot be held from or captured into. There is no API to freeze; set by hand. |

Constraints and indexes:

| Name | Definition | Why |
|---|---|---|
| `UNIQUE (id, currency)` | composite unique key | Target of the composite foreign key from `entries`, so an entry's currency must match its account's. |
| `accounts_kind_owner_check` | `CHECK ((kind = 'wallet') = (owner_id IS NOT NULL))` | Wallets always have an owner, system accounts never do. |
| `accounts_owner_id_idx` | `(owner_id)` | List a user's wallets. |
| `accounts_wallet_owner_currency_idx` | `UNIQUE (owner_id, currency) WHERE kind = 'wallet'` | One wallet per owner per currency. Violation becomes `ErrAccountExists` → `409 conflict`. |
| `accounts_system_name_currency_idx` | `UNIQUE (name, currency) WHERE kind = 'system'` | Code looks system accounts up by name and currency. |

Seeded system accounts (one per supported currency, `EUR`, `GBP`, `JPY`, `USD`):

| Name | Normal balance | Seeded in | Purpose |
|---|---|---|---|
| `settlement` | debit | 000002 | Money we hold at our bank; funds deposits. Its existence for a currency is what makes the currency "supported" for wallets. |
| `holds` | credit | 000005 | Money set aside for in-flight transfer sagas. |
| `fx` | credit | 000007 | The house's position in each currency for conversions. Its existence makes a currency quotable. |
| `fx_fees` | credit | 000007 | Conversion fee revenue. |

Adding a currency means a new migration that inserts these four rows (and an entry in the `exponents` map in [`internal/fx/convert.go`](../../internal/fx/convert.go)).

### `transactions`

The journal: one row per movement of money.

| Column | Type | Null / default | Meaning |
|---|---|---|---|
| `id` | `uuid` | PK, `gen_random_uuid()` | Transaction ID, returned to clients as `transaction_id`. |
| `description` | `text` | not null | `deposit`, `transfer`, `hold`, `hold captured`, `hold released`, `fx conversion`. Shown on statements. |
| `created_at` | `timestamptz` | not null, `now()` | |

### `entries`

One line of a transaction: an amount debited or credited to one account.

| Column | Type | Null / default | Meaning |
|---|---|---|---|
| `id` | `bigint` | PK, `GENERATED ALWAYS AS IDENTITY` | Monotonic; used as the pagination cursor for `/entries`. |
| `transaction_id` | `uuid` | not null, FK → `transactions(id)` | |
| `account_id` | `uuid` | not null | Part of the composite FK. |
| `direction` | `entry_direction` | not null | |
| `amount` | `bigint` | not null, `CHECK (amount > 0)` | Minor units. Direction carries the sign. |
| `currency` | `text` | not null | Must match the account's currency. |
| `created_at` | `timestamptz` | not null, `now()` | Statement ordering. |

Constraints and indexes:

| Name | Definition | Why |
|---|---|---|
| composite FK | `(account_id, currency) REFERENCES accounts (id, currency)` | No entry can be in a different currency from its account. |
| `entries_transaction_id_idx` | `(transaction_id)` | Postgres does not index FKs; the balance trigger and reconciliation group by transaction. |
| `entries_account_id_id_idx` | `(account_id, id)` | Serves `ListEntriesByAccount` (newest first by id). Replaced `entries_account_id_idx` in 000002. |
| `entries_account_id_created_at_idx` | `(account_id, created_at, id) INCLUDE (direction, amount)` | Covering index for statements and `BalanceBefore`: sums never visit the heap. Built `CONCURRENTLY` in 000010. |

### `account_balances` (view)

```sql
SELECT a.id AS account_id, a.name, a.currency,
       coalesce(sum(CASE WHEN e.direction = a.normal_balance THEN e.amount ELSE -e.amount END), 0)::bigint AS balance
FROM accounts a LEFT JOIN entries e ON e.account_id = a.id
GROUP BY a.id;
```

Balances are **derived, never stored**. See [ledger.md](ledger.md#balances-are-derived).

### Functions and triggers (wallet)

| Object | Kind | Fires | What it does |
|---|---|---|---|
| `check_transaction_balanced()` | plpgsql function | — | Raises `check_violation` if a transaction has no entries, or if any currency's debits minus credits is not zero. |
| `transactions_balanced` | `CONSTRAINT TRIGGER … AFTER INSERT ON transactions DEFERRABLE INITIALLY DEFERRED` | At `COMMIT` | Runs the check for each new transaction. |
| `entries_balanced` | same, on `entries` | At `COMMIT` | Runs the check for each new entry's transaction. |
| `forbid_ledger_changes()` | plpgsql function | — | Raises `restrict_violation`: "post a reversing transaction instead". |
| `transactions_append_only` | `BEFORE UPDATE OR DELETE ON transactions` | Per row | Calls `forbid_ledger_changes`. |
| `entries_append_only` | `BEFORE UPDATE OR DELETE ON entries` | Per row | Calls `forbid_ledger_changes`. |
| `outbox_notify()` | plpgsql function | — | `pg_notify('outbox', '')`. |
| `outbox_notify` | `AFTER INSERT ON outbox FOR EACH STATEMENT` | At commit (NOTIFY is transactional) | Wakes the outbox relay's `LISTEN outbox` connection. |

### `holds`

Money set aside for a transfer saga until it is captured or released.

| Column | Type | Null / default | Meaning |
|---|---|---|---|
| `id` | `uuid` | PK (no default) | Chosen by the caller: the transfer's ID. This is what makes `Hold`/`Capture`/`Release` idempotent. |
| `wallet_id` | `uuid` | not null, FK → `accounts` | Sender's wallet. |
| `amount` | `bigint` | not null, `CHECK (amount > 0)` | |
| `currency` | `text` | not null | |
| `status` | `hold_status` | not null, `held` | |
| `hold_tx_id` | `uuid` | not null, FK → `transactions` | The ledger transaction that moved money into `holds`. |
| `settled_to` | `uuid` | nullable, FK → `accounts` | Where the money went: receiver (capture) or sender (release). |
| `settle_tx_id` | `uuid` | nullable, FK → `transactions` | The settling ledger transaction. |
| `created_at` | `timestamptz` | not null, `now()` | |
| `settled_at` | `timestamptz` | nullable | |

`CHECK ((status = 'held') = (settle_tx_id IS NULL))`: a hold is settled if and only if it has a settling transaction.

### `fx_quotes`

A price we promised for a conversion, valid until it expires, usable once.

| Column | Type | Null / default | Meaning |
|---|---|---|---|
| `id` | `uuid` | PK | UUIDv7, generated in Go. |
| `owner_id` | `uuid` | not null | Only this user may use it (`LockQuote` filters by owner). |
| `sell_currency` | `text` | not null | |
| `sell_amount` | `bigint` | not null, `> 0` | What the customer sells, before the fee. |
| `buy_currency` | `text` | not null, `<> sell_currency` | |
| `buy_amount` | `bigint` | not null, `> 0` | What the customer receives. |
| `fee` | `bigint` | not null, `>= 0` | In the sell currency, on top of `sell_amount`. |
| `rate` | `bigint` | not null, `> 0` | Buy per sell in ten-billionths (`fx.Rate`). |
| `expires_at` | `timestamptz` | not null | `now() + WALLET_FX_QUOTE_TTL` by the database clock. |
| `created_at` | `timestamptz` | not null, `now()` | |
| `transaction_id` | `uuid` | nullable, `UNIQUE`, FK → `transactions` | Set when the quote is used: a quote converts at most once. |

### `idempotency_keys`

Proof that a money-moving request ran, and the exact response we sent. See [../architecture/reliability.md](../architecture/reliability.md).

| Column | Type | Null / default | Meaning |
|---|---|---|---|
| `scope` | `text` | PK part | The caller (user ID). Keys are only unique per caller. |
| `key` | `text` | PK part | The client's `Idempotency-Key` (1–255 chars). |
| `fingerprint` | `bytea` | not null | SHA-256 of method, path and canonical body (or the gRPC method and deterministic proto bytes). |
| `status` | `text` | not null, `in_progress`, `CHECK IN ('in_progress','completed')` | |
| `response_code` | `integer` | nullable | HTTP status, or gRPC `codes.OK` (0) for RPCs. |
| `response_body` | `bytea` | nullable | Replayed byte for byte. |
| `created_at` | `timestamptz` | `now()` | |
| `locked_at` | `timestamptz` | `now()` | When a request last claimed it; older than one minute means abandoned and can be taken over. |
| `completed_at` | `timestamptz` | nullable | |
| `expires_at` | `timestamptz` | not null | `now() + 24h`. |

`CHECK ((status = 'completed') = (response_code IS NOT NULL AND response_body IS NOT NULL))`. Index `idempotency_keys_expires_at_idx (expires_at)` serves the hourly cleanup (`Store.Cleanup`).

### `outbox` (wallet and transfer share this shape)

| Column | Type | Null / default | Meaning |
|---|---|---|---|
| `seq` | `bigint` | PK, identity | Write order = publish order. |
| `event_id` | `uuid` | not null, `UNIQUE` | Sent as the NATS `Nats-Msg-Id` for de-duplication. |
| `subject` | `text` | not null | NATS subject, e.g. `wallet.events.deposit.completed.v1`. |
| `payload` | `json` | not null | `json`, not `jsonb`: keeps our exact bytes and key order. |
| `created_at` | `timestamptz` | `now()` | Lag metrics and the `outbox_lag` reconciliation check. |
| `published_at` | `timestamptz` | nullable | Set by the relay. |
| `trace_context` | `jsonb` | not null, `'{}'` | W3C trace context of the transaction that wrote the event (added in wallet 000006 / transfer 000003). |

Index `outbox_unpublished_idx ON outbox (seq) WHERE published_at IS NULL`: published rows leave the index, so it stays tiny. Published rows are never deleted; there is no outbox pruning job (see [Known gaps](#known-gaps)).

### `job_runs`

| Column | Type | Null / default | Meaning |
|---|---|---|---|
| `id` | `bigint` | PK, identity | |
| `job` | `text` | not null | e.g. `reconcile`. |
| `slot` | `timestamptz` | not null | When the run was due. |
| `status` | `text` | `running`, `CHECK IN ('running','succeeded','failed')` | |
| `summary` | `jsonb` | nullable | What the run found: for `reconcile`, `{"checks": 5, "discrepancies": [...]}`; on failure `{"error": "..."}`. |
| `started_at` | `timestamptz` | `now()` | |
| `finished_at` | `timestamptz` | nullable | |

`UNIQUE (job, slot)`: even a replica that wrongly believes it is the leader cannot run the same slot twice.

---

## auth database

```mermaid
erDiagram
    users ||--o{ refresh_tokens : "issued to"
    refresh_tokens ||--o{ refresh_tokens : "parent of"
    users {
        uuid id PK
        citext email
        text password_hash
        timestamptz created_at
        text_array roles
    }
    refresh_tokens {
        uuid id PK
        uuid user_id FK
        bytea token_hash
        uuid family_id
        uuid parent_id FK
        timestamptz rotated_at
        timestamptz revoked_at
        timestamptz expires_at
        timestamptz created_at
    }
```

Extension: `citext` (created in 000001) so `Alice@Example.com` and `alice@example.com` collide on the unique constraint.

### `users`

| Column | Type | Null / default | Meaning |
|---|---|---|---|
| `id` | `uuid` | PK, `gen_random_uuid()` | The user ID in every JWT `sub` and every other service. |
| `email` | `citext` | not null, `UNIQUE`, `CHECK (length(email) <= 254)` | Case-insensitive. Unique violation → `ErrEmailTaken` → `409 conflict`. |
| `password_hash` | `text` | not null | argon2id PHC string: `$argon2id$v=19$m=65536,t=3,p=4$salt$hash`. Never the password. |
| `created_at` | `timestamptz` | `now()` | |
| `roles` | `text[]` | not null, `'{}'`, `CHECK (roles <@ ARRAY['reviewer'])` | Extra powers. Only `reviewer` exists. The check catches typos. Granted by hand by an admin (see [../operations/runbook.md](../operations/runbook.md)). |

### `refresh_tokens`

| Column | Type | Null / default | Meaning |
|---|---|---|---|
| `id` | `uuid` | PK, `gen_random_uuid()` | |
| `user_id` | `uuid` | not null, FK → `users` `ON DELETE CASCADE` | |
| `token_hash` | `bytea` | not null, `UNIQUE` | SHA-256 of the opaque token; a leaked table holds no working tokens. |
| `family_id` | `uuid` | not null | One per login; every refresh adds to it. |
| `parent_id` | `uuid` | nullable, FK → `refresh_tokens` `ON DELETE CASCADE` | The token this one replaced. |
| `rotated_at` | `timestamptz` | nullable | Set when exchanged. Seeing a rotated token again is reuse → the family is revoked. |
| `revoked_at` | `timestamptz` | nullable | Logout or reuse detection. |
| `expires_at` | `timestamptz` | not null | `now() + AUTH_REFRESH_TOKEN_TTL` (default 30 days). |
| `created_at` | `timestamptz` | `now()` | |

Indexes: `refresh_tokens_family_id_idx (family_id)` (revoke a family at once), `refresh_tokens_user_id_idx (user_id)` (a user's sessions, and the FK).

---

## transfer database

```mermaid
erDiagram
    transfers ||--o{ transfer_steps : "history"
    transfers ||--o{ risk_decisions : "decisions"
    transfers {
        uuid id PK
        uuid user_id
        text idempotency_key
        uuid from_wallet_id
        uuid to_wallet_id
        bigint amount
        text currency
        text state
        text failure_reason
        int attempts
        timestamptz next_attempt_at
        int version
        timestamptz created_at
        timestamptz updated_at
        jsonb trace_context
    }
    transfer_steps {
        bigint id PK
        uuid transfer_id FK
        text step
        text outcome
        text detail
        timestamptz created_at
    }
    risk_decisions {
        bigint id PK
        uuid transfer_id FK
        text decision
        text_array reasons
        text decided_by
        text note
        timestamptz created_at
    }
    audit_log {
        bigint id PK
        timestamptz at
        text actor
        text action
        text target
        jsonb details
        text client
        text request_id
        text trace_id
    }
    outbox {
        bigint seq PK
        uuid event_id
        text subject
        json payload
        timestamptz created_at
        timestamptz published_at
        jsonb trace_context
    }
```

The transfer database also has `outbox`, identical in shape to the wallet's (including the `outbox_notify` trigger and function).

### `transfers`

A transfer is a saga; its row says where the saga is at all times. See [../services/transfer.md](../services/transfer.md).

| Column | Type | Null / default | Meaning |
|---|---|---|---|
| `id` | `uuid` | PK, `gen_random_uuid()` | Also the wallet hold ID. |
| `user_id` | `uuid` | not null | The sender (JWT subject). |
| `idempotency_key` | `text` | not null | The client's `Idempotency-Key`. |
| `from_wallet_id` | `uuid` | not null | |
| `to_wallet_id` | `uuid` | not null, `CHECK (to_wallet_id <> from_wallet_id)` | |
| `amount` | `bigint` | not null, `CHECK (amount > 0)` | Minor units. |
| `currency` | `text` | not null, `CHECK (currency ~ '^[A-Z]{3}$')` | |
| `state` | `text` | not null, `pending`, `transfers_state_check` | `pending`, `in_review`, `funds_held`, `completed`, `compensating`, `failed`, `reversed`. A `CHECK`, not an enum, so states can be added (000004 added `in_review`). |
| `failure_reason` | `text` | not null, `''` | Stable reason, e.g. `insufficient_funds`, `risk_declined`. |
| `attempts` | `integer` | not null, `0` | Tries of the current step; reset on every state change. |
| `next_attempt_at` | `timestamptz` | not null, `now()` | When the orchestrator should next look at it; also the claim lease. |
| `version` | `integer` | not null, `1` | Optimistic concurrency: every write bumps it, every update checks it. |
| `created_at` | `timestamptz` | `now()` | |
| `updated_at` | `timestamptz` | `now()` | |
| `trace_context` | `jsonb` | not null, `'{}'` | The trace of the creating request; every saga step continues it. |

Constraints and indexes:

| Name | Definition | Why |
|---|---|---|
| `UNIQUE (user_id, idempotency_key)` | | `CreateTransfer ... ON CONFLICT DO NOTHING`: a retried POST returns the existing transfer. |
| failure check | `CHECK ((state IN ('compensating','failed','reversed')) = (failure_reason <> ''))` | Every failed path has a reason; no successful path has one. |
| `transfers_due_idx` | `(next_attempt_at) WHERE state IN ('pending','in_review','funds_held','compensating')` | The orchestrator's "what's due?" query only scans unfinished transfers. |
| `transfers_paid_idx` | `(user_id, to_wallet_id) WHERE state = 'completed'` | Risk signal "has this user paid this wallet before?". |

### `transfer_steps`

Every try of every step: the saga's history. Append-only for `transfer_app`.

| Column | Type | Null / default | Meaning |
|---|---|---|---|
| `id` | `bigint` | PK, identity | |
| `transfer_id` | `uuid` | not null, FK → `transfers` | |
| `step` | `text` | not null | `hold`, `review`, `capture`, `release`. |
| `outcome` | `text` | not null, `CHECK IN ('succeeded','rejected','failed')` | `failed` means it will be retried. |
| `detail` | `text` | not null, `''` | Rejection reason, error text, or reviewer note. |
| `created_at` | `timestamptz` | `now()` | |

Index `transfer_steps_transfer_id_idx (transfer_id, id)`. [`chaos/saga.sql`](../../chaos/saga.sql) shows the history of the transfer that needed the most retries.

### `risk_decisions`

| Column | Type | Null / default | Meaning |
|---|---|---|---|
| `id` | `bigint` | PK, identity | |
| `transfer_id` | `uuid` | not null, FK → `transfers` | |
| `decision` | `text` | not null, `CHECK IN ('allow','review','deny','approve','reject')` | The engine writes `allow`/`review`/`deny`; reviewers write `approve`/`reject`. |
| `reasons` | `text[]` | not null, `'{}'` | Rule names, e.g. `{large_amount,new_recipient}`. |
| `decided_by` | `text` | not null | `risk engine`, or the reviewer's user ID. |
| `note` | `text` | not null, `''` | Reviewer's note. |
| `created_at` | `timestamptz` | `now()` | |

Index `risk_decisions_transfer_id_idx (transfer_id, id)`.

### `audit_log`

Sensitive actions: who did what, to what, when, and from where. `transfer_app` may only `INSERT`.

| Column | Type | Null / default | Meaning |
|---|---|---|---|
| `id` | `bigint` | PK, identity | |
| `at` | `timestamptz` | `now()` | |
| `actor` | `text` | not null | Reviewer's user ID. |
| `action` | `text` | not null | `transfer.approve` or `transfer.reject`. |
| `target` | `text` | not null | Transfer ID. |
| `details` | `jsonb` | `'{}'` | `{note, amount, currency, user_id}`. |
| `client` | `text` | `''` | Calling service from its mTLS certificate (`ops`). |
| `request_id` | `text` | `''` | `X-Request-ID`. |
| `trace_id` | `text` | `''` | OpenTelemetry trace ID. |

Written by [`audit.Record`](../../internal/platform/audit/audit.go) inside the same transaction as the review.

---

## notification database

```mermaid
erDiagram
    notifications {
        uuid event_id PK
        uuid user_id
        text recipient
        text subject
        timestamptz sent_at
    }
    dead_letters {
        text stream PK
        bigint seq PK
        text subject
        bytea payload
        text error
        int deliveries
        timestamptz failed_at
        timestamptz replayed_at
    }
```

### `notifications`

One row per event someone was notified about. The primary key is what makes the consumer idempotent.

| Column | Type | Null / default | Meaning |
|---|---|---|---|
| `event_id` | `uuid` | PK | The event's ID; also the email's `Message-ID`. |
| `user_id` | `uuid` | not null | Recipient's user ID. |
| `recipient` | `text` | not null | Email address at send time. |
| `subject` | `text` | not null | |
| `sent_at` | `timestamptz` | `now()` | |

The row is inserted and the email sent inside one transaction ([`Store.Deliver`](../../internal/notification/store.go)): if SMTP fails, the insert rolls back. A concurrent duplicate blocks on the uncommitted row's key, then finds it.

### `dead_letters`

Messages the notifier gave up on, until someone replays them (`make replay-dead-letters`).

| Column | Type | Null / default | Meaning |
|---|---|---|---|
| `stream` | `text` | PK part | `WALLET` or `TRANSFER`. |
| `seq` | `bigint` | PK part | JetStream stream sequence. |
| `subject` | `text` | not null | |
| `payload` | `bytea` | not null | Exactly as it arrived; it may not even decode. |
| `error` | `text` | not null | Why it failed. |
| `deliveries` | `integer` | not null | How many times NATS delivered it. |
| `failed_at` | `timestamptz` | `now()` | |
| `replayed_at` | `timestamptz` | nullable | Set when a replay succeeds. |

---

## webhook database

```mermaid
erDiagram
    webhook_endpoints ||--o{ webhook_deliveries : "receives"
    webhook_endpoints {
        uuid id PK
        uuid user_id
        text url
        text_array event_types
        text secret
        timestamptz created_at
    }
    webhook_deliveries {
        uuid id PK
        uuid endpoint_id FK
        uuid event_id
        text event_type
        bytea payload
        text state
        int attempts
        timestamptz next_attempt_at
        int last_status
        text last_error
        int last_response_ms
        timestamptz created_at
    }
```

### `webhook_endpoints`

| Column | Type | Null / default | Meaning |
|---|---|---|---|
| `id` | `uuid` | PK | UUIDv7 generated in Go. |
| `user_id` | `uuid` | not null | Owner; every query filters by it. |
| `url` | `text` | not null | Where to POST. Validated by `checkURL`. |
| `event_types` | `text[]` | not null | Subset of `transfer.completed.v1`, `transfer.failed.v1`, `transfer.review_required.v1`. |
| `secret` | `text` | not null | `whsec_` + base64 of 32 random bytes. Stored in plaintext because it must be used to sign; returned only once, on create. |
| `created_at` | `timestamptz` | `now()` | |

Index `webhook_endpoints_user_id_idx (user_id)`.

### `webhook_deliveries`

One row per event per endpoint: the work queue and the delivery log in one.

| Column | Type | Null / default | Meaning |
|---|---|---|---|
| `id` | `uuid` | PK, `gen_random_uuid()` | |
| `endpoint_id` | `uuid` | not null, FK → `webhook_endpoints` `ON DELETE CASCADE` | Deleting an endpoint deletes its log. |
| `event_id` | `uuid` | not null | Sent as `Webhook-Id`. |
| `event_type` | `text` | not null | |
| `payload` | `bytea` | not null | The exact bytes signed and sent, every attempt. |
| `state` | `text` | `pending`, `CHECK IN ('pending','succeeded','failed')` | |
| `attempts` | `integer` | `0` | |
| `next_attempt_at` | `timestamptz` | `now()` | Due time; also a one-minute claim lease. |
| `last_status` | `integer` | `0` | HTTP status of the last attempt; `0` = no response. |
| `last_error` | `text` | `''` | |
| `last_response_ms` | `integer` | `0` | |
| `created_at` | `timestamptz` | `now()` | |

`UNIQUE (endpoint_id, event_id)`: an event redelivered by NATS finds its row (`FanOut ... ON CONFLICT DO NOTHING`). Index `webhook_deliveries_due_idx (next_attempt_at) WHERE state = 'pending'`: the worker's question many times a second.

---

## Migrations

### How they are written

- Location: `db/<service>/migrations/NNNNNN_name.up.sql` and `.down.sql`, sequential numbering (`make migrate-new name=... SERVICE=...` runs `migrate create -seq`).
- Format: [golang-migrate](https://github.com/golang-migrate/migrate). Most files wrap their statements in `BEGIN; … COMMIT;`.
- Additive and reversible: down migrations undo the schema but deliberately **keep seeded system accounts** (their entries still refer to them).
- Exception: wallet `000010_entries_by_time` uses `CREATE INDEX CONCURRENTLY`, which cannot run inside a transaction, so the file holds that one statement and nothing else. Its down migration is `DROP INDEX CONCURRENTLY IF EXISTS`.

### How they are embedded and applied

```mermaid
sequenceDiagram
    participant Bin as "service binary -migrate"
    participant DB as "db.Migrations(service)"
    participant M as "postgres.Migrate"
    participant PG as "Postgres as svc_owner"
    Bin->>DB: embed.FS sub-tree db/service/migrations
    Bin->>M: Migrate(ownerDSN, fs)
    M->>PG: pg_advisory_lock (golang-migrate)
    M->>PG: apply pending up files in order
    M->>PG: update schema_migrations
    M-->>Bin: schema version
    Bin-->>Bin: log "database migrated", exit 0
```

- [`db/migrations.go`](../../db/migrations.go) embeds `*/migrations/*.sql` into every binary with `//go:embed`, so an image always carries exactly the schema its code expects.
- [`postgres.Migrate`](../../internal/platform/postgres/migrate.go) uses the `pgx5://` driver and the `iofs` source. `ErrNoChange` is not an error, so running it twice is safe; golang-migrate's advisory lock lets many replicas run it at once.
- Every service except the gateway accepts `-migrate`: apply and exit. Compose runs it as `<svc>-migrate` jobs with the owner URL before starting the service; Helm runs it as an init container reading the `owner-url` Secret key.
- `make migrate-up / migrate-down / migrate-version SERVICE=<svc>` uses the `migrate` CLI with `DB_URL` (default: the `payments` superuser).

### Migration history

**wallet**

| # | File | Up | Down |
|---|---|---|---|
| 1 | `000001_init_ledger` | `entry_direction`; `accounts`, `transactions`, `entries`; balance constraint triggers; append-only triggers; `account_balances` view. | Drops all of it. |
| 2 | `000002_wallets` | `account_kind`, `accounts.kind` (backfilled from `owner_id`), kind/owner check, wallet and system unique indexes, seeds `settlement` accounts, swaps `entries_account_id_idx` for `entries_account_id_id_idx`. | Restores the old index, drops `kind` and the type. Settlement accounts stay. |
| 3 | `000003_idempotency_keys` | `idempotency_keys` table and expiry index. | Drop table. |
| 4 | `000004_outbox` | `outbox`, partial index, `outbox_notify` function and trigger. | Drop table and function. |
| 5 | `000005_holds` | `hold_status`, `holds`, seeds `holds` accounts, adds `accounts.frozen`. | Drops table, type, column. Holds accounts stay. |
| 6 | `000006_trace_context` | `outbox.trace_context jsonb NOT NULL DEFAULT '{}'` (constant default: no table rewrite). | Drop column. |
| 7 | `000007_fx` | Seeds `fx` and `fx_fees` accounts; `fx_quotes`. | Drops `fx_quotes`. Accounts stay. |
| 8 | `000008_job_runs` | `job_runs` with `UNIQUE (job, slot)`. | Drop table. |
| 9 | `000009_append_only` | `REVOKE UPDATE, DELETE ON transactions, entries FROM wallet_app`. | Grants them back. |
| 10 | `000010_entries_by_time` | `CREATE INDEX CONCURRENTLY entries_account_id_created_at_idx ... INCLUDE (direction, amount)`. Single statement, no transaction. | `DROP INDEX CONCURRENTLY IF EXISTS`. |

**auth**

| # | File | Up | Down |
|---|---|---|---|
| 1 | `000001_users` | `citext`; `users`. | Drop table. |
| 2 | `000002_refresh_tokens` | `refresh_tokens`, family and user indexes. | Drop table. |
| 3 | `000003_roles` | `users.roles text[]` with `reviewer`-only check; `REVOKE UPDATE ON users FROM auth_app`. | Grant back; drop column. |

**transfer**

| # | File | Up | Down |
|---|---|---|---|
| 1 | `000001_transfers` | `transfers`, `transfers_due_idx`, `transfer_steps`. | Drop both. |
| 2 | `000002_outbox` | `outbox`, index, notify trigger. | Drop. |
| 3 | `000003_trace_context` | `trace_context` on `transfers` and `outbox`. | Drop columns. |
| 4 | `000004_risk` | Adds `in_review` to the state check, rebuilds `transfers_due_idx`, `transfers_paid_idx`, `risk_decisions`. | Reverses all. |
| 5 | `000005_audit_log` | `audit_log` (INSERT-only for `transfer_app`); revokes `UPDATE, DELETE` on `transfer_steps`, `risk_decisions`. | Drops `audit_log`, grants back. |

**notification**: `000001_notifications` creates `notifications` and `dead_letters`.

**webhook**: `000001_webhooks` creates `webhook_endpoints`, `webhook_deliveries` and their indexes.

## sqlc code generation

Typed Go for every named query is generated by [sqlc](https://sqlc.dev) from the migrations (as schema) and `db/<svc>/queries/*.sql` (as queries). Configuration: [`sqlc.yaml`](../../sqlc.yaml). Regenerate with `make generate` (also runs `buf lint` and `buf generate`).

| Database | Go package | Output dir | Extra options |
|---|---|---|---|
| wallet | `walletdb` | `internal/wallet/walletdb` | `emit_json_tags`, `emit_empty_slices`, `emit_enum_valid_method`, initialisms `id`, `fx` |
| auth | `authdb` | `internal/auth/authdb` | — |
| transfer | `transferdb` | `internal/transfer/transferdb` | — |
| notification | `notificationdb` | `internal/notification/notificationdb` | — |
| webhook | `webhookdb` | `internal/webhook/webhookdb` | `emit_json_tags`, `emit_empty_slices`, initialisms `id`, `url` |

Type overrides (shared by all, via a YAML anchor):

| Database type / column | Go type |
|---|---|
| `uuid` | `github.com/google/uuid.UUID` |
| nullable `uuid` | `*uuid.UUID` |
| `timestamptz` | `time.Time` |
| `*.trace_context` | `go.opentelemetry.io/otel/propagation.MapCarrier` |
| `fx_quotes.rate` | `github.com/RISHII7/payments/internal/fx.Rate` |

All packages use `pgx/v5`. Generated code is committed; do not edit it by hand.

## Query catalog

**wallet** ([`db/wallet/queries`](../../db/wallet/queries))

| Query | Kind | What it does |
|---|---|---|
| `CreateAccount` | `:one` | Insert an account (wallet or system). |
| `GetAccount` | `:one` | By ID. |
| `GetSystemAccount` | `:one` | By `name` + `currency`, `kind = 'system'`. |
| `ListAccountsByOwner` | `:many` | A user's accounts by `created_at`. |
| `GetAccountBalance` | `:one` | Row from `account_balances`. |
| `LockAccount` | `:one` | `SELECT id ... FOR UPDATE`: row lock until commit. |
| `CreateQuote` | `:one` | Insert quote, `expires_at = now() + ttl_seconds`. |
| `LockQuote` | `:one` | Quote by ID and owner, `FOR UPDATE`, plus computed `expired`. |
| `UseQuote` | `:one` | Set `transaction_id`. |
| `GetWalletByCurrency` | `:one` | Owner's wallet in a currency. |
| `CreateHold` / `GetHold` / `LockHold` | `:one` | Insert, read, read `FOR UPDATE`. |
| `SettleHold` | `:one` | Set status, `settled_to`, `settle_tx_id`, `settled_at`, only `WHERE status = 'held'`. |
| `CreateTransaction` / `CreateEntry` | `:one` | Journal inserts. |
| `ListEntriesByAccount` | `:many` | `id < before_id ORDER BY id DESC LIMIT page_size`. |
| `BalanceBefore` | `:one` | Signed sum of an account's entries before a moment (statement opening balance). |
| `StatementPage` | `:many` | Keyset page `(created_at, id) > (after_at, after_id) AND created_at < until`, joined to `transactions.description`. |
| `TrialBalance` | `:many` | Debits and credits per currency and account (customer wallets grouped), with `ROLLUP` totals. |
| `InsertOutboxEvent` | `:exec` | Must run inside the business transaction. |

**auth** ([`db/auth/queries`](../../db/auth/queries)): `CreateUser`, `GetUser`, `GetUserByEmail`, `CreateRefreshToken`, `GetRefreshTokenForUpdate` (row lock so concurrent refreshes take turns), `RotateRefreshToken`, `RevokeFamily` (`:execrows`), `RevokeFamilyOf` (revoke the family of a token hash: logout).

**transfer** ([`db/transfer/queries`](../../db/transfer/queries))

| Query | What it does |
|---|---|
| `CreateTransfer` | Insert, `ON CONFLICT (user_id, idempotency_key) DO NOTHING RETURNING *`: no row means a retry. |
| `GetTransfer` / `GetTransferByKey` | Reads. |
| `ClaimTransfers` | Lease up to `batch_size` due unfinished transfers: `UPDATE ... SET next_attempt_at = lease_until, version = version + 1 WHERE id IN (SELECT ... FOR UPDATE SKIP LOCKED)`. |
| `AdvanceTransfer` | Move state only if `state` and `version` still match; reset `attempts`; `next_attempt_at = now() + wait_seconds`. |
| `RetryTransfer` | `attempts + 1`, new `next_attempt_at`, version check. |
| `InsertStep` | Append to `transfer_steps`. |
| `InsertDecision` | Append to `risk_decisions`. |
| `PaidBefore` | Has this user completed a transfer to this wallet? |
| `InsertOutboxEvent` | Outbox insert. |

**notification**: `InsertNotification` (`ON CONFLICT (event_id) DO NOTHING`, returns rows affected), `InsertDeadLetter`, `ListDeadLetters` (unreplayed, oldest first), `MarkReplayed`.

**webhook**: `CreateEndpoint`, `ListEndpoints` (never the secret), `DeleteEndpoint`, `FanOut` (one delivery per matching endpoint, `ON CONFLICT DO NOTHING`), `ClaimDue` (lease up to N due deliveries for one minute with `SKIP LOCKED`, returns URL and secret), `RecordAttempt`, `ListDeliveries` (last 50 for an endpoint the user owns), `Replay` (reset to pending, attempts 0, due now).

## Raw SQL outside sqlc

Some platform code issues SQL directly with pgx because it is shared across services:

| Code | Tables | Statements |
|---|---|---|
| [`outbox/relay.go`](../../internal/platform/outbox/relay.go) | `outbox` | `SELECT … FOR UPDATE SKIP LOCKED`, `UPDATE … SET published_at`, `LISTEN outbox`. |
| [`outbox/metrics.go`](../../internal/platform/outbox/metrics.go) | `outbox` | Pending count and lag gauges. |
| [`idempotency/store.go`](../../internal/platform/idempotency/store.go) | `idempotency_keys` | Claim, lock, take over, complete, release, cleanup. |
| [`jobs/jobs.go`](../../internal/platform/jobs/jobs.go), [`leader.go`](../../internal/platform/jobs/leader.go) | `job_runs` | Claim a slot, record outcome; `pg_advisory_lock(hashtext('wallet-jobs'))`. |
| [`wallet/reconcile.go`](../../internal/wallet/reconcile.go) | ledger, `holds`, `outbox`, `job_runs` | The five invariant checks and the discrepancy gauge. |
| [`audit/audit.go`](../../internal/platform/audit/audit.go) | `audit_log` | `INSERT`. |

## Known gaps

- **No outbox pruning.** Published outbox rows stay forever; only the partial index keeps the relay fast.
- **No freeze API.** `accounts.frozen` exists and is enforced, but is only set by hand.
- **No role management API.** `users.roles` can only be changed by an admin with SQL (and `auth_app` has no `UPDATE` on `users`).
- **Webhook secrets are stored in plaintext**, because the service must sign with them. Protect the `webhook` database accordingly.
- **`make migrate-up` uses the superuser by default.** Tables created that way are owned by `payments`, not `<svc>_owner`, so the default privileges for `<svc>_app` do not apply. Use the service's `-migrate` flag with the owner URL (as Compose and Helm do) for anything other than a throwaway local database.
- **One Postgres server.** Locally and in the kind cluster all five databases share one instance; isolation is by database and role, not by server.
