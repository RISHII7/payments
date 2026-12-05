# 0016. Ship distroless, read-only containers, deployed by one Helm chart

**Status:** Accepted

This record explains how the services are packaged and run: one image recipe, minimal runtime, strict security context, and one chart for all six.

## Contents

- [Context](#context)
- [Decision](#decision)
- [Consequences](#consequences)

## Context

Six services share one module and one build. Every shell, package manager or writable path in an image is attack surface. Kubernetes needs probes, disruption budgets, spreading, autoscaling and secrets for each, and six hand-written manifests would drift.

## Decision

**Image** ([Dockerfile](../../../Dockerfile)): one multi-stage Dockerfile, `--build-arg SERVICE=<name>`.

- Build stage `golang:1.26.11-alpine` with module and build caches; `CGO_ENABLED=0`, `-trimpath`, `-ldflags "-s -w -X main.version=${VERSION}"`.
- Runtime `gcr.io/distroless/static-debian12:nonroot`: the binary, CA certificates, time zones; no shell, no package manager; user `nonroot`.
- `HEALTHCHECK` runs `/service -healthcheck` (the binary probes its own `/readyz`), every second during a 30 s start period, then every 10 s.
- [.dockerignore](../../../.dockerignore) is an allowlist: only `go.mod`, `go.sum`, `cmd/`, `db/`, `gen/`, `internal/`, never tests.
- Images are tagged with the git SHA or `git describe`, never `latest`.

**Runtime hardening** (Compose and Helm): `read_only` root filesystem, all capabilities dropped, no privilege escalation, non-root UID 65532, `seccompProfile: RuntimeDefault`, no service-account token; secrets mounted as files under `/run/secrets`, mode `0440`.

**Chart** ([deploy/helm/payments](../../../deploy/helm/payments/)): one `services:` map in `values.yaml` renders, per service, a ConfigMap (shared env merged with the service's, plus `<SVC>_DRAIN_DELAY`), a Deployment (rolling update `maxSurge 1, maxUnavailable 0`, topology spread, startup/liveness/readiness probes, `GOMEMLIMIT` from the memory limit, migrate init container, checksum annotation so config changes restart pods), a Service, a headless `-grpc` Service when there's a gRPC port, an optional public Service, a PodDisruptionBudget (`maxUnavailable: 1`), and an HPA when `autoscaling` is set.

```mermaid
flowchart LR
    V["values.yaml services map"] --> CM["ConfigMap"]
    V --> D["Deployment"]
    V --> S["Service"]
    V --> HG["headless -grpc Service"]
    V --> PUB["public Service"]
    V --> PDB["PodDisruptionBudget"]
    V --> HPA["HorizontalPodAutoscaler"]
    CM -->|"checksum annotation"| D
    D --> INIT["init: -migrate as owner"]
    D --> MAIN["container: distroless, read-only"]
```

## Consequences

**Easier**

- Small images with almost nothing to exploit; the same image runs in Compose, CI, and Kubernetes.
- Adding a service to the cluster is a block in `values.yaml`.
- Graceful rollouts: drain delay plus shutdown timeout fit within `terminationGracePeriodSeconds: 30`.

**Harder**

- No shell for debugging inside containers: use logs, traces, metrics and pprof over mTLS.
- Services must write nothing to disk.
- The chart assumes Secrets (`<svc>-tls`, `<svc>-db`, `auth-*-key`, `postgres`) created out of band (`make k8s-secrets`).
