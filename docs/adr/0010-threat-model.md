# 0010. Threat model for the pilot

Status: Accepted
Date: 2026-12-08
Deciders: Platform team

## Context

Stage 9 asks for a threat model recorded before the pilot. The system now has a
public edge, user credentials, money movement, a core connection, a rail
connection, and a back office with commands that can stop a customer's money.
Each of those is an entry point, and the pilot is the first time real money and
real attackers meet it.

## Decision

The working threat model is `docs/reference/security.md`'s table, extended with
the seams built since: the core adapter, the rail adapter, and the command API.
The model assumes the attacker has the same internet the customer does, that a
stolen credential must be containable, and that a compromised service must not
authorise itself.

| Threat | Mitigation as built | Residual |
|---|---|---|
| Stolen access token | 15-minute life, gateway denylist, ownership checks under the wallet's lock | Up to 15 minutes of use |
| Stolen refresh token | Rotation with reuse detection revokes the family | Theft is detected after the fact |
| Credential stuffing | Rate limits per IP and email, argon2id cost, lockout after five failures | Distributed attempts from many addresses |
| Forged caller assertion | Ed25519 signature verified against the signer's key; 30-second life; name in the header is not trusted | A stolen signing key |
| Compromised gateway | Cannot debit: the wallet decides ownership from the account row | It can still misroute reads within a token's scope |
| Cross-user access | Owner check under the account lock; cross-user read test in the integration tier | — |
| Replay of a money request | Idempotency keys with canonical fingerprints; a reused key with a different body is refused | — |
| Double debit under concurrency | Sorted row locks; serializable retries; the 200-way overdraw test | — |
| Core or rail lying by omission | Three-state outcomes; unknown is enquired, never reversed; reconciliation opens breaks | A wrong answer that is self-consistent on both sides |
| Rail duplicate inbound | Dedupe on the rail's identity; idempotent credit; duplicate answers success and credits nothing | — |
| Rails/core credentials stolen | Read from the environment or secret store, never logged; rotation runbook | — |
| Command misuse (insider) | Commands carry actor and reason, are audited, and only place holds — operators cannot withdraw | Collusion between two operators, which is audited |
| SSRF through webhooks | Resolve-and-pin at connect time, no redirects, private ranges refused | — |
| Ledger corruption | Append-only by trigger and grant; derived balances; verified checkpoints; integrity sweep | A wrong write that is balanced |
| PII exposure | Ledger carries ids; logs redact; webhooks carry the partner's own reference | Developer error, reviewed |
| Dependency compromise | Pinned modules, checksums, `govulncheck` in CI, SBOM at image build | Zero-day, accepted |

## Alternatives considered

**A full formal model (STRIDE per component).** Useful for a security team with a
quarter to spend; it would delay the pilot without changing a control, because
every control above is already a test or a schema rule.

**Deferring the model to after the pilot.** Rejected: the pilot is the first
exposure, and the point of writing this first is to name the residual risk the
operator accepts.

## Consequences

- The pen test and the restore drill are the two controls still owed; they are
  named in S9 and block the go/no-go, not this ADR.
- Every new command, endpoint or external seam adds a row here in the same pull
  request that adds the seam.
- A residual with no mitigation is an accepted risk, written down, not a silence.
