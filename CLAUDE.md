# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

## What this repository is

Echo is a payments platform built one stage at a time. The documentation in `docs/` is the specification, not commentary: it is written before the code, and the code is measured against it.

- `docs/00-constitution.md` — twelve articles that must never be false. A change that breaks one is rejected, whatever feature it delivers.
- `docs/phases/00-foundations.md` … `09-hub-and-pilot.md` — the ten build stages. A phase document is the scope: work not in it is not in scope for that stage, and each has a "What NOT to build yet" section that is binding.
- `docs/reference/` — living documents: ledger model, data model, API, events, errors, testing, observability, security, environments.
- `docs/adr/` — accepted decisions, immutable once merged; supersede with a new ADR rather than editing.

Read the constitution before changing anything that touches money.

**Current state: Stages 0–9 (the code half).** Eight services: the platform plus a `feed` projection service for the back office. Everything through the rail, plus the back-office hub: an event feed with an `as_of` watermark, six commands (review hold, release, dispute, statement, settle an unknown transfer, settle a refused posting) with audit rows, and the threat model in ADR 0010. The pilot itself — pen test, restore drill, go/no-go — is process, not code.

## Commands

| Command | What it does |
|---|---|
| `make verify` | What CI runs: gofmt check, `go vet`, staticcheck, sqlc freshness, race tests, build |
| `make test` | Unit tests only; no Docker |
| `make test-race` | Unit tests under the race detector |
| `make test-integration` | Tests behind the `integration` build tag, against real containers |
| `make build` | Every service binary into `bin/`, stamped with `git describe` |
| `make up` | Stack, build, migrate, and run all seven services |
| `make logs` / `make down` / `make reset` | Follow logs; stop; destroy volumes and rebuild |
| `make migrate` | Apply every service's embedded migrations |
| `make vuln` | Known vulnerabilities this code can reach; needs the network |
| `make generate` | Regenerate the sqlc queries; `make verify` fails when they are stale |
| `make keys` | Development Ed25519 keys under `secrets/` (token signing, and a caller key per calling service) |
| `make seed-operator` | Create the two local operator accounts (`ops@echo.local`, `ops2@echo.local`) |
| `make images` / `make images-up` | Build the eight images, then run the platform from them |
| `make helm-lint` / `make k8s-secrets` | Lint the chart; create its Kubernetes Secrets |
| `make test-contract` | Envelope schema and event catalogue |
| `make test-e2e` | One user journey against the running stack |
| `make fuzz` | Four fuzz targets, `FUZZTIME` each |
| `make loadtest-up` / `make loadtest` | The stack with rate limits scaled, then load with an invariant check |
| `make chaos` | Kill the saga worker and NATS under load, then assert nothing was lost |
| `make restore-drill` | Lose the database under load and restore it from a backup, on a separate stack (`echo-restore`) |
| `make test-stack` | End-to-end, load and chaos on a separate stack (`STACK=echo-test`); the local data is untouched |

A single test:

```bash
go test -run TestDrain ./internal/platform/httpserver
go test -tags=integration -run TestApplyFromEmpty ./internal/platform/migrate
```

`staticcheck` is pinned in `go.mod`, so it runs as `go tool staticcheck ./...` with nothing to install.

Integration tests are separated by build tag, not by `-short`: `make test` never needs Docker, and a test that needs a database says so in its build constraint.

## Architecture

Seven services in one module (`github.com/donaina/echo`), each with its own PostgreSQL database:

| Service | Owns |
|---|---|
| `gateway` | The only public surface: routing, token checks, rate limits. No database. |
| `auth` | Users, credentials, sessions. |
| `wallet` | Accounts, transactions, entries, holds — the authoritative money state. |
| `transfer` | Transfer lifecycle and saga state. Owns no balance. |
| `notification` | Email and SMS delivery state. |
| `webhook` | Partner subscriptions, signed deliveries, replay. |
| `recon` | Reconciliation runs and breaks. Owns no money movement. |
| `feed` | The back office's projection of events. Owns nothing; rebuildable. |

Services talk over the wire — HTTP, and gRPC where a contract justifies it — and over NATS JetStream. They never import each other.

`internal/platform` is the only shared code: `config`, `errors`, `logging`, `telemetry`, `httpserver`, `postgres`, `migrate`, `testkit`, and the `boundaries` test. It must not import a service, and the boundaries test enforces both directions of that rule.

### How a service is wired

