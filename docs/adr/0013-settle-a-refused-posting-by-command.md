# 0013. Settle a posting the core refused by command

Status: Accepted
Date: 2026-12-25
Deciders: Ayoola

## Context

When the core refuses a posting, the ledger holds money the core will not book. The
wallet marks the posting `rejected` and freezes the customer's account in one
transaction, and reconciliation opens a critical break. Stage 7 says how that ends:
"Unfreeze only after the core books it or the operation is reversed."

Nothing does either. The core's team can book the movement by hand, but Echo never asks
again, so the posting stays `rejected`, every new run for that day opens the break
again, and the account stays frozen. Reversing needs the transfer service's own scope.
The only way out is editing the database, which leaves no audit row and no second pair
of eyes. One fault at the core can freeze many accounts in a minute.

Stage 9 allows five commands and requires an ADR for a sixth.

## Decision

Add one command, `posting.settleRefused`, owned by the wallet. An operator names the
posting, an outcome, a reason and evidence. There are two outcomes.

**`booked`: the core has now booked it.** One operator. The wallet asks the core about
the reference. Only if the core answers `posted` does anything change: the posting
becomes `resolved-posted` and the account may reopen. The operator's word is never used,
so a second operator would have nothing to check.

**`reverse`: the movement should not have happened.** Two operators, as in ADR 0012:
one proposes, a different one approves. On approval the wallet asks the core once more.
If the core says `posted`, that answer is used and the proposal is closed as overtaken.
If it still says `rejected`, the wallet writes a reversal of the original transaction,
marks the posting `canceled`, and the account may reopen. The core is sent nothing,
because it never booked the original.

The rules:

- **Only a posting that is `rejected` or `resolved-rejected`.** The change is conditional
  on that status, so a repeated command changes nothing.
- **An unknown answer settles nothing.** If the core cannot be reached or does not say,
  the command is refused and can be sent again (Article VII).
- **The account reopens only when no other refused posting is left on it,** and only from
  `frozen` to `active`. This is checked under the account's lock.
- **`reverse` is for funding and withdrawals only.** An inbound credit or an outbound
  transfer has already moved money through the switch, and a reversal here would not
  bring it back. Those can only be `booked`. They carry the same operation types as a
  funding and a withdrawal, so the test is whether the transaction touches the rail
  account, not its type.
- **`reverse` never overdraws.** Reversing a funding debits the customer. If the available
  balance does not cover it, the command is refused.
- **The command names no amount and no account.** Both come from the posting.
- **An audit row for each step,** in that step's transaction: actor, reason, evidence.
- **A scope of its own,** `posting:settle`. Nobody can settle a posting on their own
  account, whatever scopes they hold.

The break is still resolved in reconciliation, with evidence, by whoever holds it. The
wallet does not write to another service's case file.

## Alternatives considered

**Reopen the account and nothing else.** Rejected: the customer could spend money the two
sets of books still disagree about, and the posting would stay `rejected`.

**Two operators for `booked` as well.** Rejected: the proof is the core's own answer, not
a person's claim. When one fault freezes many accounts, a second approval for each keeps
customers locked out for no added safety.

**Ask the core about refused postings automatically, and reopen when it says `posted`.**
No command would be needed for `booked`. Rejected for now: a refusal that turns into a
booking means someone intervened or something is wrong, and a person should look before
the account reopens. It can be added later if there are many.

**Send the refused posting again.** The quickest way out of a fault at the core. Rejected
until the core's contract is known: it may answer a repeated reference with its first
refusal, and a new reference risks booking twice if the core's team also booked by hand.
Until then the core's team books under the original reference.

**Keep editing the database.** Rejected: unattributed, unreviewed, and possible to do to
the wrong row.

## Consequences

- Back-office commands go from five to six. Stage 9, `reference/api.md`,
  `reference/security.md`, the threat model's insider row, `CLAUDE.md` and
  `runbooks/posting-rejected.md` change with the code.
- A new `wallet` table, `posting_settlements`, holds both outcomes. The refused posting's own row keeps the
  core's last answer.
- Freezing now applies only to an `active` account, so that settling cannot reopen a
  closed one.
- **"The core's answer is final" gains one exception:** a later answer from the core,
  asked for by a named operator, replaces its refusal.
- **`booked` depends on the core reporting a hand-made booking under the original
  reference.** If the core's enquiry cannot see one, `booked` never succeeds. This must be
  confirmed with the core.
- **`reverse` depends on the core still answering `rejected` for a refused reference.** A
  core that answers "not found" is read as unknown, and nothing can be reversed.
- **An enquiry returns no amount.** A booking for the wrong amount reopens the account,
  and is found only when that day is reconciled again. The runbook will tell the operator
  to run it.
- A refused rail movement the core will never book has no way out here. It stays frozen
  and is escalated.
- Money another bank sent while the account was frozen is in suspense, and this command
  does not move it. That needs its own decision.
- Two operators who collude can reverse a withdrawal that was really paid out. As in ADR
  0012, the audit rows and the evidence are what finds them.
- At least two people must hold `posting:settle` for `reverse`.
