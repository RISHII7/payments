# 0006. Run transfers as orchestrated sagas over wallet holds

**Status:** Accepted

This record explains how a transfer, which spans the transfer and wallet services and may wait a day for a human, moves money safely without a distributed transaction.

## Contents

- [Context](#context)
- [Decision](#decision)
- [Consequences](#consequences)

## Context

A transfer must be screened for risk, may wait up to 24 hours for a reviewer, and must take money from one wallet and give it to another. The transfer state lives in the transfer database; the money lives in the wallet database. There is no transaction across both ([0001](0001-microservices-database-per-service.md)). Any process can crash between steps; the wallet can be unreachable; a timeout doesn't say whether the call happened.

## Decision

We will run each transfer as an **orchestrated saga** whose state is a row in `transfers`, driven by an orchestrator in the transfer service ([saga.go](../../../internal/transfer/saga.go), [store.go](../../../internal/transfer/store.go)).

1. **Holds, not direct debits.** The wallet offers `HoldService` ([wallet.proto](../../../proto/wallet/v1/wallet.proto)): `Hold` moves money from the sender into a `holds` system account; `Capture` pays it to the receiver; `Release` gives it back. While held, the money is out of the sender's spendable balance but nobody else's yet.
2. **State machine as data.** States `pending`, `in_review`, `funds_held`, `completed`, `compensating`, `failed`, `reversed`; legal transitions in `transitions`; each state's step, success state and rejection state in `saga`. `state` is a `CHECK`, not an enum, so the saga can grow (it did: `in_review` arrived in [migration 000004](../../../db/transfer/migrations/000004_risk.up.sql)).
3. **Idempotent steps.** The hold ID **is** the transfer ID. Repeating a hold with the same terms, or a capture or release that already happened the same way, is a no-op.
4. **Leases.** `ClaimTransfers` takes up to 10 due rows `FOR UPDATE SKIP LOCKED` and pushes `next_attempt_at` 10 seconds ahead. A crashed worker's claim simply expires.
5. **Optimistic concurrency.** Every update bumps `version`; `AdvanceTransfer` applies only if `state` and `version` still match, else `ErrStale`.
6. **Atomic progress.** Advancing writes the new state, a `transfer_steps` history row, any extra (review decision, audit row) and the outbox event in one transaction.
7. **Failures vs rejections.** A final refusal from the wallet (`FailedPrecondition` with a reason, `NotFound`, `InvalidArgument`) is a rejection that moves to the rejected state; anything else is retried with exponential backoff (1s doubling to 1 minute, jittered). Release has no rejected state: it is retried until it works.

```mermaid
stateDiagram-v2
    [*] --> pending
    pending --> funds_held: hold ok, allowed
    pending --> in_review: hold ok, review
    pending --> failed: denied or hold rejected
    in_review --> funds_held: approved
    in_review --> compensating: rejected or timed out
    funds_held --> completed: capture ok
    funds_held --> compensating: capture rejected
    compensating --> reversed: release ok
```

## Consequences

**Easier**

- The API answers `202` in milliseconds; the work happens in the background.
- Any replica can resume any transfer after a crash ([TestSagaResumesAfterCrash](../../../internal/transfer/saga_test.go)); the chaos game day kills both services mid-flight and checks that nothing is stuck.
- Every try is recorded, so stuck or slow sagas are diagnosable ([chaos/saga.sql](../../../chaos/saga.sql)).

**Harder**

- Clients must poll `GET /v1/transfers/{id}` or rely on webhooks and emails for the outcome.
- Money is briefly in the `holds` account; reconciliation checks it equals open holds.
- Compensation is a forward action (release), not a rollback: a capture that succeeded can't be undone by the saga.
- If the hold step fails and is retried, screening runs again and records another decision row.