`cmd/<service>/main.go` is wiring only: load configuration, connect, apply migrations when run with `-migrate`, verify the database is current, set up telemetry, register readiness checks, and serve until SIGTERM. `httpserver` owns the lifecycle every service shares: timeouts, request and correlation ids, tracing, panic recovery, access logging, metrics, probes, drain and graceful shutdown.

Each service embeds its migrations (`db/<service>/migrations.go` plus goose SQL files). A service refuses to start when its database is behind the binary's migrations; it never serves a schema older than the code that expects it.

### Invariants that shape the code

These are the constitution's articles where they affect daily work:

- Money is `int64` minor units with a currency. Never a float, a decimal, or an amount without its unit.
- A balance is derived from entries. Never add a stored balance column; performance is addressed with verified checkpoints, and only in S6.
- A debit is checked and written under the account's row lock. The lock, not the isolation level, is the guarantee (ADR 0009), and every entry writer — including a reversal — takes it, in ascending account-ID order.
- Every transaction's entries sum to zero per currency. The ledger is append-only; corrections are reversals. The database enforces both with triggers: passing the Go layer is not enough.
- Every money write is idempotent. A timeout is `Unknown`, never `Failed`; `internal/platform/errors` maps `context.DeadlineExceeded` to `outcome_unknown` and no code may collapse that into a retryable failure.
- Events leave through the transactional outbox. Never publish to NATS from a request path.
- One owner per fact: no cross-service database access, no shared tables, no shared domain models.

## Conventions

- **Errors**: return a typed `*errors.Error` built from the code enum in `internal/platform/errors`. Adding a code requires adding it to `docs/reference/errors.md` — a test fails otherwise.
- **Config**: no `os.Getenv` outside `internal/platform/config`. Read once at startup; fail with the variable's name. A value that could be wrong in production has no default.
- **Logs**: structured `slog` carrying `request_id` and `correlation_id`. No amounts, account numbers, tokens, or request bodies in log lines.
- **Metrics**: named `echo_<subsystem>_<name>_<unit>`. Labels stay bounded — route patterns, never raw paths or account ids.
- **Migrations**: goose, one directory per service, forward-only in production. Adding a non-null column to a large table is three migrations, not one.
- **Money writes**: a balance-checked movement goes through `withAccountLocks`; it is the only path that takes `FOR UPDATE`, and it locks in sorted order. Do not add another writer of entries that bypasses it. Entries are written by `postWith`, which stamps them after each account's latest entry; an entry stamped behind a checkpoint is never counted.
- **Idempotency**: every HTTP money write is wrapped in `internal/platform/idempotency` and requires `Idempotency-Key`; holds, captures and reversals are idempotent by their own identity instead. Inside the money transaction, `bindKey` commits the key with the resource it created; a new writer that skips it can run twice after a failure. A new money route without one of the two is a bug.
- **Sagas**: the transfer service owns lifecycle state and no balance. Every step is safe to repeat, many run at once, none outlives its lease, and a timeout from the remote destination is `Unknown` — never compensate it. The hold is captured only after the destination applies the transfer, and each decision is a saved state before it is acted on (ADR 0011).
- **Events**: build every envelope with `internal/platform/events.New`; write it to the service's own `outbox` in the same transaction as the fact; publish only through `internal/platform/outbox`. Never publish to NATS from a request path. Consumers dedupe on `event_id` in their own `inbox` table, in the same transaction as the effect.
- **Posting**: money that enters or leaves the platform (funding, withdrawal, an inbound credit, the capture of an outbound transfer) creates a posting in the same transaction as its entries; internal transfers do not post. A reversal posts only if its original did, and is sent only once the core has booked that. A posting sends a business operation (never GL legs), is retried until answered, enquired about when unknown, and blocks when the account has no core mapping. One wallet at a time holds a posting, and the core's answer to it is final, except a refusal settled by command. A core rejection freezes the account, and only that command reopens it (ADR 0013).
- **Rail**: outbound goes through the saga with name enquiry before the hold; an unmapped switch code is `unknown`; a duplicate code is probable-duplicate and goes to enquiry. The instruction is recorded before it is sent; once that row exists only the switch's answer may reject it. Inbound is deduped on `(session, direction, instruction)` and the wallet credit is idempotent on the instruction id — a duplicate delivery answers success and credits nothing. The wallet's `rail_credits` table holds that after the idempotency key expires: one credit per instruction id, written in the same transaction, with the session's business date as its value date. Never answer the switch with success for a credit that was not written. A frozen account is credited; suspense is only for an account that is unknown or closed (ADR 0014).
- **Holds**: a hold is committed before its transfer may be sent, and a committed hold never expires; only the saga captures or releases it. Capturing one ignores the account's status, because the money may already have left (ADR 0011).
- **Reconciliation**: `recon` reads postings from the wallet over the wire and the statement from the core adapter; it owns breaks, not money. A booking is matched to its posting whatever the posting's status, so one not yet acknowledged is never "missing". Every past day needs a successful run made after its cut-off; recon tries until it has one. A rail day closes itself at its cut-off; a settled day whose instructions change is closed and reconciled again; `closed_at` says which version a run compared. A break is resolved with an actor, a note and evidence, and never by editing a ledger.
- **Commands**: the back office gets six, no more; a seventh needs an ADR. Settling an unknown transfer takes two different operators and records an answer, never a movement (ADR 0012). Settling a refused posting as booked takes the core's own answer; reversing one takes two operators, never touches money the switch moved, and never overdraws (ADR 0013). Every command carries a reason, is attributed, is idempotent by its key, and writes an audit row in its own transaction — never after it, and never ignoring a failure. A review hold never expires and no automatic path may capture it; operators place holds, they never withdraw.
- **Webhooks**: the partner gets the envelope verbatim, signed `t=...,v1=...`; a private or untrusted destination is refused at subscribe time and again at connect time. Secrets are encrypted at rest and returned once.
- **Identity**: the gateway verifies access tokens against auth's JWKS and signs a 30-second caller assertion (`internal/platform/caller`); a service verifies it against `secrets/trust`-style public keys and decides ownership itself. Never trust `X-Echo-Caller` from a client, and never make an authorisation decision at the gateway that needs an account row — the wallet does that, under its lock.
- **Scopes**: `wallet:read` means "read any wallet" and belongs to operators; a customer's access to their own wallet is ownership, not a scope. `wallet:internal` is the transfer service's, and the wallet still checks the subject against the account's owner.
- **Tests**: integration tests carry `//go:build integration` and use `internal/platform/testkit` for containers. Tests build state through the ledger; they never insert entries directly. A load or chaos run that meets its latency target and leaves the books wrong has failed; `cmd/loadgen` checks balances, so keep it that way.
- **Checkpoints**: balances are derived from the latest verified checkpoint plus the entries after it. A checkpoint is written only under the account lock, and the integrity sweep deletes one that disagrees with the entries — never repairs it.
- **Dependencies**: the standard library first. A new dependency is a permanent cost and needs a reason in the pull request.

