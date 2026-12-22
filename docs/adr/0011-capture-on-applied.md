# 0011. Capture an outbound transfer's hold only when the rail applies it

Status: Accepted (in progress: the wallet can commit a hold; the saga does not use it yet)
Date: 2026-12-22
Deciders: Ayoola

## Context

Two documents disagree. Stage 3's saga debits the source, then credits the
destination. Stage 8 says the hold is captured only on `Applied`, released on
`Rejected`, and left open on `Unknown`. The code follows Stage 3: it captures the
hold into the rail settlement account, then sends the instruction.

No money is lost today. A rejection reverses the capture, and an unknown is never
reversed on a guess. But capturing first has costs:

- **Settlement breaks that are not breaks.** Reconciliation compares the rail account's
  movement for the day with the instructions the switch applied. A transfer still
  unknown at the end of the day is in the first number and not the second, so it opens a
  critical break. So does one captured on one day and reversed on the next.
- **The ledger says something that has not happened.** A customer whose transfer is
  refused sees a debit and a reversal rather than a hold that went away.
- **A refund where a release would do.** A session that closes after the capture and
  before the send costs two ledger transactions, though nothing was sent.

## Decision

An outbound rail transfer reserves the money, sends the instruction, and captures the
hold only when the switch says `Applied`. `Rejected` releases the hold. `Unknown` leaves
it open and the saga waits in `resolving`. For this to be safe:

1. **A hold does not expire once its instruction may have been sent.** Holds expire after
   15 minutes today. If one lapsed while the outcome was unknown, the customer could
   spend money the switch then pays out. Before the instruction is recorded, the saga
   asks the wallet to commit the hold: under the account lock, an open hold stops
   expiring. If it has already lapsed, the transfer fails and nothing is sent.
2. **Capturing a committed hold cannot be refused by the account's status.** The switch
   has paid; the debit records a fact. Capture refuses a frozen account today, and must
   not refuse a committed hold on one. An account with a committed hold cannot be closed.
3. **The capture carries the instruction's business date,** and rail reconciliation sums
   by that date, not by when the entry was written. A transfer applied at 23:59 and
   captured at 00:01 belongs to the day the switch settled it.
4. **Sagas already past their capture finish the old way.** One with a `capture_tx_id` is
   completed or reversed as now. No saga changes path halfway.

## Alternatives considered

**Keep capturing first, and correct Stage 8.** The least work, and safe for money. It
needs reconciliation to leave out unresolved transfers, so the check that finds missing
money would learn to ignore some of it. Rejected for that reason.

**Capture first into an in-transit account, and move to the rail account on `Applied`.**
Fixes settlement and needs no change to holds. It adds a system account and a second
transaction to every transfer, and the customer still sees a debit and a reversal.
This is the fallback if committed holds prove harder than expected.

**A long expiry instead of a committed hold.** Rejected: any fixed time is a guess about
how long the switch can take to answer, and a wrong guess overdraws the customer.

## Consequences

- The rail account moves only for transfers the switch applied, so a settlement
  difference means a real disagreement.
- A refused transfer leaves no entries. The customer sees available balance fall and
  return, and ledger balance never moves.
- A committed hold can stay open for as long as an outcome is unknown. `SagaUnresolved`
  is what notices; an operator command to settle one is a separate decision.
- After `Applied`, the capture is retried until it succeeds. A failure there means money
  left without a debit, so it needs its own alert.
- The transfer states clients see change: `debited` no longer comes before the outcome.
  `reference/api.md` changes with the code.
- Wallet and transfer both change, with a migration in the wallet. The wallet deploys
  first, because the saga depends on committing a hold.
- Stage 3's saga diagram and compensation table, and the ledger model's hold lifecycle,
  are updated in the same pull request as the code.
