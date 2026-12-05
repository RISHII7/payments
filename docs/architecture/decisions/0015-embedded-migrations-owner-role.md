# 0015. Embed migrations in binaries, and run them as the owner role in a separate step

**Status:** Accepted

This record explains how database schemas are versioned, shipped and applied, and why the running service can't change its own schema.

## Contents

- [Context](#context)
- [Decision](#decision)
- [Consequences](#consequences)

## Context

The code and the schema must match exactly. If migrations live outside the image, a deploy can run new code on an old schema, or the reverse. If the service applies its own migrations as the same role it runs as, that role needs DDL rights forever, and a compromised service could drop the ledger's protections.

## Decision

- **Embed:** [`db/migrations.go`](../../../db/migrations.go) uses `//go:embed */migrations/*.sql`; `db.Migrations("wallet")` returns one service's files. "An image always carries exactly the schema its code was written for."
- **Apply separately:** each binary has a `-migrate` flag that applies pending migrations with golang-migrate (`pgx5://`) and exits ([migrate.go](../../../internal/platform/postgres/migrate.go)). golang-migrate holds an advisory lock, so concurrent runs are safe; `Up` with nothing to do is a no-op.
- **As the owner:** the migrate step connects as `<svc>_owner`; the service runs as `<svc>_app`, which has only `SELECT, INSERT, UPDATE, DELETE` granted by default privileges, minus explicit revokes (ledger, history and audit tables are insert-only; `auth_app` can't update users).
- **Where:** Compose runs `<svc>-migrate` containers that must complete successfully before the service starts; Helm runs a `migrate` init container with the owner URL from the `<svc>-db` Secret (`owner-url`).
- **Rules for migrations:** sequential numbered up/down pairs; transactional (`BEGIN`/`COMMIT`) except where Postgres forbids it (`CREATE INDEX CONCURRENTLY` alone in its file, [000010](../../../db/wallet/migrations/000010_entries_by_time.up.sql)); new states via `CHECK` constraints, not enums; constant column defaults to avoid table rewrites; system accounts are never dropped on down migrations because entries reference them.

```mermaid
sequenceDiagram
    participant K as Kubernetes or Compose
    participant I as init container, same image
    participant PG as Postgres
    participant S as service container
    K->>I: run with -migrate, URL as svc_owner
    I->>PG: advisory lock, apply pending migrations
    I-->>K: exit 0, schema version logged
    K->>S: start, URL as svc_app
    S->>PG: data only
```

## Consequences

**Easier**

- Rolling back an image rolls back the expected schema version with it; no separate migration artifact.
- The runtime role can't alter or drop anything.
- Integration tests apply the same embedded migrations as the owner ([testkit](../../../internal/platform/testkit/testkit.go)).

**Harder**

- Migrations must be backward-compatible with the previous version during rolling updates.
- Two database URLs (owner and app) per service to manage as secrets.
- `make migrate-*` targets need the golang-migrate CLI for manual work.