## Workflow

- **Never push to `main` and never merge a pull request.** Work goes on a branch, into a PR, and waits for Ayoola's approval. The one exception already in history is the empty bootstrap commit that created `main`.
- Conventional Commits, scoped by the directory that changed: `feat(wallet): …`, `fix(transfer): …`, `docs(adr): …`; `wip` is not a commit.
- Change the document in the same PR as the code. A change to the constitution also needs an ADR that explains what the old article got wrong.
- A stage closes only when its exit criterion is demonstrated — a passing test, a query result, a dashboard — never because the work feels done.

## Local stack

`make up` provides PostgreSQL 17 on 5432 (one database and role per service), NATS with JetStream on 4222 (monitoring 8222), and Redis on 6379. Service ports are HTTP/metrics: gateway 8080/9080, auth 8081/9081, wallet 8082/9082, transfer 8083/9083, notification 8084/9084, webhook 8085/9085, recon 8086/9086. Only the gateway (8080) is public; its `/v1` routes are the API. Behind it, the wallet's money API is on 8182, the transfer saga API on 8183, notification on 8084 and webhooks on 8085, all requiring a signed caller assertion verified against `secrets/trust`. NATS is on 4222 with JetStream. Run `make keys` once, `make up`, then `make seed-operator`; sign in through `POST /v1/auth/login`. Notification mail is written to `.run/mail/` by default. `deploy/compose/README.md` has the local credentials and the reset procedure.

## Deliberately deferred

buf generated-code checks and golangci-lint arrive with the stages that need them; an SBOM, and image and secret scans are owed before the pilot (`docs/reference/security.md`). The float, deadline and runbook rules are tests in `internal/platform/boundaries`: in `internal/ledger` and `internal/wallet`, a float that is a measurement is marked `// float: not money`. Do not add a gate that has nothing to check.
