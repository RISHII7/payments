# 0014. Carry OpenTelemetry traces through the outbox and NATS

**Status:** Accepted

This record explains how one trace follows a transfer from the HTTP request, through asynchronous saga steps and events, to the email and the webhook.

## Contents

- [Context](#context)
- [Decision](#decision)
- [Consequences](#consequences)

## Context

HTTP and gRPC instrumentation propagate trace context automatically. But a transfer's real work happens later: the saga step runs seconds after the request, from a database row; the event is published by a relay from another row; consumers receive it from NATS. Without help, each of those starts a new, unconnected trace, and nobody can see a transfer end to end.

## Decision

We will use OpenTelemetry with W3C trace context ([telemetry](../../../internal/platform/telemetry/)) and **persist** the context wherever work is deferred:

| Hop | Carrier |
|---|---|
| HTTP | `otelhttp`, via `httpx.Observe`; the gateway **links** client contexts but starts its own trace (`WithPublicEndpointFn`) |
| gRPC | `otelgrpc` stats handlers |
| Transfer row → saga step | `transfers.trace_context` (jsonb), `telemetry.Carry` at create, `Extract` per step: each step is a span `saga <step>` |
| Change → outbox → relay | `outbox.trace_context`; the relay's `publish <subject>` span is a producer span in that trace |
| Relay → NATS → consumer | Message headers via `natsx.HeaderCarrier`; consumers start `process <subject>` / `fan out <subject>` consumer spans |
| Queries | `queryTracer` span per query (SQL text, never arguments), only inside an existing trace |
| SMTP | Manual `smtp send` client span |

Export is OTLP/HTTP to `OTEL_EXPORTER_OTLP_ENDPOINT`; unset means tracing is off (tests need no collector). Sampling: parent-based, 100% in development, 10% in production, decided once at the root. Every log line carries `trace_id` and `span_id`.

```mermaid
flowchart LR
    R["POST /v1/transfers span"] --> TC[("transfers.trace_context")]
    TC --> S1["saga hold span"]
    S1 --> G1["gRPC Hold span"]
    G1 --> Q1["SQL spans"]
    TC --> S2["saga capture span"]
    S2 --> OB[("outbox.trace_context")]
    OB --> P["publish span"]
    P --> H[["NATS headers"]]
    H --> C1["process span: notification"]
    H --> C2["fan out span: webhook"]
    C1 --> SM["smtp send span"]
```

## Consequences

**Easier**

- Jaeger shows a whole transfer, including retries (each delivery or step attempt is its own span) and the time spent waiting between steps.
- Logs from every service can be joined by `trace_id`.

**Harder**

- Two more columns (`trace_context`) and the discipline to call `Carry`/`Extract` at every deferred hop.
- Long-lived traces (a 24-hour review) produce spans far apart in time.
- Sampling at 10% in production means most transfers aren't traced.
