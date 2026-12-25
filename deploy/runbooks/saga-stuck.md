# Saga stuck

**What this means.** `SagaStuck`: a transfer has sat in `received`,
`reserved`, `sending`, `releasing`, `debited` or `compensating` for over 15
minutes and the worker is not moving it. `SagaUnresolved`: a transfer has been in `resolving` for over an
hour — held, and nobody yet knows whether the destination was paid.
`SagaUncaptured`: a transfer has been in `applied` for two minutes — the
destination **was** paid and the customer is not yet debited. The hold stands,
so the customer cannot spend the money, but the ledger is short until the
capture succeeds.

**How to confirm.** `echo_transfer_saga_oldest_seconds{state=...}` is the age
of the oldest saga in that state; `echo_transfer_sagas_by_state` is how many
there are. `last_error` on the rows says why the last step failed:

```sql
SELECT id, state, state_entered_at, attempts, last_error
FROM transfer_sagas WHERE state NOT IN ('completed', 'failed')
ORDER BY state_entered_at LIMIT 20;
```

**What to do.** Many transfers in `resolving` at once is the bank connection:
start with [rail-unknown.md](rail-unknown.md).
1. Check the transfer service is running and ready.
2. Check the wallet: a stuck `received`, `reserved`, `applied` or `releasing`
   is waiting on it, and `last_error` has its answer. `applied` is the urgent
   one. A `404` with no code on `/commit` is a wallet older than the transfer
   service: deploy the wallet.
3. A stuck `sending` or `debited` is the destination. If it answers unknown, those sagas
   belong in `resolving`, and that is correct — do not force them.
4. Restarting the worker is safe: claims are leases, and every step is
   idempotent.
5. A stuck `resolving` is the switch. If `last_error` is the status query
   failing, the rail is down: wait for it. If the switch keeps answering
   unknown, ask the operator of the switch about the instruction (the transfer
   id) in its session (`rail_instructions.session_id`), then settle it as below.
6. `last_error` saying **no outbound instruction recorded** is a transfer
   parked before instructions were recorded ahead of the send. It may have
   gone out, and no session was written down: ask the switch about the
   transfer id in each session from the saga's `created_at` to the time it
   entered `resolving`, then settle it as below and name that session.

**Settling an unknown transfer.** Two operators with `transfer:settle`. Use it
only with an answer from the bank or its settlement report, never a guess.
1. The first proposes: `POST /v1/commands/transfer/settle-unknown` with
   `transfer_id`, `outcome` (`applied` or `refused`), `reason`, `evidence`.
2. The second reads the proposal and the evidence, then approves:
   `POST /v1/commands/transfer/settle-unknown/{id}/approve` with a `reason`.
3. `overtaken` means the switch answered first, and its answer is used.
   `settlement_cycle_open` means the switch may still pay: wait for the day to
   end. `dependency_unavailable` means it could not be asked: try again.

If a proposal is wrong, propose again; the newer one replaces it. An approved
one cannot be undone here, and **reconciliation will not notice it was wrong**:
it compares the ledger with our own record of the answer. When the bank's
settlement report for that session arrives, check every approved proposal
against it:

```sql
SELECT p.transfer_id, p.outcome, p.evidence, p.proposed_by, p.approved_by
FROM settlement_proposals p
WHERE p.status = 'approved' AND p.session_id = 'nip-YYYYMMDD';
```

**What not to do.** Do not compensate a saga whose remote outcome is unknown,
and do not release its hold. Query it; never decide on a guess (Article VII).
Do not release the hold of an `applied` saga: that money has been paid out.

**How to know it is fixed.** The oldest-saga age for the state falls below
the threshold, and the state gauge drains to `completed`/`failed`.

**Escalate** to the transfer owner if any saga is older than an hour.
