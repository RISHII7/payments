# Contributing to Payments

Thank you for helping. This guide explains how the project is organised, how to set it up, and what a change needs before it can be merged. Payments moves money, so the bar for correctness is high. The rules below exist to keep every cent accounted for.

## Contents

- [Ground rules](#ground-rules)
- [Setting up](#setting-up)
- [Branches and workflow](#branches-and-workflow)
- [Commit messages](#commit-messages)
- [Pull request checklist](#pull-request-checklist)
- [Code conventions](#code-conventions)
- [Money and ledger rules](#money-and-ledger-rules)
- [Database changes](#database-changes)
- [API and contract changes](#api-and-contract-changes)
- [Events](#events)
- [Tests](#tests)
- [Documentation](#documentation)
- [Reporting bugs and proposing features](#reporting-bugs-and-proposing-features)

## Ground rules

- Be kind and constructive: see the [Code of Conduct](CODE_OF_CONDUCT.md).
- Never report a security vulnerability in a public issue: follow [SECURITY.md](SECURITY.md).
- Never commit secrets. `secrets/` is in `.gitignore`. Keys and certificates are generated locally with `make keys` and `make certs`.
- Keep a change focused. One feature or fix per pull request is easier to review, and to revert.

## Setting up

Follow [docs/development/getting-started.md](docs/development/getting-started.md). In short:

```bash
make keys certs
docker compose up -d          # Postgres, Redis, NATS, Mailpit, Jaeger, Prometheus, Grafana
make run-wallet ARGS=-migrate # apply the wallet's embedded migrations, then exit
make run-wallet               # and the other run-* targets, in separate terminals
```

You need Go 1.26.11 (the exact version in `go.mod`, which CI uses) and Docker. To regenerate code, you also need `sqlc`, `buf`, `protoc-gen-go` and `protoc-gen-go-grpc`.

## Branches and workflow

```mermaid
gitGraph
    commit id: "main"
    branch develop
    checkout develop
    branch feature/my-change
    checkout feature/my-change
    commit id: "feat: ..."
    commit id: "test: ..."
    checkout develop
    merge feature/my-change
    checkout main
    merge develop id: "release"
```

- `main` is what ships. CI builds and pushes images for every commit on it.
- `develop` collects finished work. Larger efforts use an `epic/<name>` branch that features merge into first.
- Work on `feature/<short-name>` or `fix/<short-name>`, branched from `develop`, and open the pull request against `develop`.

## Commit messages

Use [Conventional Commits](https://www.conventionalcommits.org), with the service or area as the scope, as the history already does:

```text
feat(transfer): implement fraud & risk screening engine
fix(ci): lowercase GitHub repository name for GHCR OCI image tags
perf(platform): add pprof profiling and proxy buffer pooling
```

Types: `feat`, `fix`, `perf`, `refactor`, `test`, `docs`, `chore`, `ci`. Scopes: `wallet`, `auth`, `transfer`, `notification`, `webhook`, `gateway`, `platform`, `fx`, `k8s`, `ci`, `security`, `observability`, and so on.

## Pull request checklist

Every pull request runs the CI workflow in [.github/workflows/ci.yml](.github/workflows/ci.yml). Run the same checks locally first:

```bash
go vet ./...
go tool staticcheck ./...
go mod verify
go tool govulncheck ./...
buf lint                      # and buf breaking --against '.git#branch=develop' for proto changes
make test                     # unit tests
make test-race                # every test, with containers, under the race detector
```

Before you ask for a review, confirm:

- [ ] The change builds, and all of the checks above pass.
- [ ] New behaviour has tests, and a bug fix has a test that failed before the fix.
- [ ] Anything that touches money has an integration test against a real Postgres.
- [ ] Generated code is regenerated (`make generate`) and committed.
- [ ] New configuration has a default, validation in `loadConfig`, and an entry in [docs/operations/configuration.md](docs/operations/configuration.md).
- [ ] New metrics, endpoints, events or error codes are documented in `docs/`.
- [ ] [CHANGELOG.md](CHANGELOG.md) has a line under **Unreleased**.

## Code conventions

These are the patterns the codebase already follows. New code should look like the code around it.

- **Layers.** `cmd/<service>/main.go` wires dependencies. Handlers translate HTTP or gRPC into calls on a `Service`, which validates input and enforces the rules. A `Store` owns transactions and wraps the sqlc-generated queries. Handlers hold no business rules.
- **Errors.** Return errors from `apperr`: `ValidationError` for bad input (collect every field problem, then return `v.Err()`), `NewRule` for business rules with a stable code, and wrap `ErrNotFound`, `ErrConflict`, `ErrUnauthenticated` or `ErrForbidden`. Only `httpx.classify` and `grpcx.ToStatus` turn errors into status codes. HTTP handlers are `httpx.HandlerFunc`s that return their error.
- **Ownership.** Act for a user with `Service.As(user)`. Someone else's resource is a `404`, never a `403`: to the caller, it doesn't exist.
- **Configuration** comes from environment variables through `internal/platform/config`. Every value has a sensible default except secrets, and every problem is reported at once.
- **Logging** uses `log/slog` with context (`InfoContext`, `WarnContext`, and so on), so request IDs, user IDs and trace IDs appear on every line. Never log secrets, tokens, passwords or full card-like data.
- **SQL** lives in `db/<service>/queries/*.sql`, and Go code is generated with sqlc. No ORMs. Name every query.
- **Comments** explain *why*, in plain sentences, like the existing ones.
- **Formatting** is `gofmt`. `staticcheck` runs with the configuration in [staticcheck.conf](staticcheck.conf).

## Money and ledger rules

These are non-negotiable:

1. Money is an `int64` number of **minor units** (cents, or yen), always paired with its currency. Never use a float, anywhere.
2. Exchange rates are `fx.Rate`: fixed-point, with ten decimals. Use `fx.Convert`, `fx.Cost` and `fx.Fee`. Round **down** what the platform pays out, and **up** what it charges.
3. Every movement of money is one balanced transaction, posted with `insertTransaction` inside `Store.inTx`. Each currency must balance on its own.
4. Never `UPDATE` or `DELETE` ledger rows. Fix a mistake with a reversing transaction.
5. Lock every account a transaction touches before reading its balance, with `lockInOrder`, so locks are always taken in the same order.
6. Anything that moves money is idempotent: an `Idempotency-Key` at the API, or a caller-chosen ID such as a hold ID.
7. An event that describes a change is written to the outbox **in the same transaction** as the change.

## Database changes

- Create a migration with `make migrate-new SERVICE=<service> name=<what_it_does>`, then write both the `up` and the `down` file.
- Migrations run as the `<service>_owner` role. The service itself runs as `<service>_app`, which may read and write data but never change the schema. Keep it that way: grant only what the app needs, and `REVOKE` what it must never do.
- Wrap multi-statement migrations in `BEGIN; ... COMMIT;`. The exception is `CREATE INDEX CONCURRENTLY`, which must be alone in its file.
- Prefer a `CHECK` constraint to an enum for states that will grow.
- Seeded system accounts stay when a migration is rolled back: ledger entries still refer to them.
- Update [docs/data/data-model.md](docs/data/data-model.md).

## API and contract changes

- **REST:** additive changes only within `/v1`. Document every endpoint in [docs/api/rest.md](docs/api/rest.md) and add an example to [`api/`](api/).
- **gRPC:** `buf lint` must pass, and `buf breaking` refuses breaking changes in pull requests. A breaking change means a new package, such as `wallet.v2`, served next to `wallet.v1`.
- New error codes go in [docs/api/errors.md](docs/api/errors.md). Clients branch on codes, so never change an existing one.

## Events

- An event type names the service, what happened, and a version: `wallet.transfer.completed.v1`.
- Never change the meaning of an existing version's data. Publish a new version next to the old one.
- Consumers must be idempotent: they key on the event ID.
- Document new events in [docs/api/events.md](docs/api/events.md).

## Tests

- Unit tests must pass with `-short`, without Docker.
- Integration tests use `internal/platform/testkit`, which starts real Postgres (with every service's roles and migrations), NATS and Redis in containers, once per package, from `TestMain`.
- Concurrency matters: if your code takes locks, write a test that runs many goroutines against it and checks an invariant afterwards. The ledger tests do this.
- If you change transfers, sagas, the outbox or consumers, run the chaos game day locally: `make chaos-up`, then `go run ./cmd/chaos -faults chaos/gameday.sh`.

See [docs/development/testing.md](docs/development/testing.md).

## Documentation

Documentation lives in [`docs/`](docs/README.md) and is part of the change. Diagrams are Mermaid, so they render on GitHub and are reviewed as text. If behaviour changes, the docs change in the same pull request.

## Reporting bugs and proposing features

- **Bugs:** open an issue with what you did, what you expected, what happened, the request ID (`X-Request-ID`) or trace ID if you have one, and the version (`git describe`).
- **Features:** open an issue describing the problem first, then the proposed change. For anything architectural, add an Architecture Decision Record under [docs/architecture/decisions/](docs/architecture/decisions/README.md).
