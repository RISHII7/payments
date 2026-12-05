# 0011. Elect a leader with a Postgres advisory lock for scheduled jobs

**Status:** Accepted

This record explains how a daily job runs exactly once even though the wallet runs on several replicas.

## Contents

- [Context](#context)
- [Decision](#decision)
- [Consequences](#consequences)

## Context

The ledger reconciliation must run on a schedule (daily at 02:00 UTC by default). With two to four wallet replicas, a naive timer runs it on all of them. A separate scheduler would be another component to deploy and keep alive. Every replica already has Postgres.

## Decision

We will elect a leader with a session-level Postgres advisory lock and record every run ([internal/platform/jobs](../../../internal/platform/jobs/)):

1. **Election.** Each replica opens a **dedicated** connection (never pooled, since the pool would hand the session to someone else) and blocks on `SELECT pg_advisory_lock(hashtext('wallet-jobs'))`. The holder leads. It pings its session every 5 seconds; if the session dies, Postgres releases the lock, and the next replica leads. Gauge `jobs_leader` is 1 on the leader.
2. **Step-down order.** On shutdown: cancel the jobs, wait for them, then close the connection. Two leaders never run jobs at once.
3. **Schedule.** `Next(t)` is `At` past a multiple of `Every`, from midnight UTC, so every replica computes the same slots without talking.
4. **Belt and braces.** Each run claims `(job, slot)` in `job_runs` with `ON CONFLICT DO NOTHING`; a replica that wrongly thinks it leads still can't run a slot twice.
5. **Bounded runs.** A run's deadline is the next slot, so runs never overlap. The result (`succeeded`/`failed`, JSON summary) is written even if the context is cancelled. Counter `job_runs_total{job,status}`.

```mermaid
sequenceDiagram
    participant R1 as wallet replica 1
    participant R2 as wallet replica 2
    participant PG as Postgres
    R1->>PG: pg_advisory_lock wallet-jobs
    PG-->>R1: granted, R1 leads
    R2->>PG: pg_advisory_lock wallet-jobs
    Note over R2,PG: blocks
    R1->>PG: INSERT job_runs reconcile, 02:00 slot
    R1->>R1: run reconciliation
    R1->>PG: UPDATE job_runs succeeded, summary
    R1--xPG: crash, session ends
    PG-->>R2: lock granted, R2 leads
```

## Consequences

**Easier**

- No extra scheduler; leadership fails over in seconds.
- Run history is queryable (`make reconciliation`), and the metric `reconciliation_discrepancies` is read from it, so every replica reports the same value.

**Harder**

- Each replica holds one extra Postgres connection for the election.
- A slot missed while no replica is up is not run later; the next slot runs.
- Leadership is per lock name: a new job family needs its own name or shares `wallet-jobs`.
