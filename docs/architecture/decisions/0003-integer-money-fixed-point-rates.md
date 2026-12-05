# 0003. Represent money as int64 minor units, and FX rates as fixed-point int64

**Status:** Accepted

This record explains why no amount or exchange rate is ever a floating-point number.

## Contents

- [Context](#context)
- [Decision](#decision)
- [Consequences](#consequences)

## Context

`0.1` has no exact binary value. A float64 rate times a million dollars produces an error of real cents. JSON numbers are float64 in most languages that read them. And currencies differ: a dollar has 100 cents, a yen has no minor unit, a Kuwaiti dinar has 1,000 fils.

## Decision

We will represent:

- **Amounts** as `int64` counts of the currency's minor unit, always paired with an ISO 4217 code: `Money{Amount, Currency}` ([service.go](../../../internal/wallet/service.go)); `amount_minor` in protobuf. `1050 USD` is $10.50; `1500 JPY` is ¥1,500.
- **Rates** as `fx.Rate`, an `int64` of ten-billionths (`RateDecimals = 10`): `0.9215` is `9_215_000_000` ([rate.go](../../../internal/fx/rate.go)). Parsed from decimal strings exactly; serialized as JSON **strings**, like `"0.9215"`.
- **Conversion arithmetic** in `math/big`, with explicit rounding ([convert.go](../../../internal/fx/convert.go)):
  - what we pay out rounds **down** (`fx.Down`);
  - what we charge rounds **up** (`fx.Up`, `Cost`, `Fee`);
  - results that don't fit `int64` are `ErrTooLarge`.
- **Formatting** by digit manipulation using each currency's exponent (`fx.Format`): `1500 USD` → `15.00`, `-5 USD` → `-0.05`, `1500 KWD` → `1.500`.
- A per-operation cap, `MaxAmount = 100_000_000` minor units, which catches typos and keeps sums far from overflow.

```mermaid
flowchart LR
    S["sell 10000 USD cents"] --> F["scale by rate and exponents"]
    F --> M["big.Int multiply and divide"]
    M --> R{"remainder?"}
    R -->|"payout: Down"| D["9215 EUR cents"]
    R -->|"charge: Up"| U["round up one minor unit"]
```

## Consequences

**Easier**

- Ledger sums are exact; reconciliation can demand equality, not "close enough".
- Rounding direction is a visible, tested decision ([fx_test.go](../../../internal/fx/fx_test.go)) that always favors the books: "the fraction of a cent in between is never ours to give away".
- Clients in any language read rates without precision loss.

**Harder**

- Every API caller must know the currency's exponent to display amounts.
- Adding a currency means adding its exponent to `exponents` and its system accounts in a migration.
- Rates finer than ten decimal places can't be represented (more than any provider quotes).
