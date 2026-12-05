# 0012. Make risk rules pure functions of pre-gathered signals

**Status:** Accepted

This record explains how fraud screening is structured so that it is fast, explainable and testable, and what it does when its data is unavailable.

## Contents

- [Context](#context)
- [Decision](#decision)
- [Consequences](#consequences)

## Context

Every transfer must be screened before money moves. Rules need data from several places: Redis (recent velocity), the wallet (receiver frozen, receiver age), the transfer database (paid this wallet before), and FX rates (to compare amounts in one currency). Rules that each did their own I/O would be slow, hard to test, and would fail in different ways. The risk team needs to tune thresholds without a release, and needs to know **why** a transfer was stopped.

## Decision

We will split screening into two phases ([screen.go](../../../internal/transfer/screen.go), [risk](../../../internal/transfer/risk/)):

1. **Gather** `Signals` once: amount in US cents (rounded up), velocity count and amount from an atomic Redis Lua sliding window, receiver frozen and age from `DescribeWallet`, `PaidBefore` from the transfers table.
2. **Evaluate** pure rules: `Check{Name, Decision, Match}`. The engine runs every rule in order, even after a deny ("a record of everything that was wrong is worth more than the microseconds we'd save"), and returns the strongest decision (`allow < review < deny`) with every reason.

Thresholds are `risk.Limits` from environment variables (`TRANSFER_RISK_*`). Decisions and reasons are stored in `risk_decisions` and counted in `risk_decisions_total{decision}`.

**Never fail open with money:** if Redis doesn't answer, `RecentUnknown` is set and the `velocity_unknown` rule sends the transfer to review, rather than allowing it, and rather than stopping every payment.

```mermaid
flowchart LR
    subgraph gather["Gather: I/O"]
        FX["FX rate"] --> SIG["Signals"]
        RD["Redis velocity"] --> SIG
        WL["DescribeWallet"] --> SIG
        DB["PaidBefore"] --> SIG
    end
    subgraph evaluate["Evaluate: pure"]
        SIG --> R1["receiver_frozen deny"]
        SIG --> R2["velocity_count deny"]
        SIG --> R3["velocity_amount review"]
        SIG --> R4["velocity_unknown review"]
        SIG --> R5["large_amount review"]
        SIG --> R6["new_wallet review"]
        SIG --> R7["new_recipient review"]
        R1 --> MAX["max decision, all reasons"]
        R2 --> MAX
        R3 --> MAX
        R4 --> MAX
        R5 --> MAX
        R6 --> MAX
        R7 --> MAX
    end
```

## Consequences

**Easier**

- Rules are table-tested without any infrastructure ([risk_test.go](../../../internal/transfer/risk/risk_test.go)).
- Every decision is explainable from its stored reasons.
- New rules are one `Check` each; thresholds change by configuration.
- The velocity window is shared across replicas and counts a retried transfer once (`ZADD NX`).

**Harder**

- Signals must be gathered even when an early rule would deny.
- A missing receiver wallet is a rejection during screening (`wallet_not_found`), before any rule.
- Redis outages turn into reviewer workload.
