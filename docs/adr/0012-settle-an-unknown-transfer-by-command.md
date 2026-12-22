# 0012. Let two operators settle a transfer the switch cannot explain

Status: Accepted
Date: 2026-12-22
Deciders: Ayoola

## Context

An outbound transfer whose outcome is unknown waits in `resolving`, and its hold does
not expire (ADR 0011). The saga keeps asking the switch. That is right while the switch
can answer. Two cases never end:

- The switch keeps answering unknown, and the answer exists only in its settlement
  report or with a person at the bank.
- The transfer was parked before instructions were recorded ahead of the send, so there
  is no instruction to ask about.

`SagaUnresolved` tells someone. That person can find out what happened and has no way to
say so. The only tool left is editing the database, which has no second pair of eyes, no
audit row and no event, and can debit or free a customer's money. Stage 9 allows four
commands and requires an ADR for a fifth.

## Decision

Add one command, `transfer.settleUnknown`, in two steps by two people.

1. **Propose.** An operator names the transfer, the outcome (`applied` or `refused`), a
   reason, and evidence: the bank's reference for its answer, or the settlement report
   it appears in. Nothing changes except that the proposal is recorded.
2. **Approve.** A different operator approves it. The transfer service then asks the
   switch once more. If the switch now gives a definite answer, that answer is used and
   the proposal is closed as overtaken. If it still says unknown, the proposal is
   applied. If it cannot be reached it has not been asked, and nothing is settled.

The rules:

- **Only `resolving`.** Every other state has an owner that is still making progress.
  The change is conditional on the state, so an answer from the switch that arrives
  first wins.
- **It records an answer; it does not move money.** `applied` moves the saga to
  `applied` and `refused` to `releasing`. The saga then captures or releases the hold as
  it always does. The command cannot name an amount or an account.
- **`refused` waits for the session to settle.** It is accepted only after the business
  date of the session the instruction went out in has closed. Before that the switch may
  still pay, and releasing the hold would lose the money.
- **The instruction is updated with the saga,** marked as an operator's answer, so the
  day's settlement counts what the operator said.
- **A newer proposal replaces an open one.** Approval names the proposal, so it is always
  of the one the second operator read.
- **An audit row for each step,** in that step's transaction: actor, reason, evidence.
- **A scope of its own,** `transfer:settle`, not `command:execute`. The proposer cannot
  approve, and the person who sent the transfer can do neither, whatever scopes they
  hold.

## Alternatives considered

**One operator.** Quicker at 3 a.m. Rejected: a wrong `refused` gives a customer money
that was already paid out, and a dishonest one does it on purpose. The threat model
relies on operators being unable to withdraw; one person with this command nearly could.

**Settle automatically after a deadline.** Rejected. It is a guess with a timer, and
Article VII forbids the guess.

**Settle from the switch's settlement file.** The better answer in time, because the file
is the switch's own word. It needs the real file format, which we do not have. This
command is still needed for what the file does not explain.

**Keep editing the database.** Rejected: unattributed, unreviewed, and possible to do to
the wrong row.

## Consequences

- Back-office commands go from four to five. Stage 9, `reference/api.md`,
  `reference/security.md`, the threat model's insider row and `CLAUDE.md` change with the
  code.
- At least two people must hold `transfer:settle`. With one operator, a transfer cannot
  be settled this way.
- **Nothing in the platform detects a wrong answer.** Rail reconciliation compares the
  ledger with our own record of the switch's answers, and this command writes both, so
  they agree. Two operators who are mistaken, or colluding, are found only by comparing
  the day with the settlement report the switch sends, which is done by hand until the
  platform can read that report. Every settlement is in `settlement_proposals` for that
  check.
- A transfer with no recorded instruction must have its session named in the proposal,
  because settlement counts by session.
- `runbooks/saga-stuck.md` ends in a step someone can take, instead of "escalate".
