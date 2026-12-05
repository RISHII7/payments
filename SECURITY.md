# Security Policy

Payments handles money and personal data, so security reports get priority. This page explains how to report a vulnerability, what is in scope, and what to expect. For how the system is secured, see the [security model](docs/security/security-model.md).

## Supported versions

| Version | Supported |
|---|---|
| `main` (latest commit) | Yes |
| Anything older | No: update to `main` first |

Images are tagged with the commit SHA they were built from (`ghcr.io/rishii7/payments/<service>:<sha>`), never `latest`.

## Reporting a vulnerability

**Please do not open a public issue, pull request or discussion for a security problem.**

Report it privately through GitHub's [private vulnerability reporting](https://github.com/RISHII7/payments/security/advisories/new) for this repository. Include:

- the affected service, endpoint, RPC, event or file;
- the commit or image tag you tested;
- steps to reproduce, or a proof of concept;
- the impact as you understand it, such as money created or lost, an account takeover, data exposure, or a denial of service;
- any request IDs (`X-Request-ID`) or trace IDs from your testing.

### What to expect

| Step | Target time |
|---|---|
| Acknowledgement of your report | 3 business days |
| Initial assessment and severity | 7 business days |
| Fix, or mitigation plan, for critical and high severity | 30 days |
| Public advisory, crediting you if you wish | When the fix is released |

## Scope

**In scope:** all code in this repository: the six services, the shared `internal/platform` packages, database migrations, the Helm chart, the Dockerfile and the CI workflow.

Issues of particular interest:

- creating, destroying or double-spending money, or getting the ledger out of balance;
- bypassing idempotency so that one request moves money twice;
- reading or moving another user's wallet, transfer, webhook endpoint or delivery;
- forging or replaying access tokens, refresh tokens or webhook signatures;
- calling an internal (mTLS) API without the right certificate, or the review API without the `reviewer` role;
- SSRF through webhook endpoint URLs;
- escaping a container's restrictions, or the database roles' privileges.

**Out of scope:**

- the development defaults, which are documented as development-only: the passwords in `deploy/postgres`, Grafana's anonymous admin access, Mailpit, the built-in exchange rates, and the development CA from `make certs`;
- reports that need a compromised host, cluster administrator or database superuser;
- denial of service by raw traffic volume;
- vulnerabilities in third-party dependencies with no demonstrated impact here (but do tell us if `govulncheck` misses one).

## Safe harbour

Good-faith research that follows this policy is welcome: stay within scope, use only accounts and data you created, avoid degrading service for others, and give us reasonable time to fix the problem before you disclose it. We will not pursue or support legal action against you for it.

## Security practices in this repository

- Dependencies are verified (`go mod verify`) and scanned with `govulncheck` on every pull request, every push to `main`, and every morning.
- GitHub Actions are pinned to commit SHAs, and jobs run with read-only permissions unless they need more.
- Protobuf contracts are checked for breaking changes on every pull request.
- Images are distroless, run as a non-root user with a read-only root filesystem, and drop all Linux capabilities.
- Secrets are mounted at runtime from `secrets/` (Compose) or Kubernetes Secrets, never baked into images. `.dockerignore` is an allowlist.

The [security model](docs/security/security-model.md) has the threat model, the trust boundaries, and the known gaps.
