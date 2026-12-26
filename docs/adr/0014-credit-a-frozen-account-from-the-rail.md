# 0014. Credit a frozen account from the rail

Status: Accepted
Date: 2026-12-25
Deciders: Ayoola

## Context

When another bank sends money to an account that is frozen, closed or unknown, Echo
credits the suspense account and tells the switch it accepted the money. Nothing moves
it on. The customer cannot see it, no alert says it is there, and the wallet does not
record whom it was for; only the transfer service's instruction does.

For a frozen account this contradicts our own model. `reference/ledger-model.md` says a
frozen account can receive credits and cannot be debited. An operator's funding and a
transfer from another Echo wallet both reach it. Only the rail does not, because Stage 8
sent "an unknown or frozen account" to suspense together.

The two are different. A frozen account has an owner, who is owed the money. An unknown
one has nobody, and the money belongs back with its sender.

## Decision

An inbound credit to a frozen account is written to that account, like any other credit.
The freeze still does its job: nothing can be taken out until it is lifted.

Suspense stays for money with no account to receive it: an unknown account, or a closed
one. Unknown includes a number that is not in our format, which was refused until now and
left the switch retrying for ever, and one of the platform's own accounts. Each such credit is counted, and a new alert, `SuspenseCredit`, tells an operator
the same day, with a runbook that says how to find the instruction and its sender.

This adds no command.

## Alternatives considered

**A command that releases money from suspense to the customer.** Rejected: a seventh
command, one use of it for every payment, and a customer who waits for an operator, all to
reach the state a direct credit reaches at once. The core would also be left holding the
money against suspense, because a movement inside Echo does not post.

**Release it automatically when the account reopens.** Rejected for the same reason about
the core, and because it needs a second record of who is owed what.

**Refuse the payment, so that the sender's bank returns it.** Right for an unknown account,
and the likely end of this. Rejected for now: how the switch treats our refusal, and
whether it returns the money or tries again, is in the NIP specification, which we do not
have. For a frozen account it would send a customer's money away over a problem that is
usually ours.

**A command that returns suspense money to its sender.** Needed if the switch has no
refusal, and it cannot be built yet: the inbound message as we have it names the sender's
account and not their bank.

## Consequences

- The customer sees the money as soon as it arrives, and can spend it when the account
  reopens.
- **If the core is still refusing that customer, it will refuse these credits too.** Each
  is a refused posting that raises `CoreRejected`, is settled as `booked` (ADR 0013), and
  keeps the account frozen until it is. Suspense would have hidden that.
- **Money for an unknown or closed account still has no way out.** The alert makes it
  visible and an operator arranges the return with the switch by hand, but the ledger
  cannot record that return. This needs the NIP specification and its own decision, and
  must be settled before the pilot.
- A credit to suspense posts to the core against the suspense account. Until that account
  has a core mapping its posting is `blocked`. Mapping it becomes part of setting up an
  environment.
- Credits already in suspense are not moved. No environment holds real money yet.
- Stage 8, `reference/observability.md` and `runbooks/posting-rejected.md` change with the
  code.
