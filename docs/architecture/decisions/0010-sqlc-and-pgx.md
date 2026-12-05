# 0010. Write SQL, generate Go with sqlc, run it with pgx

**Status:** Accepted

This record explains why there is no ORM: queries are SQL files, and Go code is generated from them.

## Contents

- [Context](#context)
- [Decision](#decision)
- [Consequences](#consequences)

## Context

The ledger leans on Postgres features: deferred constraint triggers, `FOR UPDATE SKIP LOCKED`, partial and covering indexes, `ROLLUP`, row-value keyset pagination, `LISTEN/NOTIFY`, advisory locks, `make_interval`. An ORM would hide or fight most of them, and would make it hard to see exactly what runs against the money tables.

## Decision

We will write every query as SQL in `db/<service>/queries/*.sql` with sqlc annotations (`-- name: GetHold :one`), generate type-safe Go into `internal/<service>/<service>db` ([sqlc.yaml](../../../sqlc.yaml)), and run it on `pgx/v5` pools ([postgres.go](../../../internal/platform/postgres/postgres.go)).

- Schemas come from the migrations themselves, so the generated code matches the real database.
- Type overrides: `uuid` → `uuid.UUID` (nullable → `*uuid.UUID`), `timestamptz` → `time.Time`, `*.trace_context` → `propagation.MapCarrier`, `fx_quotes.rate` → `fx.Rate`.
- Generated models double as domain types through aliases (`type Account = walletdb.Account`), so callers import only the domain package.
- A few dynamic or cross-cutting statements live in Go as raw SQL (outbox relay, idempotency, jobs, reconciliation checks).
- Pools: 2 warm connections minimum, configurable max (default 10), 1-hour lifetime with 5-minute jitter, 15-minute idle, 30-second health checks, 5-second connect timeout, a span per query named after its sqlc name.
- Transactions explicitly request `READ COMMITTED` where row locks rely on it; snapshots for reports use `REPEATABLE READ, READ ONLY`; serialization failures and deadlocks are retried ([retry.go](../../../internal/platform/postgres/retry.go)).

```mermaid
flowchart LR
    M["db/svc/migrations/*.sql"] --> S["sqlc generate"]
    Q["db/svc/queries/*.sql"] --> S
    S --> G["internal/svc/svcdb/*.go"]
    G --> ST["Store"]
    ST --> P["pgxpool"]
    P --> PG[("Postgres")]
```

## Consequences

**Easier**

- What you read in the `.sql` file is what runs; `pg_stat_statements` and traces show the same names.
- Compile-time types for every query's parameters and rows.
- Full use of Postgres.

**Harder**

- Changing a query means `make generate` and committing generated files.
- Dynamic SQL is hand-written.
- Developers need to be comfortable with SQL.
